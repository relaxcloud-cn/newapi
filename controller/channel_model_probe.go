package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	probeChatPath        = "/v1/chat/completions"
	probeResponsesPath   = "/v1/responses"
	probeMessagesPath    = "/v1/messages"
	probeCompletionsPath = "/v1/completions"
)

// modelProbePaths describes generation protocols actually implemented by the
// channel's upstream adaptor, not the union of client protocols across channels.
func modelProbePaths(channel *model.Channel, publicModel, upstreamModel string) []string {
	if common.IsImageGenerationModel(upstreamModel) || upstreamModel == constant.DeepSeekSearchModel || upstreamModel == constant.DeepSeekFetchModel {
		return nil
	}
	paths := []string{probeChatPath, probeResponsesPath, probeMessagesPath, probeCompletionsPath}
	switch channel.Type {
	case constant.ChannelTypeAdvancedCustom, constant.ChannelTypeVLLM, constant.ChannelTypeSGLang:
		config := channel.GetOtherSettings().AdvancedCustom
		var supported []string
		for _, path := range paths {
			route, ok := config.MatchPathForModel(path, publicModel)
			if !ok {
				continue
			}
			if !route.IsNative() {
				converter, ok := relayconvert.LookupRequestConverter(route.Converter)
				if !ok || (converter.To != types.RelayFormatOpenAI && converter.To != types.RelayFormatOpenAIResponses && converter.To != types.RelayFormatClaude) {
					continue
				}
			}
			supported = append(supported, path)
		}
		return supported
	case constant.ChannelTypeCustom:
		parsed, err := url.Parse(channel.GetBaseURL())
		if err != nil {
			return nil
		}
		switch {
		case strings.HasSuffix(parsed.Path, "/responses"):
			return []string{probeResponsesPath}
		case strings.HasSuffix(parsed.Path, "/messages"):
			return []string{probeMessagesPath}
		case strings.HasSuffix(parsed.Path, "/completions") && !strings.HasSuffix(parsed.Path, "/chat/completions"):
			return []string{probeCompletionsPath}
		default:
			return []string{probeChatPath}
		}
	case constant.ChannelTypeAnthropic, constant.ChannelTypeMoonshot:
		return []string{probeMessagesPath}
	case constant.ChannelTypeMiniMax:
		return []string{probeChatPath, probeMessagesPath}
	case constant.ChannelTypeOpenAI, constant.ChannelTypeAzure,
		constant.ChannelTypeOpenAIMax, constant.ChannelTypeOhMyGPT,
		constant.ChannelTypeAILS, constant.ChannelTypeAIProxy,
		constant.ChannelTypeAPI2GPT, constant.ChannelTypeAIGC2D,
		constant.ChannelTypeFastGPT, constant.ChannelTypeXinference:
		if common.IsOpenAIResponseOnlyModel(upstreamModel) {
			return []string{probeResponsesPath, probeChatPath, probeCompletionsPath}
		}
		return []string{probeChatPath, probeResponsesPath, probeCompletionsPath}
	case constant.ChannelTypeNewAPI, constant.ChannelTypeSub2API,
		constant.ChannelTypeVolcEngine, constant.ChannelTypeAli, constant.ChannelTypeZhipu_v4:
		if common.IsOpenAIResponseOnlyModel(upstreamModel) {
			return []string{probeResponsesPath, probeChatPath, probeMessagesPath, probeCompletionsPath}
		}
		return paths
	case constant.ChannelTypeXai, constant.ChannelTypePerplexity:
		return []string{probeChatPath, probeResponsesPath}
	case constant.ChannelTypeOpenRouter, constant.ChannelType360, constant.ChannelTypeLingYiWanWu,
		constant.ChannelTypeDeepSeek, constant.ChannelTypeMistral, constant.ChannelTypeSubmodel,
		constant.ChannelTypeSiliconFlow, constant.ChannelTypeBaiduV2:
		return []string{probeChatPath}
	default:
		// SDK transports, OAuth subscriptions and non-generation protocols do
		// not implement this bounded HTTP probe contract.
		return nil
	}
}

// Route identity deliberately excludes credentials and labels. Aliases share a
// probe only when their selected upstream routes and conversion rules agree.
func modelProbeRouteKey(channel *model.Channel, publicModel, upstreamModel string) string {
	settings := channel.GetOtherSettings()
	paths := modelProbePaths(channel, publicModel, upstreamModel)
	routes := make([]dto.AdvancedCustomRoute, 0, len(paths))
	if settings.AdvancedCustom != nil {
		for _, path := range paths {
			if route, ok := settings.AdvancedCustom.MatchPathForModel(path, publicModel); ok {
				route.Models = nil
				routes = append(routes, route)
			}
		}
	}
	encoded, _ := common.Marshal(struct {
		Type                                 int
		Base, Version, AzureResponsesVersion string
		ClaudeBeta                           bool
		Paths                                []string
		Routes                               []dto.AdvancedCustomRoute
	}{channel.Type, channel.GetBaseURL(), channel.Other, settings.AzureResponsesVersion, settings.ClaudeBetaQuery, paths, routes})
	return fmt.Sprintf("%s:%x", upstreamModel, sha256.Sum256(encoded))
}

// A session retains negotiated protocol and token spelling across every step of
// one model probe, including the subsequent output-limit request.
type modelProbeSession struct {
	channel                    *model.Channel
	publicModel, upstreamModel string
	paths                      []string
	index                      int
	tokenField                 string
	tokenRetried               bool
}

func newModelProbeSession(channel *model.Channel, publicModel, upstreamModel string) *modelProbeSession {
	return &modelProbeSession{channel: channel, publicModel: publicModel, upstreamModel: upstreamModel,
		paths: modelProbePaths(channel, publicModel, upstreamModel)}
}

func probeContextModelLimit(channel *model.Channel, modelName string) (int, error) {
	return newModelProbeSession(channel, modelName, modelName).contextLimit()
}

func sendContextLengthProbe(channel *model.Channel, modelName string, size int) (contextLengthProbeOutcome, error) {
	return newModelProbeSession(channel, modelName, modelName).contextProbe(size)
}

func (probe *modelProbeSession) request(prompt string, maxTokens uint) (int, []byte, types.RelayFormat, error) {
	for probe.index < len(probe.paths) {
		status, body, format, err := probe.send(prompt, maxTokens)
		if err != nil {
			return status, body, format, err
		}
		if status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusMethodNotAllowed && status != http.StatusUnprocessableEntity {
			return status, body, format, nil
		}
		text := strings.ToLower(string(body))
		if format == types.RelayFormatOpenAI && probe.paths[probe.index] == probeChatPath && !probe.tokenRetried &&
			(strings.Contains(text, "unsupported parameter") || strings.Contains(text, "not supported") || strings.Contains(text, "use ")) &&
			strings.Contains(text, "max_tokens") && strings.Contains(text, "max_completion_tokens") {
			// Preserve a single bounded spelling correction even if the channel
			// adaptor normally rewrites the parameter for this model name.
			probe.tokenRetried = true
			if probe.tokenField == "max_completion_tokens" {
				probe.tokenField = "max_tokens"
			} else {
				probe.tokenField = "max_completion_tokens"
			}
			continue
		}
		unsupported := !strings.Contains(text, "model_not_found") && !strings.Contains(text, "model not found") && (strings.Contains(text, "not a chat model") || strings.Contains(text, "only supported in") ||
			strings.Contains(text, "unsupported endpoint") || strings.Contains(text, "does not support this endpoint") ||
			strings.Contains(text, "404 page not found") || strings.Contains(text, "invalid url (post") ||
			(status == http.StatusMethodNotAllowed && strings.Contains(text, "method not allowed")))
		if !unsupported || probe.index+1 == len(probe.paths) {
			return status, body, format, nil
		}
		probe.index++
		probe.tokenField, probe.tokenRetried = "", false
	}
	return 0, nil, "", errors.New("channel has no supported generation probe protocol")
}

func (probe *modelProbeSession) send(prompt string, maxTokens uint) (int, []byte, types.RelayFormat, error) {
	channel := probe.channel
	path := probe.paths[probe.index]
	format := types.RelayFormatOpenAI
	if path == probeMessagesPath {
		format = types.RelayFormatClaude
	}
	if path == probeResponsesPath {
		format = types.RelayFormatOpenAIResponses
		maxTokens = max(maxTokens, 16)
	}
	key, _, apiErr := channel.GetNextEnabledKey()
	if apiErr != nil {
		return 0, nil, format, fmt.Errorf("failed to get channel key: %w", apiErr)
	}
	key = strings.TrimSpace(key)
	apiType, _ := common.ChannelType2APIType(channel.Type)
	baseURL := channel.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(channel.Type)
	}
	info := &relaycommon.RelayInfo{
		IsChannelTest: true, OriginModelName: probe.publicModel, RequestURLPath: path,
		RelayFormat: format, RelayMode: relayconstant.Path2RelayMode(path),
		ClaudeConvertInfo: &relaycommon.ClaudeConvertInfo{},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: channel.Type, ChannelId: channel.Id, ChannelBaseUrl: baseURL,
			ApiType: apiType, ApiKey: key, ApiVersion: channel.Other, ChannelCreateTime: channel.CreatedTime,
			UpstreamModelName: probe.upstreamModel, ChannelSetting: channel.GetSetting(), ChannelOtherSettings: channel.GetOtherSettings(),
			HeadersOverride: channel.GetHeaderOverride(), ParamOverride: channel.GetParamOverride(),
		},
	}
	if channel.OpenAIOrganization != nil {
		info.Organization = *channel.OpenAIOrganization
	}
	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return 0, nil, format, errors.New("channel has no probe adaptor")
	}
	adaptor.Init(info)
	ctx, cancel := context.WithTimeout(context.Background(), modelContextProbeTimeout)
	defer cancel()
	incoming, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://probe.invalid"+path, nil)
	if err != nil {
		return 0, nil, format, err
	}
	incoming.Header.Set("Content-Type", "application/json")
	incoming.Header.Set("Accept", "application/json")
	incoming.Header.Set("anthropic-version", "2023-06-01")
	c := &gin.Context{Request: incoming}
	var converted any
	switch format {
	case types.RelayFormatClaude:
		request := &dto.ClaudeRequest{Model: probe.upstreamModel, Messages: []dto.ClaudeMessage{{Role: "user", Content: prompt}}, MaxTokens: &maxTokens}
		info.Request = request
		// A literal Custom URL uses the OpenAI adaptor for routing only.
		if channel.Type == constant.ChannelTypeCustom {
			converted = request
		} else {
			converted, err = adaptor.ConvertClaudeRequest(c, info, request)
		}
	case types.RelayFormatOpenAIResponses:
		input, marshalErr := common.Marshal(prompt)
		if marshalErr != nil {
			return 0, nil, format, marshalErr
		}
		request := dto.OpenAIResponsesRequest{Model: probe.upstreamModel, Input: input, MaxOutputTokens: &maxTokens, Store: json.RawMessage("false")}
		info.Request = &request
		converted, err = adaptor.ConvertOpenAIResponsesRequest(c, info, request)
	default:
		request := &dto.GeneralOpenAIRequest{Model: probe.upstreamModel, MaxTokens: &maxTokens}
		if path == probeCompletionsPath {
			request.Prompt = prompt
		} else {
			request.Messages = []dto.Message{{Role: "user", Content: prompt}}
		}
		info.Request = request
		converted, err = adaptor.ConvertOpenAIRequest(c, info, request)
	}
	if err != nil {
		return 0, nil, format, sanitizeFetchModelsError(err, key)
	}
	if upstreamFormat, ok := convmeta.GuessRelayFormatFromRequest(converted); ok {
		format = upstreamFormat
	}
	if format != types.RelayFormatOpenAI && format != types.RelayFormatOpenAIResponses && format != types.RelayFormatClaude {
		return 0, nil, format, errors.New("probe conversion produced an unsupported wire protocol")
	}
	// Reasoning compatibility is normally handled by the adaptor. A model
	// alias unknown to it can negotiate the spelling on explicit feedback.
	if request, ok := converted.(*dto.GeneralOpenAIRequest); ok {
		if path == probeCompletionsPath {
			request.MaxTokens, request.MaxCompletionTokens = &maxTokens, nil
		} else if probe.tokenRetried {
			request.MaxTokens, request.MaxCompletionTokens = nil, nil
			if probe.tokenField == "max_completion_tokens" {
				request.MaxCompletionTokens = &maxTokens
			} else {
				request.MaxTokens = &maxTokens
			}
		} else if request.MaxCompletionTokens != nil {
			probe.tokenField = "max_completion_tokens"
		} else {
			probe.tokenField = "max_tokens"
		}
	}
	// Chat-to-Responses conversion also needs Responses' minimum budget.
	if request, ok := converted.(*dto.OpenAIResponsesRequest); ok && request.MaxOutputTokens != nil && *request.MaxOutputTokens < 16 {
		budget := uint(16)
		request.MaxOutputTokens = &budget
	}
	payload, err := common.Marshal(converted)
	if err != nil {
		return 0, nil, format, err
	}
	if len(info.ParamOverride) > 0 {
		var before, after map[string]any
		if err = common.Unmarshal(payload, &before); err != nil {
			return 0, nil, format, err
		}
		payload, err = relaycommon.ApplyParamOverrideWithRelayInfo(payload, info)
		if err != nil {
			return 0, nil, format, sanitizeFetchModelsError(err, key)
		}
		if err = common.Unmarshal(payload, &after); err != nil {
			return 0, nil, format, err
		}
		for _, field := range []string{"model", "messages", "prompt", "input", "max_tokens", "max_completion_tokens", "max_output_tokens", "stream", "n"} {
			if !reflect.DeepEqual(before[field], after[field]) {
				return 0, nil, format, fmt.Errorf("parameter override changes probe measurement field %s", field)
			}
		}
	}
	requestURL, err := adaptor.GetRequestURL(info)
	if err != nil {
		return 0, nil, format, sanitizeFetchModelsError(err, key)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, format, sanitizeAdvancedCustomRequestError(err, key, requestURL)
	}
	if err = adaptor.SetupRequestHeader(c, &httpRequest.Header, info); err != nil {
		return 0, nil, format, sanitizeFetchModelsError(err, key)
	}
	if format == types.RelayFormatClaude && httpRequest.Header.Get("anthropic-version") == "" {
		httpRequest.Header.Set("anthropic-version", "2023-06-01")
	}
	if err = relaychannel.ApplyHeaderOverride(info, c, httpRequest); err != nil {
		return 0, nil, format, sanitizeFetchModelsError(err, key)
	}
	setting := channel.GetSetting()
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return 0, nil, format, err
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return 0, nil, format, sanitizeAdvancedCustomRequestError(err, key, requestURL)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, modelContextProbeMaxResponseBytes))
	return response.StatusCode, body, format, err
}

// Each wire protocol reports input usage differently; cached Anthropic input
// is separate from input_tokens. Never publish negative or overflowed bounds.
func modelProbeInputTokens(body []byte, format types.RelayFormat) (int, error) {
	var response struct {
		Usage struct {
			Prompt        int64 `json:"prompt_tokens"`
			Input         int64 `json:"input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := common.Unmarshal(body, &response); err != nil {
		return 0, err
	}
	usage := response.Usage
	var total int64
	values := []int64{usage.Prompt}
	if format == types.RelayFormatOpenAIResponses {
		values = []int64{usage.Input}
	}
	if format == types.RelayFormatClaude {
		values = []int64{usage.Input, usage.CacheCreation, usage.CacheRead}
	}
	for _, value := range values {
		if value < 0 || value > math.MaxInt32-total {
			return 0, errors.New("invalid input token usage in context probe")
		}
		total += value
	}
	if total <= 0 {
		return 0, errors.New("accepted context probe reported no input tokens")
	}
	return int(total), nil
}

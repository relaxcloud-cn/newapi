package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/advancedcustom"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	"github.com/QuantumNous/new-api/relay/channel/ollama"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

const (
	channelUpstreamModelUpdateTaskDefaultIntervalMinutes  = 30
	channelUpstreamModelUpdateTaskBatchSize               = 100
	channelUpstreamModelUpdateMinCheckIntervalSeconds     = 300
	channelUpstreamModelUpdateNotifySuppressWindowSeconds = 86400
	channelUpstreamModelUpdateNotifyMaxChannelDetails     = 8
	channelUpstreamModelUpdateNotifyMaxModelDetails       = 12
	channelUpstreamModelUpdateNotifyMaxFailedChannelIDs   = 10
)

var channelUpstreamModelUpdateSelectFields = []string{
	"id",
	"name",
	"type",
	"key",
	"status",
	"base_url",
	"models",
	"model_mapping",
	"settings",
	"setting",
	"other",
	"group",
	"priority",
	"weight",
	"tag",
	"channel_info",
	"header_override",
}

var channelUpstreamModelUpdateNotifyState = struct {
	sync.Mutex
	lastNotifiedAt      int64
	lastChangedChannels int
	lastFailedChannels  int
}{}

type applyChannelUpstreamModelUpdatesRequest struct {
	ID           int      `json:"id"`
	AddModels    []string `json:"add_models"`
	RemoveModels []string `json:"remove_models"`
	IgnoreModels []string `json:"ignore_models"`
}

type applyAllChannelUpstreamModelUpdatesResult struct {
	ChannelID             int      `json:"channel_id"`
	ChannelName           string   `json:"channel_name"`
	AddedModels           []string `json:"added_models"`
	RemovedModels         []string `json:"removed_models"`
	RemainingModels       []string `json:"remaining_models"`
	RemainingRemoveModels []string `json:"remaining_remove_models"`
}

type detectChannelUpstreamModelUpdatesResult struct {
	ChannelID       int      `json:"channel_id"`
	ChannelName     string   `json:"channel_name"`
	AddModels       []string `json:"add_models"`
	RemoveModels    []string `json:"remove_models"`
	LastCheckTime   int64    `json:"last_check_time"`
	AutoAddedModels int      `json:"auto_added_models"`
}

type upstreamModelUpdateChannelSummary struct {
	ChannelName string
	AddCount    int
	RemoveCount int
}

func normalizeModelNames(models []string) []string {
	return lo.Uniq(lo.FilterMap(models, func(model string, _ int) (string, bool) {
		trimmed := strings.TrimSpace(model)
		return trimmed, trimmed != ""
	}))
}

func mergeModelNames(base []string, appended []string) []string {
	merged := normalizeModelNames(base)
	seen := make(map[string]struct{}, len(merged))
	for _, model := range merged {
		seen[model] = struct{}{}
	}
	for _, model := range normalizeModelNames(appended) {
		if _, ok := seen[model]; ok {
			continue
		}
		seen[model] = struct{}{}
		merged = append(merged, model)
	}
	return merged
}

func subtractModelNames(base []string, removed []string) []string {
	removeSet := make(map[string]struct{}, len(removed))
	for _, model := range normalizeModelNames(removed) {
		removeSet[model] = struct{}{}
	}
	return lo.Filter(normalizeModelNames(base), func(model string, _ int) bool {
		_, ok := removeSet[model]
		return !ok
	})
}

func intersectModelNames(base []string, allowed []string) []string {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, model := range normalizeModelNames(allowed) {
		allowedSet[model] = struct{}{}
	}
	return lo.Filter(normalizeModelNames(base), func(model string, _ int) bool {
		_, ok := allowedSet[model]
		return ok
	})
}

func applySelectedModelChanges(originModels []string, addModels []string, removeModels []string) []string {
	// Add wins when the same model appears in both selected lists.
	normalizedAdd := normalizeModelNames(addModels)
	normalizedRemove := subtractModelNames(normalizeModelNames(removeModels), normalizedAdd)
	return subtractModelNames(mergeModelNames(originModels, normalizedAdd), normalizedRemove)
}

func normalizeChannelModelMapping(channel *model.Channel) map[string]string {
	if channel == nil || channel.ModelMapping == nil {
		return nil
	}
	rawMapping := strings.TrimSpace(*channel.ModelMapping)
	if rawMapping == "" || rawMapping == "{}" {
		return nil
	}
	parsed := make(map[string]string)
	if err := common.UnmarshalJsonStr(rawMapping, &parsed); err != nil {
		return nil
	}
	normalized := make(map[string]string, len(parsed))
	for source, target := range parsed {
		normalizedSource := strings.TrimSpace(source)
		normalizedTarget := strings.TrimSpace(target)
		if normalizedSource == "" || normalizedTarget == "" {
			continue
		}
		normalized[normalizedSource] = normalizedTarget
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func collectPendingUpstreamModelChangesFromModels(
	localModels []string,
	upstreamModels []string,
	ignoredModels []string,
	modelMapping map[string]string,
) (pendingAddModels []string, pendingRemoveModels []string) {
	localSet := make(map[string]struct{})
	localModels = normalizeModelNames(localModels)
	upstreamModels = normalizeModelNames(upstreamModels)
	for _, modelName := range localModels {
		localSet[modelName] = struct{}{}
	}
	upstreamSet := make(map[string]struct{}, len(upstreamModels))
	for _, modelName := range upstreamModels {
		upstreamSet[modelName] = struct{}{}
	}

	normalizedIgnoredModels := normalizeModelNames(ignoredModels)

	redirectSourceSet := make(map[string]struct{}, len(modelMapping))
	redirectTargetSet := make(map[string]struct{}, len(modelMapping))
	for source, target := range modelMapping {
		redirectSourceSet[source] = struct{}{}
		redirectTargetSet[target] = struct{}{}
	}

	coveredUpstreamSet := make(map[string]struct{}, len(localSet)+len(redirectTargetSet))
	for modelName := range localSet {
		coveredUpstreamSet[modelName] = struct{}{}
	}
	for modelName := range redirectTargetSet {
		coveredUpstreamSet[modelName] = struct{}{}
	}

	pendingAdd := lo.Filter(upstreamModels, func(modelName string, _ int) bool {
		if _, ok := coveredUpstreamSet[modelName]; ok {
			return false
		}
		if lo.ContainsBy(normalizedIgnoredModels, func(ignoredModel string) bool {
			if regexBody, ok := strings.CutPrefix(ignoredModel, "regex:"); ok {
				matched, err := regexp.MatchString(strings.TrimSpace(regexBody), modelName)
				return err == nil && matched
			}
			return ignoredModel == modelName
		}) {
			return false
		}
		return true
	})
	pendingRemove := lo.Filter(localModels, func(modelName string, _ int) bool {
		// Redirect source models are virtual aliases and should not be removed
		// only because they are absent from upstream model list.
		if _, ok := redirectSourceSet[modelName]; ok {
			return false
		}
		_, ok := upstreamSet[modelName]
		return !ok
	})
	return normalizeModelNames(pendingAdd), normalizeModelNames(pendingRemove)
}

func collectPendingUpstreamModelChanges(channel *model.Channel, settings dto.ChannelOtherSettings) (pendingAddModels []string, pendingRemoveModels []string, err error) {
	upstreamModels, contextMetadata, err := fetchChannelUpstreamModels(channel)
	if err != nil {
		return nil, nil, err
	}
	recordChannelModelContexts(channel, contextMetadata)
	pendingAddModels, pendingRemoveModels = collectPendingUpstreamModelChangesFromModels(
		channel.GetModels(),
		upstreamModels,
		settings.UpstreamModelUpdateIgnoredModels,
		normalizeChannelModelMapping(channel),
	)
	return pendingAddModels, pendingRemoveModels, nil
}

func getUpstreamModelUpdateMinCheckIntervalSeconds() int64 {
	interval := int64(common.GetEnvOrDefault(
		"CHANNEL_UPSTREAM_MODEL_UPDATE_MIN_CHECK_INTERVAL_SECONDS",
		channelUpstreamModelUpdateMinCheckIntervalSeconds,
	))
	if interval < 0 {
		return channelUpstreamModelUpdateMinCheckIntervalSeconds
	}
	return interval
}

// parseOpenAIModelList applies the strict OpenAI model-list contract and also
// returns capability metadata keyed by upstream model ID.
func parseOpenAIModelList(body []byte) ([]string, map[string]model.ModelContextMetadata, error) {
	var result struct {
		Data *[]OpenAIModel `json:"data"`
	}
	if err := common.Unmarshal(body, &result); err != nil {
		return nil, nil, fmt.Errorf("invalid OpenAI Models response: %w", err)
	}
	if result.Data == nil {
		return nil, nil, fmt.Errorf("invalid OpenAI Models response: data is required")
	}
	ids := normalizeModelNames(lo.Map(*result.Data, func(item OpenAIModel, _ int) string {
		return item.ID
	}))
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("OpenAI Models response contains no valid model IDs")
	}
	return ids, collectOpenAIModelContextMetadata(*result.Data, 0), nil
}

// upstreamListedModelName normalizes a listed model ID the same way for IDs
// and metadata keys; Gemini lists models as "models/<name>".
func upstreamListedModelName(id string, channelType int) string {
	id = strings.TrimSpace(id)
	if channelType == constant.ChannelTypeGemini {
		id = strings.TrimPrefix(id, "models/")
	}
	return id
}

// collectOpenAIModelContextMetadata reads the optional context_length,
// context_window and max_output_tokens fields of a model listing, falling back
// to vLLM's max_model_len for the context length. Duplicate IDs keep the
// smallest reported value per field.
func collectOpenAIModelContextMetadata(items []OpenAIModel, channelType int) map[string]model.ModelContextMetadata {
	metadata := make(map[string]model.ModelContextMetadata)
	for _, item := range items {
		name := upstreamListedModelName(item.ID, channelType)
		if name == "" {
			continue
		}
		contextLength := parseModelLimit(item.ContextLength)
		if contextLength == 0 {
			contextLength = parseModelLimit(item.MaxModelLen)
		}
		values := model.ModelContextMetadata{
			ContextLength:   contextLength,
			ContextWindow:   parseModelLimit(item.ContextWindow),
			MaxOutputTokens: parseModelLimit(item.MaxOutputTokens),
		}.Normalized()
		if values.IsEmpty() {
			continue
		}
		if existing, ok := metadata[name]; ok {
			values = model.ModelContextMetadata{
				ContextLength:   minPositiveLimit(existing.ContextLength, values.ContextLength),
				ContextWindow:   minPositiveLimit(existing.ContextWindow, values.ContextWindow),
				MaxOutputTokens: minPositiveLimit(existing.MaxOutputTokens, values.MaxOutputTokens),
			}
		}
		metadata[name] = values
	}
	return metadata
}

func minPositiveLimit(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

// parseModelLimit accepts a positive whole token count encoded as a JSON
// number or numeric string; anything else is treated as unknown.
func parseModelLimit(value any) int {
	var parsed float64
	switch v := value.(type) {
	case float64:
		parsed = v
	case int:
		parsed = float64(v)
	case int64:
		parsed = float64(v)
	case interface{ Float64() (float64, error) }:
		// json.Number when the active codec decodes numbers lazily.
		number, err := v.Float64()
		if err != nil {
			return 0
		}
		parsed = number
	case string:
		number, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0
		}
		parsed = float64(number)
	default:
		return 0
	}
	if parsed <= 0 || parsed > math.MaxInt32 || parsed != math.Trunc(parsed) {
		return 0
	}
	return int(parsed)
}

// resolveChannelModelMapping follows a channel's model-mapping chain the way
// the relay does and returns the upstream model name, or "" on a cycle.
func resolveChannelModelMapping(mapping map[string]string, modelName string) string {
	visited := map[string]bool{modelName: true}
	current := modelName
	for {
		target, ok := mapping[current]
		if !ok || target == "" || target == current {
			return current
		}
		if visited[target] {
			return ""
		}
		visited[target] = true
		current = target
	}
}

// scopeChannelModelContexts re-keys upstream metadata by the public names the
// channel serves. A mapped alias always takes the limits of the upstream model
// it resolves to, never those of an upstream model sharing the alias name.
func scopeChannelModelContexts(channel *model.Channel, upstream map[string]model.ModelContextMetadata) map[string]model.ModelContextMetadata {
	mapping := normalizeChannelModelMapping(channel)
	scoped := make(map[string]model.ModelContextMetadata, len(upstream)+len(mapping))
	for name, values := range upstream {
		if _, redirected := mapping[name]; redirected {
			continue
		}
		scoped[name] = values
	}
	for alias := range mapping {
		target := resolveChannelModelMapping(mapping, alias)
		if target == "" {
			continue
		}
		if values, ok := upstream[target]; ok {
			scoped[alias] = values
		}
	}
	return scoped
}

// recordChannelModelContexts stores the limits a saved channel's model list
// just reported, replacing its previous upstream observation, then schedules
// background probes for limits that are still unknown.
func recordChannelModelContexts(channel *model.Channel, upstream map[string]model.ModelContextMetadata) {
	if channel == nil || channel.Id <= 0 {
		return
	}
	if err := model.ReplaceChannelUpstreamModelContexts(channel.Id, scopeChannelModelContexts(channel, upstream)); err != nil {
		common.SysLog(common.LogText("persist channel model context metadata failed: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	scheduleChannelModelContextProbes(channel)
}

// refreshSavedChannelModelContext refreshes upstream limits after channel CRUD
// so a newly saved channel does not depend on a later manual model refresh.
// For an edit, previous is the channel before the save: nothing runs unless
// the edit changed model routing, and probe results of models now routed
// elsewhere are cleared first so those models are probed again.
func refreshSavedChannelModelContext(channelID int, previous *model.Channel) {
	if channelID <= 0 {
		return
	}
	go func() {
		channel, err := model.GetChannelById(channelID, true)
		if err != nil {
			common.SysLog(common.LogText("automatic model context refresh load failed: channel_id=%d, error=%v", channelID, err))
			return
		}
		if previous != nil {
			stale, routingChanged := channelModelProbesInvalidatedByEdit(previous, channel)
			if !routingChanged {
				return
			}
			if err := model.DeleteChannelProbeModelContexts(channel.Id, stale); err != nil {
				common.SysLog(common.LogText("clear stale model context probes failed: channel_id=%d, error=%v", channel.Id, err))
				return
			}
		}
		_, metadata, err := fetchChannelUpstreamModels(channel)
		if err != nil {
			common.SysLog(common.LogText("automatic model context refresh failed: channel_id=%d, error=%v", channelID, err))
			return
		}
		recordChannelModelContexts(channel, metadata)
	}()
}

// channelModelProbesInvalidatedByEdit returns the public models whose probe
// results no longer describe what the edited channel routes them to (removed,
// remapped, or behind a different endpoint), and whether the edit changed
// model routing at all. Edits to keys, names, priorities and similar fields
// change neither.
func channelModelProbesInvalidatedByEdit(previous, current *model.Channel) ([]string, bool) {
	endpointChanged := previous.Type != current.Type || previous.GetBaseURL() != current.GetBaseURL()
	previousMapping := normalizeChannelModelMapping(previous)
	currentMapping := normalizeChannelModelMapping(current)
	previousModels := normalizeModelNames(previous.GetModels())
	currentModels := normalizeModelNames(current.GetModels())

	stale := make([]string, 0)
	for _, name := range previousModels {
		if endpointChanged || !slices.Contains(currentModels, name) ||
			resolveChannelModelMapping(previousMapping, name) != resolveChannelModelMapping(currentMapping, name) {
			stale = append(stale, name)
		}
	}
	routingChanged := endpointChanged || len(stale) > 0 ||
		slices.ContainsFunc(currentModels, func(name string) bool { return !slices.Contains(previousModels, name) })
	return stale, routingChanged
}

const (
	// Both probes run in the background by default and only trust explicit
	// upstream limit errors or a successful bounded context search. Set either
	// environment variable to false to disable that probe for a provider.
	contextLengthProbeEnv   = "CONTEXT_LENGTH_PROBE_ENABLED"
	maxOutputTokensProbeEnv = "MAX_OUTPUT_TOKENS_PROBE_ENABLED"

	// The context probe doubles a filler prompt from the start size until the
	// upstream rejects it or the cap is accepted, then bisects the gap below
	// the first rejected size down to the resolution. Probe requests consume
	// prompt tokens on paid upstreams.
	contextLengthProbePromptTokens    = 4096
	contextLengthProbeMaxPromptTokens = 1_048_576
	contextLengthProbeResolution      = 4096

	// The max-output probe asks for more tokens than any model allows; the
	// requested value itself is never accepted as the parsed limit.
	maxOutputTokensProbeRequestedTokens = 1_000_000

	modelContextProbeTimeout          = 60 * time.Second
	modelContextProbeMaxResponseBytes = 64 << 10

	// Smallest context limit accepted from an error message; smaller numbers
	// are almost certainly not the model's context window.
	minProbedContextLength = 256
)

// modelContextProbesInFlight holds channel upstream models being probed right
// now, so concurrent saves never start the same probe twice. Completed probes
// are tracked durably by their database probe rows instead.
var modelContextProbesInFlight = struct {
	sync.Mutex
	keys map[string]struct{}
}{keys: make(map[string]struct{})}

var contextLimitErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)maximum context length is (\d[\d,]*)`),
	regexp.MustCompile(`(?i)context window (?:limit )?(?:is|of) (\d[\d,]*)`),
	regexp.MustCompile(`(?i)max(?:imum)?[ _](?:context|input)[ _](?:length|tokens?)(?: allowed)?(?: is| of|:|=)\s*(\d[\d,]*)`),
	regexp.MustCompile(`(?i)\d[\d,]* tokens? > (\d[\d,]*) maximum`),
}

var maxOutputLimitErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)supports at most (\d[\d,]*) (?:completion|output) tokens`),
	regexp.MustCompile(`(?i)> (\d[\d,]*),? which is the maximum allowed number of (?:output|completion) tokens`),
	regexp.MustCompile(`(?i)max(?:imum)?[ _](?:output|completion)[ _]tokens?(?: allowed)?(?: is| of|:|=)\s*(\d[\d,]*)`),
	regexp.MustCompile(`(?i)valid range of max_(?:completion_)?tokens is \[\s*\d+\s*,\s*(\d[\d,]*)\s*\]`),
	regexp.MustCompile(`(?i)max_(?:completion_|output_)?tokens[^.\d]{0,40}(?:less than or equal to|<=|at most|no more than|not exceed|cannot exceed)\s*(\d[\d,]*)`),
}

// parseExplicitLimitError returns the first limit stated by an upstream error
// body that matches one of patterns and satisfies accept, or 0.
func parseExplicitLimitError(statusCode int, body []byte, patterns []*regexp.Regexp, accept func(int) bool) int {
	if statusCode < http.StatusBadRequest {
		return 0
	}
	text := string(body)
	for _, pattern := range patterns {
		for _, match := range pattern.FindAllStringSubmatch(text, -1) {
			value, err := strconv.Atoi(strings.ReplaceAll(match[1], ",", ""))
			if err == nil && value > 0 && value <= math.MaxInt32 && accept(value) {
				return value
			}
		}
	}
	return 0
}

func parseContextLimitError(statusCode int, body []byte) int {
	return parseExplicitLimitError(statusCode, body, contextLimitErrorPatterns, func(value int) bool {
		return value >= minProbedContextLength
	})
}

func parseMaxOutputLimitError(statusCode int, body []byte) int {
	return parseExplicitLimitError(statusCode, body, maxOutputLimitErrorPatterns, func(value int) bool {
		return value < maxOutputTokensProbeRequestedTokens
	})
}

func claimModelContextProbe(channelID int, upstreamModel string) bool {
	key := fmt.Sprintf("%d:%s", channelID, upstreamModel)
	modelContextProbesInFlight.Lock()
	defer modelContextProbesInFlight.Unlock()
	if _, running := modelContextProbesInFlight.keys[key]; running {
		return false
	}
	modelContextProbesInFlight.keys[key] = struct{}{}
	return true
}

func releaseModelContextProbe(channelID int, upstreamModel string) {
	modelContextProbesInFlight.Lock()
	defer modelContextProbesInFlight.Unlock()
	delete(modelContextProbesInFlight.keys, fmt.Sprintf("%d:%s", channelID, upstreamModel))
}

// modelContextProbeJob probes one upstream model of a channel once and stores
// the result under every public model name the channel maps to it.
type modelContextProbeJob struct {
	publicModels  []string
	upstreamModel string
	probeContext  bool
	probeOutput   bool
}

// scheduleChannelModelContextProbes starts background probes for the models of
// a channel that have no probe row yet. Public names the channel maps to the
// same upstream model share one probe. The database probe row is the durable
// completion marker; the in-memory claim only stops concurrent duplicates.
func scheduleChannelModelContextProbes(channel *model.Channel) {
	probeContext := common.GetEnvOrDefaultBool(contextLengthProbeEnv, true)
	// Validate published output limits automatically. Providers normally reject
	// an oversized max_tokens before generation; set this to false to disable
	// the request-level check for providers with unusual semantics.
	probeOutput := common.GetEnvOrDefaultBool(maxOutputTokensProbeEnv, true)
	if (!probeContext && !probeOutput) || channel.Type != constant.ChannelTypeOpenAI {
		return
	}
	known, err := model.GetChannelModelContexts(channel.Id)
	if err != nil {
		common.SysLog(common.LogText("load channel model context metadata failed: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	probed, err := model.GetChannelProbeModelNames(channel.Id)
	if err != nil {
		common.SysLog(common.LogText("load channel model probe state failed: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	mapping := normalizeChannelModelMapping(channel)
	jobs := make([]modelContextProbeJob, 0)
	jobIndex := make(map[string]int)
	for _, publicModel := range normalizeModelNames(channel.GetModels()) {
		if _, alreadyProbed := probed[publicModel]; alreadyProbed {
			continue
		}
		upstreamModel := resolveChannelModelMapping(mapping, publicModel)
		if upstreamModel == "" {
			continue
		}
		index, ok := jobIndex[upstreamModel]
		if !ok {
			index = len(jobs)
			jobIndex[upstreamModel] = index
			jobs = append(jobs, modelContextProbeJob{upstreamModel: upstreamModel, probeOutput: probeOutput})
		}
		jobs[index].publicModels = append(jobs[index].publicModels, publicModel)
		jobs[index].probeContext = jobs[index].probeContext || (probeContext && known[publicModel].ContextLength <= 0)
	}
	jobs = slices.DeleteFunc(jobs, func(job modelContextProbeJob) bool {
		return (!job.probeContext && !job.probeOutput) || !claimModelContextProbe(channel.Id, job.upstreamModel)
	})
	if len(jobs) == 0 {
		return
	}
	probeChannel := *channel
	go func() {
		defer func() {
			for _, job := range jobs {
				releaseModelContextProbe(probeChannel.Id, job.upstreamModel)
			}
			if r := recover(); r != nil {
				common.SysError(common.LogText("model context probe panic: channel_id=%d, error=%v", probeChannel.Id, r))
			}
		}()
		for _, job := range jobs {
			runModelContextProbe(&probeChannel, job)
		}
	}()
}

// probeContextModelLimit returns the context limit an upstream states in an
// error, or else a conservative lower bound: the largest prompt_tokens the
// upstream reported for an accepted request. Using reported usage instead of
// the filler size keeps a provider that silently truncates prompts, or that
// tokenizes the filler differently, from inflating the bound.
func probeContextModelLimit(channel *model.Channel, modelName string) (int, error) {
	accepted, acceptedSize, rejectedSize := 0, 0, 0
	for size := contextLengthProbePromptTokens; size <= contextLengthProbeMaxPromptTokens; size *= 2 {
		outcome, err := sendContextLengthProbe(channel, modelName, size)
		if err != nil {
			return accepted, err
		}
		if outcome.limit > 0 {
			return outcome.limit, nil
		}
		if outcome.rejected {
			rejectedSize = size
			break
		}
		if outcome.promptTokens <= accepted {
			// The reported prompt stopped growing: the upstream truncates.
			return accepted, nil
		}
		accepted, acceptedSize = outcome.promptTokens, size
	}
	// A rejection before any acceptance may have an unrelated cause, so only
	// a gap above a request the upstream already accepted is bisected.
	if accepted == 0 || rejectedSize == 0 {
		return accepted, nil
	}
	for rejectedSize-acceptedSize > contextLengthProbeResolution {
		size := acceptedSize + (rejectedSize-acceptedSize)/2
		outcome, err := sendContextLengthProbe(channel, modelName, size)
		if err != nil {
			return accepted, err
		}
		if outcome.limit > 0 {
			return outcome.limit, nil
		}
		if outcome.rejected {
			rejectedSize = size
			continue
		}
		accepted, acceptedSize = max(accepted, outcome.promptTokens), size
	}
	return accepted, nil
}

type contextLengthProbeOutcome struct {
	promptTokens int  // prompt_tokens reported by an accepted request
	limit        int  // context limit stated explicitly by a rejection
	rejected     bool // client-error rejection that states no limit
}

// sendContextLengthProbe sends a filler prompt of roughly size tokens with
// max_tokens=1. Rate limits, server errors, and accepted responses without
// usage are errors, so they never shrink or inflate the probed bound.
func sendContextLengthProbe(channel *model.Channel, modelName string, size int) (contextLengthProbeOutcome, error) {
	status, body, err := probeModelLimitResponse(channel, map[string]any{
		"model":      modelName,
		"messages":   []map[string]string{{"role": "user", "content": strings.Repeat(" x", size)}},
		"max_tokens": 1,
	})
	if err != nil {
		return contextLengthProbeOutcome{}, err
	}
	if limit := parseContextLimitError(status, body); limit > 0 {
		return contextLengthProbeOutcome{limit: limit}, nil
	}
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		var response struct {
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
			} `json:"usage"`
		}
		if err := common.Unmarshal(body, &response); err != nil {
			return contextLengthProbeOutcome{}, err
		}
		if response.Usage.PromptTokens <= 0 {
			return contextLengthProbeOutcome{}, errors.New("accepted context probe reported no prompt_tokens")
		}
		return contextLengthProbeOutcome{promptTokens: response.Usage.PromptTokens}, nil
	case status == http.StatusBadRequest, status == http.StatusRequestEntityTooLarge, status == http.StatusUnprocessableEntity:
		return contextLengthProbeOutcome{rejected: true}, nil
	default:
		return contextLengthProbeOutcome{}, fmt.Errorf("context probe status code: %d", status)
	}
}

func runModelContextProbe(channel *model.Channel, job modelContextProbeJob) {
	var values model.ModelContextMetadata
	if job.probeContext {
		limit, err := probeContextModelLimit(channel, job.upstreamModel)
		if err != nil {
			common.SysLog(common.LogText("model context length probe failed: channel_id=%d, model=%s, error=%v", channel.Id, job.upstreamModel, err))
		}
		values.ContextLength = limit
		values.ContextWindow = limit
	}
	if job.probeOutput {
		status, body, err := probeModelLimitResponse(channel, map[string]any{
			"model":      job.upstreamModel,
			"messages":   []map[string]string{{"role": "user", "content": "Reply with OK only."}},
			"max_tokens": maxOutputTokensProbeRequestedTokens,
			"stop":       []string{"\n"},
		})
		if err != nil {
			common.SysLog(common.LogText("model max output probe failed: channel_id=%d, model=%s, error=%v", channel.Id, job.upstreamModel, err))
		} else {
			values.MaxOutputTokens = parseMaxOutputLimitError(status, body)
			if values.ContextLength <= 0 {
				values.ContextLength = parseContextLimitError(status, body)
				values.ContextWindow = values.ContextLength
			}
		}
	}
	// The channel may have been edited while the probe ran; a model it now
	// routes elsewhere keeps no result, so the edit's own probe decides it.
	current, err := model.GetChannelById(channel.Id, false)
	if err != nil {
		common.SysLog(common.LogText("reload channel after model context probe failed: channel_id=%d, error=%v", channel.Id, err))
		return
	}
	stale, _ := channelModelProbesInvalidatedByEdit(channel, current)
	for _, publicModel := range job.publicModels {
		if slices.Contains(stale, publicModel) {
			continue
		}
		if err := model.UpsertChannelProbeModelContext(channel.Id, publicModel, values); err != nil {
			common.SysLog(common.LogText("persist probed model context failed: channel_id=%d, model=%s, error=%v", channel.Id, publicModel, err))
		}
	}
}

// probeModelLimit posts one chat completion request and parses an explicit
// limit from the error response. Accepted requests yield 0.
func probeModelLimit(channel *model.Channel, request map[string]any, parse func(int, []byte) int) (int, error) {
	status, body, err := probeModelLimitResponse(channel, request)
	if err != nil {
		return 0, err
	}
	return parse(status, body), nil
}

func probeModelLimitResponse(channel *model.Channel, request map[string]any) (int, []byte, error) {
	payload, err := common.Marshal(request)
	if err != nil {
		return 0, nil, err
	}
	baseURL := constant.GetChannelBaseURL(channel.Type)
	if channel.GetBaseURL() != "" {
		baseURL = channel.GetBaseURL()
	}
	requestURL := fmt.Sprintf("%s/v1/chat/completions", baseURL)

	key, _, apiErr := channel.GetNextEnabledKey()
	if apiErr != nil {
		return 0, nil, fmt.Errorf("failed to get channel key: %w", apiErr)
	}
	key = strings.TrimSpace(key)
	headers, err := buildFetchModelsHeaders(channel, key)
	if err != nil {
		return 0, nil, sanitizeFetchModelsError(err, key)
	}
	headers.Set("Content-Type", "application/json")

	ctx, cancel := context.WithTimeout(context.Background(), modelContextProbeTimeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, sanitizeFetchModelsError(err, key)
	}
	for name, values := range headers {
		for _, value := range values {
			httpRequest.Header.Add(name, value)
		}
		if strings.EqualFold(name, "Host") {
			httpRequest.Host = headers.Get(name)
		}
	}
	setting := channel.GetSetting()
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return 0, nil, err
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return 0, nil, sanitizeAdvancedCustomRequestError(err, key, requestURL)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, modelContextProbeMaxResponseBytes))
	if err != nil {
		return 0, nil, err
	}
	return response.StatusCode, body, nil
}

func sanitizeFetchModelsError(err error, key string) error {
	if err == nil {
		return nil
	}

	// net/http includes the complete request URL in url.Error. Discovery routes
	// may put the API key in a custom query name or value, so never return that
	// wrapper to an API client.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}

	message := err.Error()
	key = strings.TrimSpace(key)
	if key != "" {
		message = strings.ReplaceAll(message, key, "[REDACTED]")
		message = strings.ReplaceAll(message, url.QueryEscape(key), "[REDACTED]")
		message = strings.ReplaceAll(message, url.PathEscape(key), "[REDACTED]")
	}
	return errors.New(message)
}

func sanitizeAdvancedCustomRequestError(err error, key string, requestURL string) error {
	err = sanitizeFetchModelsError(err, key)
	if err == nil {
		return nil
	}
	parsedURL, parseErr := url.Parse(requestURL)
	if parseErr != nil {
		return err
	}
	message := err.Error()
	for _, value := range parsedURL.Query() {
		for _, secret := range value {
			if secret == "" {
				continue
			}
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
			message = strings.ReplaceAll(message, url.QueryEscape(secret), "[REDACTED]")
			message = strings.ReplaceAll(message, url.PathEscape(secret), "[REDACTED]")
		}
	}
	if key != "" {
		message = strings.ReplaceAll(message, key, "[REDACTED]")
		message = strings.ReplaceAll(message, url.QueryEscape(key), "[REDACTED]")
		message = strings.ReplaceAll(message, url.PathEscape(key), "[REDACTED]")
	}
	return errors.New(message)
}

func getFetchModelsResponseBody(method string, requestURL string, channel *model.Channel, headers http.Header) ([]byte, error) {
	request, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
		if strings.EqualFold(name, "Host") {
			request.Host = headers.Get(name)
		}
	}
	setting := channel.GetSetting()
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status code: %d", response.StatusCode)
	}
	return io.ReadAll(response.Body)
}

// fetchChannelUpstreamModelIDs lists upstream model IDs without persisting
// capability metadata; used for previews of unsaved channel settings.
func fetchChannelUpstreamModelIDs(channel *model.Channel) ([]string, error) {
	ids, _, err := fetchChannelUpstreamModels(channel)
	return ids, err
}

// fetchChannelUpstreamModels lists upstream model IDs together with any
// capability metadata the model-list endpoint reports, keyed by upstream ID.
func fetchChannelUpstreamModels(channel *model.Channel) ([]string, map[string]model.ModelContextMetadata, error) {
	if channel.Type == constant.ChannelTypeTaskPlugin {
		plugin, ok := jsplugin.DefaultRegistry.Get(channel.GetSetting().TaskPluginKey)
		if !ok {
			return nil, nil, fmt.Errorf("task plugin %q is not registered", channel.GetSetting().TaskPluginKey)
		}
		return normalizeModelNames(plugin.Meta.Models), nil, nil
	}
	baseURL := constant.GetChannelBaseURL(channel.Type)
	if channel.GetBaseURL() != "" {
		baseURL = channel.GetBaseURL()
	}

	if channel.Type == constant.ChannelTypeOllama {
		key := strings.TrimSpace(strings.Split(channel.Key, "\n")[0])
		models, err := ollama.FetchOllamaModels(baseURL, key)
		if err != nil {
			return nil, nil, err
		}
		return normalizeModelNames(lo.Map(models, func(item ollama.OllamaModel, _ int) string {
			return item.Name
		})), nil, nil
	}

	if channel.Type == constant.ChannelTypeGemini {
		key, _, apiErr := channel.GetNextEnabledKey()
		if apiErr != nil {
			return nil, nil, fmt.Errorf("failed to get channel key: %w", apiErr)
		}
		key = strings.TrimSpace(key)
		models, err := gemini.FetchGeminiModels(baseURL, key, channel.GetSetting())
		if err != nil {
			return nil, nil, err
		}
		return normalizeModelNames(models), nil, nil
	}

	if constant.IsAdvancedCustomChannel(channel.Type) {
		return fetchAdvancedCustomUpstreamModels(channel, baseURL)
	}

	if channel.Type == constant.ChannelTypeCodex {
		ids, err := service.FetchCodexChannelModels(channel)
		return ids, nil, err
	}

	var url string
	switch channel.Type {
	case constant.ChannelTypeAli:
		url = fmt.Sprintf("%s/compatible-mode/v1/models", baseURL)
	case constant.ChannelTypeZhipu_v4:
		if plan, ok := constant.ChannelSpecialBases[baseURL]; ok && plan.OpenAIBaseURL != "" {
			url = fmt.Sprintf("%s/models", plan.OpenAIBaseURL)
		} else {
			url = fmt.Sprintf("%s/api/paas/v4/models", baseURL)
		}
	case constant.ChannelTypeVolcEngine:
		// 火山方舟 OpenAI 兼容 API 根路径是 /api/v3（chat/embeddings 均为
		// {base}/api/v3/...，见 relay/channel/volcengine 的 GetRequestURL），
		// 不存在 /v1/models 端点。原拼接会导致「获取模型列表」固定 404 失败。
		if plan, ok := constant.ChannelSpecialBases[baseURL]; ok && plan.OpenAIBaseURL != "" {
			url = fmt.Sprintf("%s/v1/models", plan.OpenAIBaseURL)
		} else {
			url = fmt.Sprintf("%s/api/v3/models", baseURL)
		}
	case constant.ChannelTypeMoonshot:
		if plan, ok := constant.ChannelSpecialBases[baseURL]; ok && plan.OpenAIBaseURL != "" {
			url = fmt.Sprintf("%s/models", plan.OpenAIBaseURL)
		} else {
			url = fmt.Sprintf("%s/v1/models", baseURL)
		}
	default:
		url = fmt.Sprintf("%s/v1/models", baseURL)
	}

	key, _, apiErr := channel.GetNextEnabledKey()
	if apiErr != nil {
		return nil, nil, fmt.Errorf("failed to get channel key: %w", apiErr)
	}
	key = strings.TrimSpace(key)

	headers, err := buildFetchModelsHeaders(channel, key)
	if err != nil {
		return nil, nil, sanitizeFetchModelsError(err, key)
	}

	body, err := getFetchModelsResponseBody(http.MethodGet, url, channel, headers)
	if err != nil {
		return nil, nil, sanitizeAdvancedCustomRequestError(err, key, url)
	}

	var result OpenAIModelsResponse
	if err := common.Unmarshal(body, &result); err != nil {
		return nil, nil, err
	}
	ids := lo.Map(result.Data, func(item OpenAIModel, _ int) string {
		return upstreamListedModelName(item.ID, channel.Type)
	})
	return normalizeModelNames(ids), collectOpenAIModelContextMetadata(result.Data, channel.Type), nil
}

func fetchAdvancedCustomUpstreamModels(channel *model.Channel, baseURL string) ([]string, map[string]model.ModelContextMetadata, error) {
	key, _, apiErr := channel.GetNextEnabledKey()
	if apiErr != nil {
		return nil, nil, fmt.Errorf("failed to get channel key: %w", apiErr)
	}
	key = strings.TrimSpace(key)

	info := &relaycommon.RelayInfo{
		RelayFormat:    types.RelayFormatOpenAI,
		RelayMode:      relayconstant.RelayModeUnknown,
		RequestURLPath: dto.AdvancedCustomModelListPath,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          channel.Type,
			ChannelBaseUrl:       baseURL,
			ApiKey:               key,
			ChannelOtherSettings: channel.GetOtherSettings(),
		},
	}

	adaptor := &advancedcustom.Adaptor{}
	url, headers, err := adaptor.BuildModelListRequest(info)
	if err != nil {
		return nil, nil, sanitizeFetchModelsError(err, key)
	}
	if err := applyFetchModelsHeaderOverrides(channel, key, headers); err != nil {
		return nil, nil, sanitizeFetchModelsError(err, key)
	}

	body, err := getFetchModelsResponseBody(http.MethodGet, url, channel, headers)
	if err != nil {
		return nil, nil, sanitizeFetchModelsError(err, key)
	}
	return parseOpenAIModelList(body)
}

func updateChannelUpstreamModelSettings(channel *model.Channel, settings dto.ChannelOtherSettings, updateModels bool) error {
	channel.SetOtherSettings(settings)
	updates := map[string]any{
		"settings": channel.OtherSettings,
	}
	if updateModels {
		updates["models"] = channel.Models
	}
	return model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id).Updates(updates).Error
}

func checkAndPersistChannelUpstreamModelUpdates(
	channel *model.Channel,
	settings *dto.ChannelOtherSettings,
	force bool,
	allowAutoApply bool,
) (modelsChanged bool, autoAdded int, err error) {
	now := common.GetTimestamp()
	if !force {
		minInterval := getUpstreamModelUpdateMinCheckIntervalSeconds()
		if settings.UpstreamModelUpdateLastCheckTime > 0 &&
			now-settings.UpstreamModelUpdateLastCheckTime < minInterval {
			return false, 0, nil
		}
	}

	pendingAddModels, pendingRemoveModels, fetchErr := collectPendingUpstreamModelChanges(channel, *settings)
	settings.UpstreamModelUpdateLastCheckTime = now
	if fetchErr != nil {
		if err = updateChannelUpstreamModelSettings(channel, *settings, false); err != nil {
			return false, 0, err
		}
		return false, 0, fetchErr
	}

	if allowAutoApply && settings.UpstreamModelUpdateAutoSyncEnabled && len(pendingAddModels) > 0 {
		originModels := normalizeModelNames(channel.GetModels())
		mergedModels := mergeModelNames(originModels, pendingAddModels)
		if len(mergedModels) > len(originModels) {
			channel.Models = strings.Join(mergedModels, ",")
			autoAdded = len(mergedModels) - len(originModels)
			modelsChanged = true
		}
		settings.UpstreamModelUpdateLastDetectedModels = []string{}
	} else {
		settings.UpstreamModelUpdateLastDetectedModels = pendingAddModels
	}
	settings.UpstreamModelUpdateLastRemovedModels = pendingRemoveModels

	if err = updateChannelUpstreamModelSettings(channel, *settings, modelsChanged); err != nil {
		return false, autoAdded, err
	}
	if modelsChanged {
		if err = channel.UpdateAbilities(nil); err != nil {
			return true, autoAdded, err
		}
	}
	return modelsChanged, autoAdded, nil
}

func refreshChannelRuntimeCache() {
	if common.MemoryCacheEnabled {
		func() {
			defer func() {
				if r := recover(); r != nil {
					common.SysLog(common.LogText("InitChannelCache panic: %v", r))
				}
			}()
			model.InitChannelCache()
		}()
	}
}

func shouldSendUpstreamModelUpdateNotification(now int64, changedChannels int, failedChannels int) bool {
	if changedChannels <= 0 && failedChannels <= 0 {
		return true
	}

	channelUpstreamModelUpdateNotifyState.Lock()
	defer channelUpstreamModelUpdateNotifyState.Unlock()

	if channelUpstreamModelUpdateNotifyState.lastNotifiedAt > 0 &&
		now-channelUpstreamModelUpdateNotifyState.lastNotifiedAt < channelUpstreamModelUpdateNotifySuppressWindowSeconds &&
		channelUpstreamModelUpdateNotifyState.lastChangedChannels == changedChannels &&
		channelUpstreamModelUpdateNotifyState.lastFailedChannels == failedChannels {
		return false
	}

	channelUpstreamModelUpdateNotifyState.lastNotifiedAt = now
	channelUpstreamModelUpdateNotifyState.lastChangedChannels = changedChannels
	channelUpstreamModelUpdateNotifyState.lastFailedChannels = failedChannels
	return true
}

func buildUpstreamModelUpdateTaskNotificationContent(
	lang string,
	checkedChannels int,
	changedChannels int,
	detectedAddModels int,
	detectedRemoveModels int,
	autoAddedModels int,
	failedChannelIDs []int,
	channelSummaries []upstreamModelUpdateChannelSummary,
	addModelSamples []string,
	removeModelSamples []string,
) string {
	var builder strings.Builder
	failedChannels := len(failedChannelIDs)
	builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateSummary, map[string]any{
		"Checked":   checkedChannels,
		"Changed":   changedChannels,
		"Added":     detectedAddModels,
		"Removed":   detectedRemoveModels,
		"AutoAdded": autoAddedModels,
		"Failed":    failedChannels,
	}))

	if len(channelSummaries) > 0 {
		displayCount := min(len(channelSummaries), channelUpstreamModelUpdateNotifyMaxChannelDetails)
		builder.WriteString("\n\n")
		builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateChangedChannels, map[string]any{
			"Shown": displayCount,
			"Total": len(channelSummaries),
		}))
		for _, summary := range channelSummaries[:displayCount] {
			builder.WriteString(fmt.Sprintf("\n- %s (+%d / -%d)", summary.ChannelName, summary.AddCount, summary.RemoveCount))
		}
		if len(channelSummaries) > displayCount {
			builder.WriteString("\n- ")
			builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateMoreChannels, map[string]any{
				"Count": len(channelSummaries) - displayCount,
			}))
		}
	}

	normalizedAddModelSamples := normalizeModelNames(addModelSamples)
	if len(normalizedAddModelSamples) > 0 {
		displayCount := min(len(normalizedAddModelSamples), channelUpstreamModelUpdateNotifyMaxModelDetails)
		builder.WriteString("\n\n")
		builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateAddedModels, map[string]any{
			"Shown":  displayCount,
			"Total":  len(normalizedAddModelSamples),
			"Models": strings.Join(normalizedAddModelSamples[:displayCount], ", "),
		}))
		if len(normalizedAddModelSamples) > displayCount {
			builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateMoreOmitted, map[string]any{
				"Count": len(normalizedAddModelSamples) - displayCount,
			}))
		}
	}

	normalizedRemoveModelSamples := normalizeModelNames(removeModelSamples)
	if len(normalizedRemoveModelSamples) > 0 {
		displayCount := min(len(normalizedRemoveModelSamples), channelUpstreamModelUpdateNotifyMaxModelDetails)
		builder.WriteString("\n\n")
		builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateRemovedModels, map[string]any{
			"Shown":  displayCount,
			"Total":  len(normalizedRemoveModelSamples),
			"Models": strings.Join(normalizedRemoveModelSamples[:displayCount], ", "),
		}))
		if len(normalizedRemoveModelSamples) > displayCount {
			builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateMoreOmitted, map[string]any{
				"Count": len(normalizedRemoveModelSamples) - displayCount,
			}))
		}
	}

	if failedChannels > 0 {
		displayCount := min(failedChannels, channelUpstreamModelUpdateNotifyMaxFailedChannelIDs)
		displayIDs := lo.Map(failedChannelIDs[:displayCount], func(channelID int, _ int) string {
			return fmt.Sprintf("%d", channelID)
		})
		builder.WriteString("\n\n")
		builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateFailedChannels, map[string]any{
			"Shown": displayCount,
			"Total": failedChannels,
			"Ids":   strings.Join(displayIDs, ", "),
		}))
		if failedChannels > displayCount {
			builder.WriteString(i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateMoreOmitted, map[string]any{
				"Count": failedChannels - displayCount,
			}))
		}
	}
	return builder.String()
}

type upstreamModelUpdateSummary struct {
	CheckedChannels      int `json:"checked_channels"`
	ChangedChannels      int `json:"changed_channels"`
	DetectedAddModels    int `json:"detected_add_models"`
	DetectedRemoveModels int `json:"detected_remove_models"`
	FailedChannels       int `json:"failed_channels"`
	AutoAddedModels      int `json:"auto_added_models"`
}

// runChannelUpstreamModelUpdateTaskOnce runs one synchronous upstream model
// detection cycle and returns a summary for system task history. It honors ctx
// cancellation between batches so a runner that loses its lease stops promptly.
// force bypasses the per-channel minimum check interval and allowAutoApply lets
// channels with auto-sync enabled adopt detected models automatically. The
// scheduled job calls (force=false, allowAutoApply=true); the manual "detect
// all" trigger calls (force=true, allowAutoApply=false) so it always re-checks
// and only stages changes for explicit review.
func runChannelUpstreamModelUpdateTaskOnce(ctx context.Context, force bool, allowAutoApply bool, report func(processed, total int)) upstreamModelUpdateSummary {
	checkedChannels := 0
	failedChannels := 0
	failedChannelIDs := make([]int, 0)
	changedChannels := 0
	detectedAddModels := 0
	detectedRemoveModels := 0
	autoAddedModels := 0
	channelSummaries := make([]upstreamModelUpdateChannelSummary, 0)
	addModelSamples := make([]string, 0)
	removeModelSamples := make([]string, 0)
	refreshNeeded := false

	// Count the enabled channels up front so progress can be reported as a
	// percentage; a count error is non-fatal (progress just won't show a %).
	var totalChannels int64
	if err := model.DB.Model(&model.Channel{}).Where("status = ?", common.ChannelStatusEnabled).Count(&totalChannels).Error; err != nil {
		totalChannels = 0
	}
	processed := 0

	lastID := 0
scanLoop:
	for {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		var channels []*model.Channel
		query := model.DB.
			Select(channelUpstreamModelUpdateSelectFields).
			Where("status = ?", common.ChannelStatusEnabled).
			Order("id asc").
			Limit(channelUpstreamModelUpdateTaskBatchSize)
		if lastID > 0 {
			query = query.Where("id > ?", lastID)
		}
		err := query.Find(&channels).Error
		if err != nil {
			common.SysLog(common.LogText("upstream model update task query failed: %v", err))
			break
		}
		if len(channels) == 0 {
			break
		}
		lastID = channels[len(channels)-1].Id

		for _, channel := range channels {
			if channel == nil {
				continue
			}
			if ctx != nil && ctx.Err() != nil {
				break scanLoop
			}

			processed++
			if report != nil {
				report(processed, int(totalChannels))
			}

			settings := channel.GetOtherSettings()
			if !settings.UpstreamModelUpdateCheckEnabled {
				continue
			}

			checkedChannels++
			modelsChanged, autoAdded, err := checkAndPersistChannelUpstreamModelUpdates(channel, &settings, force, allowAutoApply)
			if err != nil {
				failedChannels++
				failedChannelIDs = append(failedChannelIDs, channel.Id)
				common.SysLog(common.LogText("upstream model update check failed: channel_id=%d channel_name=%s err=%v", channel.Id, channel.Name, err))
				continue
			}
			currentAddModels := normalizeModelNames(settings.UpstreamModelUpdateLastDetectedModels)
			currentRemoveModels := normalizeModelNames(settings.UpstreamModelUpdateLastRemovedModels)
			currentAddCount := len(currentAddModels) + autoAdded
			currentRemoveCount := len(currentRemoveModels)
			detectedAddModels += currentAddCount
			detectedRemoveModels += currentRemoveCount
			if currentAddCount > 0 || currentRemoveCount > 0 {
				changedChannels++
				channelSummaries = append(channelSummaries, upstreamModelUpdateChannelSummary{
					ChannelName: channel.Name,
					AddCount:    currentAddCount,
					RemoveCount: currentRemoveCount,
				})
			}
			addModelSamples = mergeModelNames(addModelSamples, currentAddModels)
			removeModelSamples = mergeModelNames(removeModelSamples, currentRemoveModels)
			if modelsChanged {
				refreshNeeded = true
			}
			autoAddedModels += autoAdded

			if common.RequestInterval > 0 {
				if ctx == nil {
					time.Sleep(common.RequestInterval)
				} else {
					select {
					case <-ctx.Done():
						break scanLoop
					case <-time.After(common.RequestInterval):
					}
				}
			}
		}

		if len(channels) < channelUpstreamModelUpdateTaskBatchSize {
			break
		}
	}

	if report != nil && (ctx == nil || ctx.Err() == nil) {
		report(int(totalChannels), int(totalChannels)) // mark complete only when the full scan finished
	}

	if refreshNeeded {
		refreshChannelRuntimeCache()
	}

	summary := upstreamModelUpdateSummary{
		CheckedChannels:      checkedChannels,
		ChangedChannels:      changedChannels,
		DetectedAddModels:    detectedAddModels,
		DetectedRemoveModels: detectedRemoveModels,
		FailedChannels:       failedChannels,
		AutoAddedModels:      autoAddedModels,
	}

	if checkedChannels > 0 || common.DebugEnabled {
		common.SysLog(common.LogText(
			"upstream model update task done: checked_channels=%d changed_channels=%d detected_add_models=%d detected_remove_models=%d failed_channels=%d auto_added_models=%d",
			checkedChannels,
			changedChannels,
			detectedAddModels,
			detectedRemoveModels,
			failedChannels,
			autoAddedModels,
		))
	}
	if changedChannels > 0 || failedChannels > 0 {
		now := common.GetTimestamp()
		if !shouldSendUpstreamModelUpdateNotification(now, changedChannels, failedChannels) {
			common.SysLog(common.LogText(
				"upstream model update notification skipped in 24h window: changed_channels=%d failed_channels=%d",
				changedChannels,
				failedChannels,
			))
			return summary
		}
		service.NotifyUpstreamModelUpdateWatchers(func(lang string) (string, string) {
			return i18n.Translate(lang, i18n.MsgChannelUpstreamUpdateNotifySubject),
				buildUpstreamModelUpdateTaskNotificationContent(
					lang,
					checkedChannels,
					changedChannels,
					detectedAddModels,
					detectedRemoveModels,
					autoAddedModels,
					failedChannelIDs,
					channelSummaries,
					addModelSamples,
					removeModelSamples,
				)
		})
	}
	return summary
}

func ApplyChannelUpstreamModelUpdates(c *gin.Context) {
	var req applyChannelUpstreamModelUpdatesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiError(c, err)
		return
	}
	if req.ID <= 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "invalid channel id",
		})
		return
	}

	channel, err := model.GetChannelById(req.ID, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	beforeSettings := channel.GetOtherSettings()
	ignoredModels := intersectModelNames(req.IgnoreModels, beforeSettings.UpstreamModelUpdateLastDetectedModels)

	addedModels, removedModels, remainingModels, remainingRemoveModels, modelsChanged, err := applyChannelUpstreamModelUpdates(
		channel,
		req.AddModels,
		req.IgnoreModels,
		req.RemoveModels,
	)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	if modelsChanged {
		refreshChannelRuntimeCache()
	}

	recordManageAudit(c, "channel.upstream_apply", map[string]any{
		"id": channel.Id,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"id":                      channel.Id,
			"added_models":            addedModels,
			"removed_models":          removedModels,
			"ignored_models":          ignoredModels,
			"remaining_models":        remainingModels,
			"remaining_remove_models": remainingRemoveModels,
			"models":                  channel.Models,
			"settings":                channel.OtherSettings,
		},
	})
}

func DetectChannelUpstreamModelUpdates(c *gin.Context) {
	var req applyChannelUpstreamModelUpdatesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiError(c, err)
		return
	}
	if req.ID <= 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "invalid channel id",
		})
		return
	}

	channel, err := model.GetChannelById(req.ID, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	settings := channel.GetOtherSettings()
	modelsChanged, autoAdded, err := checkAndPersistChannelUpstreamModelUpdates(channel, &settings, true, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if modelsChanged {
		refreshChannelRuntimeCache()
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": detectChannelUpstreamModelUpdatesResult{
			ChannelID:       channel.Id,
			ChannelName:     channel.Name,
			AddModels:       normalizeModelNames(settings.UpstreamModelUpdateLastDetectedModels),
			RemoveModels:    normalizeModelNames(settings.UpstreamModelUpdateLastRemovedModels),
			LastCheckTime:   settings.UpstreamModelUpdateLastCheckTime,
			AutoAddedModels: autoAdded,
		},
	})
}

func applyChannelUpstreamModelUpdates(
	channel *model.Channel,
	addModelsInput []string,
	ignoreModelsInput []string,
	removeModelsInput []string,
) (
	addedModels []string,
	removedModels []string,
	remainingModels []string,
	remainingRemoveModels []string,
	modelsChanged bool,
	err error,
) {
	settings := channel.GetOtherSettings()
	pendingAddModels := normalizeModelNames(settings.UpstreamModelUpdateLastDetectedModels)
	pendingRemoveModels := normalizeModelNames(settings.UpstreamModelUpdateLastRemovedModels)
	addModels := intersectModelNames(addModelsInput, pendingAddModels)
	ignoreModels := intersectModelNames(ignoreModelsInput, pendingAddModels)
	removeModels := intersectModelNames(removeModelsInput, pendingRemoveModels)
	removeModels = subtractModelNames(removeModels, addModels)

	originModels := normalizeModelNames(channel.GetModels())
	nextModels := applySelectedModelChanges(originModels, addModels, removeModels)
	modelsChanged = !slices.Equal(originModels, nextModels)
	if modelsChanged {
		channel.Models = strings.Join(nextModels, ",")
	}

	settings.UpstreamModelUpdateIgnoredModels = mergeModelNames(settings.UpstreamModelUpdateIgnoredModels, ignoreModels)
	if len(addModels) > 0 {
		settings.UpstreamModelUpdateIgnoredModels = subtractModelNames(settings.UpstreamModelUpdateIgnoredModels, addModels)
	}
	remainingModels = subtractModelNames(pendingAddModels, append(addModels, ignoreModels...))
	remainingRemoveModels = subtractModelNames(pendingRemoveModels, removeModels)
	settings.UpstreamModelUpdateLastDetectedModels = remainingModels
	settings.UpstreamModelUpdateLastRemovedModels = remainingRemoveModels
	settings.UpstreamModelUpdateLastCheckTime = common.GetTimestamp()

	if err := updateChannelUpstreamModelSettings(channel, settings, modelsChanged); err != nil {
		return nil, nil, nil, nil, false, err
	}

	if modelsChanged {
		if err := channel.UpdateAbilities(nil); err != nil {
			return addModels, removeModels, remainingModels, remainingRemoveModels, true, err
		}
	}
	return addModels, removeModels, remainingModels, remainingRemoveModels, modelsChanged, nil
}

func collectPendingApplyUpstreamModelChanges(settings dto.ChannelOtherSettings) (pendingAddModels []string, pendingRemoveModels []string) {
	return normalizeModelNames(settings.UpstreamModelUpdateLastDetectedModels), normalizeModelNames(settings.UpstreamModelUpdateLastRemovedModels)
}

func findEnabledChannelsAfterID(lastID int, batchSize int) ([]*model.Channel, error) {
	var channels []*model.Channel
	query := model.DB.
		Select(channelUpstreamModelUpdateSelectFields).
		Where("status = ?", common.ChannelStatusEnabled).
		Order("id asc").
		Limit(batchSize)
	if lastID > 0 {
		query = query.Where("id > ?", lastID)
	}
	return channels, query.Find(&channels).Error
}

func ApplyAllChannelUpstreamModelUpdates(c *gin.Context) {
	results := make([]applyAllChannelUpstreamModelUpdatesResult, 0)
	failed := make([]int, 0)
	refreshNeeded := false
	addedModelCount := 0
	removedModelCount := 0

	lastID := 0
	for {
		channels, err := findEnabledChannelsAfterID(lastID, channelUpstreamModelUpdateTaskBatchSize)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if len(channels) == 0 {
			break
		}
		lastID = channels[len(channels)-1].Id

		for _, channel := range channels {
			if channel == nil {
				continue
			}

			settings := channel.GetOtherSettings()
			if !settings.UpstreamModelUpdateCheckEnabled {
				continue
			}

			pendingAddModels, pendingRemoveModels := collectPendingApplyUpstreamModelChanges(settings)
			if len(pendingAddModels) == 0 && len(pendingRemoveModels) == 0 {
				continue
			}

			addedModels, removedModels, remainingModels, remainingRemoveModels, modelsChanged, err := applyChannelUpstreamModelUpdates(
				channel,
				pendingAddModels,
				nil,
				pendingRemoveModels,
			)
			if err != nil {
				failed = append(failed, channel.Id)
				continue
			}
			if modelsChanged {
				refreshNeeded = true
			}
			addedModelCount += len(addedModels)
			removedModelCount += len(removedModels)
			results = append(results, applyAllChannelUpstreamModelUpdatesResult{
				ChannelID:             channel.Id,
				ChannelName:           channel.Name,
				AddedModels:           addedModels,
				RemovedModels:         removedModels,
				RemainingModels:       remainingModels,
				RemainingRemoveModels: remainingRemoveModels,
			})
		}

		if len(channels) < channelUpstreamModelUpdateTaskBatchSize {
			break
		}
	}

	if refreshNeeded {
		refreshChannelRuntimeCache()
	}

	recordManageAudit(c, "channel.upstream_apply_all", map[string]any{
		"count": len(results),
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"processed_channels": len(results),
			"added_models":       addedModelCount,
			"removed_models":     removedModelCount,
			"failed_channel_ids": failed,
			"results":            results,
		},
	})
}

// DetectAllChannelUpstreamModelUpdates enqueues a model_update system task
// (manual variant) instead of scanning inline. Routing the manual trigger
// through the framework gives it the same cross-instance lease dedup and run
// history as the scheduled scan. If any model_update task is already active, the
// manual run is rejected so the caller does not mistake a scheduled run for this
// manual one.
func DetectAllChannelUpstreamModelUpdates(c *gin.Context) {
	task, created, err := service.EnqueueSystemTask(model.SystemTaskTypeModelUpdate, modelUpdateTaskPayload{Manual: true})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !created {
		msg := common.NewMessage("A model update task is already running or queued. Cannot start this manual task")
		common.ApiErrorStatus(c, http.StatusConflict, msg, gin.H{"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
			"type":    task.Type,
		}})
		return
	}

	recordManageAudit(c, "channel.upstream_detect_all", map[string]any{
		"task_id": task.TaskID,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
		},
	})
}

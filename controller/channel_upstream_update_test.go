package controller

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAdvancedCustomModelListChannel(baseURL string, key string, upstreamPath string, auth *dto.AdvancedCustomRouteAuth) *model.Channel {
	config := &dto.AdvancedCustomConfig{
		Routes: []dto.AdvancedCustomRoute{
			{
				IncomingPath: dto.AdvancedCustomModelListPath,
				UpstreamPath: upstreamPath,
				Converter:    "none",
				Auth:         auth,
			},
		},
	}
	channel := &model.Channel{
		Type:    constant.ChannelTypeAdvancedCustom,
		Key:     key,
		BaseURL: &baseURL,
	}
	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: config})
	return channel
}

func TestParseOpenAIModelIDsStrictResponseContract(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		want      []string
		wantError string
	}{
		{name: "malformed JSON", body: `{"data":`, wantError: "invalid OpenAI Models response"},
		{name: "missing data", body: `{"object":"list"}`, wantError: "data is required"},
		{name: "null data", body: `{"data":null}`, wantError: "data is required"},
		{name: "empty data", body: `{"data":[]}`, wantError: "no valid model IDs"},
		{name: "all IDs empty", body: `{"data":[{"id":""},{"id":"   "}]}`, wantError: "no valid model IDs"},
		{
			name: "filters empty IDs and normalizes valid IDs",
			body: `{"data":[{"id":" gpt-4.1 "},{"id":""},{"id":"gpt-4.1"},{"id":"o3"}]}`,
			want: []string{"gpt-4.1", "o3"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			models, _, err := parseOpenAIModelList([]byte(test.body))
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Nil(t, models)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, models)
		})
	}
}

func TestFetchAdvancedCustomModelsAppliesHeaderOverrideAfterRouteAuth(t *testing.T) {
	type receivedRequest struct {
		Headers http.Header
		Host    string
	}
	received := make(chan receivedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- receivedRequest{Headers: r.Header.Clone(), Host: r.Host}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1"}]}`))
	}))
	defer server.Close()

	channel := newAdvancedCustomModelListChannel(server.URL, "secret-key", "/provider/models", &dto.AdvancedCustomRouteAuth{
		Type:  dto.AdvancedCustomAuthTypeHeader,
		Name:  "X-Route-Key",
		Value: "route-{api_key}",
	})
	headerOverride := `{
		"X-Route-Key":"global-{api_key}",
		"X-Static":"static-value",
		"X-Client":"{client_header:X-Client}",
		"Host":"models.example.test",
		"*":""
	}`
	channel.HeaderOverride = &headerOverride

	models, err := fetchChannelUpstreamModelIDs(channel)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-4.1"}, models)

	request := <-received
	require.Equal(t, "global-secret-key", request.Headers.Get("X-Route-Key"))
	require.Equal(t, "static-value", request.Headers.Get("X-Static"))
	require.Empty(t, request.Headers.Get("X-Client"))
	require.Equal(t, "models.example.test", request.Host)
}

func TestFetchAdvancedCustomModelsUsesEnabledSavedMultiKey(t *testing.T) {
	authorization := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1-mini"}]}`))
	}))
	defer server.Close()

	channel := newAdvancedCustomModelListChannel(server.URL, "disabled-key\nenabled-key", "/v1/models", nil)
	channel.ChannelInfo = model.ChannelInfo{
		IsMultiKey: true,
		MultiKeyStatusList: map[int]int{
			0: common.ChannelStatusManuallyDisabled,
			1: common.ChannelStatusEnabled,
		},
	}

	models, err := fetchChannelUpstreamModelIDs(channel)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-4.1-mini"}, models)
	require.Equal(t, "Bearer enabled-key", <-authorization)
}

func TestFetchAdvancedCustomModelsRejectsNonOKResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"data":[{"id":"must-not-be-used"}]}`))
	}))
	defer server.Close()

	channel := newAdvancedCustomModelListChannel(server.URL, "secret-key", "/v1/models", nil)
	models, err := fetchChannelUpstreamModelIDs(channel)
	require.ErrorContains(t, err, "status code: 502")
	require.Nil(t, models)
}

func TestFetchAdvancedCustomModelsRedactsQueryKeyFromTransportErrors(t *testing.T) {
	const secret = "secret key/+"
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	baseURL := server.URL
	server.Close()

	channel := newAdvancedCustomModelListChannel(baseURL, secret, "/v1/models", &dto.AdvancedCustomRouteAuth{
		Type:  dto.AdvancedCustomAuthTypeQuery,
		Name:  "custom-token",
		Value: "prefix-{api_key}",
	})

	_, err := fetchChannelUpstreamModelIDs(channel)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.NotContains(t, err.Error(), "custom-token")
	require.NotContains(t, err.Error(), "prefix-")

	direct := sanitizeFetchModelsError(&url.Error{
		Op:  http.MethodGet,
		URL: baseURL + "/v1/models?custom-token=prefix-" + url.QueryEscape(secret),
		Err: errors.New("connection refused"),
	}, secret)
	require.EqualError(t, direct, "connection refused")

	queryValue := "prefix-" + secret
	queryError := sanitizeAdvancedCustomRequestError(
		errors.New("dial "+queryValue+": connection refused"),
		queryValue,
		baseURL+"/v1/models?custom-token="+url.QueryEscape(queryValue),
	)
	require.NotContains(t, queryError.Error(), queryValue)
	require.EqualError(t, queryError, "dial [REDACTED]: connection refused")
}

func TestFetchOrdinaryOpenAIModelsKeepsExistingEmptyDataBehavior(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list"}`))
	}))
	defer server.Close()

	baseURL := server.URL
	channel := &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Key:     "ordinary-key",
		BaseURL: &baseURL,
	}
	models, err := fetchChannelUpstreamModelIDs(channel)
	require.NoError(t, err)
	require.Empty(t, models)
}

func TestFetchModelsAdvancedCustomCreatePreview(t *testing.T) {
	receivedAuthorization := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuthorization <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"preview-model"}]}`))
	}))
	defer server.Close()

	config := dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
		IncomingPath: dto.AdvancedCustomModelListPath,
		UpstreamPath: "/preview/models",
		Converter:    "none",
	}}}
	configBytes, err := common.Marshal(config)
	require.NoError(t, err)
	rawConfig := string(configBytes)
	baseURL := server.URL
	emptyProxy := ""
	req := fetchModelsRequest{
		BaseURL:        &baseURL,
		Type:           constant.ChannelTypeAdvancedCustom,
		Key:            "create-preview-key",
		AdvancedCustom: &rawConfig,
		Proxy:          &emptyProxy,
	}
	body, err := common.Marshal(req)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/fetch_models", bytes.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	FetchModels(ctx)

	var response struct {
		Success bool     `json:"success"`
		Message string   `json:"message"`
		Data    []string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success, response.Message)
	require.Equal(t, []string{"preview-model"}, response.Data)
	require.Equal(t, "Bearer create-preview-key", <-receivedAuthorization)
}

func TestFetchModelsAdvancedCustomEditPreviewUsesSavedKeyAndExplicitClears(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	receivedHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders <- r.Header.Clone()
		_, _ = w.Write([]byte(`{"data":[{"id":"edited-preview-model"}]}`))
	}))
	defer server.Close()

	savedChannel := newAdvancedCustomModelListChannel("http://127.0.0.1:1", "disabled-saved-key\nenabled-saved-key", "/saved/models", nil)
	savedChannel.Name = "saved advanced channel"
	savedChannel.Models = "old-model"
	savedChannel.ChannelInfo = model.ChannelInfo{
		IsMultiKey: true,
		MultiKeyStatusList: map[int]int{
			0: common.ChannelStatusManuallyDisabled,
			1: common.ChannelStatusEnabled,
		},
	}
	savedHeaderOverride := `{"X-Saved":"must-not-be-sent"}`
	savedChannel.HeaderOverride = &savedHeaderOverride
	savedChannel.SetSetting(dto.ChannelSettings{Proxy: "http://127.0.0.1:1"})
	require.NoError(t, db.Create(savedChannel).Error)

	preserved, err := buildAdvancedCustomModelPreviewChannel(fetchModelsRequest{ChannelID: savedChannel.Id})
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1", preserved.GetBaseURL())
	require.Equal(t, savedHeaderOverride, *preserved.HeaderOverride)
	require.Equal(t, "http://127.0.0.1:1", preserved.GetSetting().Proxy)

	previewConfig := dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
		IncomingPath: dto.AdvancedCustomModelListPath,
		UpstreamPath: "/edited/models",
		Converter:    "none",
	}}}
	configBytes, err := common.Marshal(previewConfig)
	require.NoError(t, err)
	rawConfig := string(configBytes)
	baseURL := server.URL
	explicitEmpty := ""
	req := fetchModelsRequest{
		ChannelID:      savedChannel.Id,
		BaseURL:        &baseURL,
		Type:           constant.ChannelTypeAdvancedCustom,
		Key:            "request-key-must-be-ignored",
		AdvancedCustom: &rawConfig,
		HeaderOverride: &explicitEmpty,
		Proxy:          &explicitEmpty,
	}
	cleared, err := buildAdvancedCustomModelPreviewChannel(fetchModelsRequest{
		ChannelID:      savedChannel.Id,
		BaseURL:        &explicitEmpty,
		AdvancedCustom: &rawConfig,
		HeaderOverride: &explicitEmpty,
		Proxy:          &explicitEmpty,
	})
	require.NoError(t, err)
	require.NotNil(t, cleared.BaseURL)
	require.Empty(t, *cleared.BaseURL)
	require.NotNil(t, cleared.HeaderOverride)
	require.Empty(t, *cleared.HeaderOverride)
	require.Empty(t, cleared.GetSetting().Proxy)

	body, err := common.Marshal(req)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/fetch_models", bytes.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	FetchModels(ctx)

	var response struct {
		Success bool     `json:"success"`
		Message string   `json:"message"`
		Data    []string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success, response.Message)
	require.Equal(t, []string{"edited-preview-model"}, response.Data)
	require.NotContains(t, recorder.Body.String(), "enabled-saved-key")
	require.NotContains(t, recorder.Body.String(), "request-key-must-be-ignored")

	headers := <-receivedHeaders
	require.Equal(t, "Bearer enabled-saved-key", headers.Get("Authorization"))
	require.Empty(t, headers.Get("X-Saved"))
}

func TestFailedAdvancedCustomDetectionDoesNotStageFullRemoval(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()

	channel := newAdvancedCustomModelListChannel(server.URL, "secret-key", "/v1/models", nil)
	channel.Name = "empty discovery response"
	channel.Models = "gpt-4.1,o3"
	settings := channel.GetOtherSettings()
	settings.UpstreamModelUpdateCheckEnabled = true
	settings.UpstreamModelUpdateAutoSyncEnabled = true
	channel.SetOtherSettings(settings)
	require.NoError(t, db.Create(channel).Error)

	modelsChanged, autoAdded, err := checkAndPersistChannelUpstreamModelUpdates(channel, &settings, true, true)
	require.ErrorContains(t, err, "no valid model IDs")
	require.False(t, modelsChanged)
	require.Zero(t, autoAdded)
	require.Empty(t, settings.UpstreamModelUpdateLastDetectedModels)
	require.Empty(t, settings.UpstreamModelUpdateLastRemovedModels)

	reloaded, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	persistedSettings := reloaded.GetOtherSettings()
	require.Empty(t, persistedSettings.UpstreamModelUpdateLastDetectedModels)
	require.Empty(t, persistedSettings.UpstreamModelUpdateLastRemovedModels)
	require.Equal(t, "gpt-4.1,o3", reloaded.Models)
}

func TestFetchModelsUsesSharedChannelFetchBehavior(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "first-key" {
			t.Errorf("unexpected x-api-key header: %s", r.Header.Get("x-api-key"))
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header: %s", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":" claude-sonnet "},{"id":"claude-sonnet"}]}`))
	}))
	t.Cleanup(server.Close)

	body, err := common.Marshal(map[string]any{
		"base_url": server.URL,
		"type":     constant.ChannelTypeAnthropic,
		"key":      "first-key\nsecond-key",
	})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/fetch_models", bytes.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")

	FetchModels(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.JSONEq(t, `{"success":true,"message":"","data":["claude-sonnet"]}`, recorder.Body.String())
}

func TestFetchNewAPIModelsUsesOpenAIContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		assert.Equal(t, "Bearer new-api-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":" gpt-5-mini "}]}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	baseURL := server.URL
	channel := &model.Channel{
		Type:    constant.ChannelTypeNewAPI,
		Key:     "new-api-key",
		BaseURL: &baseURL,
	}

	models, err := fetchChannelUpstreamModelIDs(channel)

	require.NoError(t, err)
	require.Equal(t, []string{"gpt-5", "gpt-5-mini"}, models)
}

func TestNormalizeModelNames(t *testing.T) {
	result := normalizeModelNames([]string{
		" gpt-4o ",
		"",
		"gpt-4o",
		"gpt-4.1",
		"   ",
	})

	require.Equal(t, []string{"gpt-4o", "gpt-4.1"}, result)
}

func TestMergeModelNames(t *testing.T) {
	result := mergeModelNames(
		[]string{"gpt-4o", "gpt-4.1"},
		[]string{"gpt-4.1", " gpt-4.1-mini ", "gpt-4o"},
	)

	require.Equal(t, []string{"gpt-4o", "gpt-4.1", "gpt-4.1-mini"}, result)
}

func TestSubtractModelNames(t *testing.T) {
	result := subtractModelNames(
		[]string{"gpt-4o", "gpt-4.1", "gpt-4.1-mini"},
		[]string{"gpt-4.1", "not-exists"},
	)

	require.Equal(t, []string{"gpt-4o", "gpt-4.1-mini"}, result)
}

func TestIntersectModelNames(t *testing.T) {
	result := intersectModelNames(
		[]string{"gpt-4o", "gpt-4.1", "gpt-4.1", "not-exists"},
		[]string{"gpt-4.1", "gpt-4o-mini", "gpt-4o"},
	)

	require.Equal(t, []string{"gpt-4o", "gpt-4.1"}, result)
}

func TestApplySelectedModelChanges(t *testing.T) {
	t.Run("add and remove together", func(t *testing.T) {
		result := applySelectedModelChanges(
			[]string{"gpt-4o", "gpt-4.1", "claude-3"},
			[]string{"gpt-4.1-mini"},
			[]string{"claude-3"},
		)

		require.Equal(t, []string{"gpt-4o", "gpt-4.1", "gpt-4.1-mini"}, result)
	})

	t.Run("add wins when conflict with remove", func(t *testing.T) {
		result := applySelectedModelChanges(
			[]string{"gpt-4o"},
			[]string{"gpt-4.1"},
			[]string{"gpt-4.1"},
		)

		require.Equal(t, []string{"gpt-4o", "gpt-4.1"}, result)
	})
}

func TestCollectPendingApplyUpstreamModelChanges(t *testing.T) {
	settings := dto.ChannelOtherSettings{
		UpstreamModelUpdateLastDetectedModels: []string{" gpt-4o ", "gpt-4o", "gpt-4.1"},
		UpstreamModelUpdateLastRemovedModels:  []string{" old-model ", "", "old-model"},
	}

	pendingAddModels, pendingRemoveModels := collectPendingApplyUpstreamModelChanges(settings)

	require.Equal(t, []string{"gpt-4o", "gpt-4.1"}, pendingAddModels)
	require.Equal(t, []string{"old-model"}, pendingRemoveModels)
}

func TestNormalizeChannelModelMapping(t *testing.T) {
	modelMapping := `{
		" alias-model ": " upstream-model ",
		"": "invalid",
		"invalid-target": ""
	}`
	channel := &model.Channel{
		ModelMapping: &modelMapping,
	}

	result := normalizeChannelModelMapping(channel)
	require.Equal(t, map[string]string{
		"alias-model": "upstream-model",
	}, result)
}

func TestCollectPendingUpstreamModelChangesFromModels_WithModelMapping(t *testing.T) {
	pendingAddModels, pendingRemoveModels := collectPendingUpstreamModelChangesFromModels(
		[]string{"alias-model", "gpt-4o", "stale-model"},
		[]string{"gpt-4o", "gpt-4.1", "mapped-target"},
		[]string{"gpt-4.1"},
		map[string]string{
			"alias-model": "mapped-target",
		},
	)

	require.Equal(t, []string{}, pendingAddModels)
	require.Equal(t, []string{"stale-model"}, pendingRemoveModels)
}

func TestCollectPendingUpstreamModelChangesFromModels_WithIgnoredRegexPatterns(t *testing.T) {
	pendingAddModels, pendingRemoveModels := collectPendingUpstreamModelChangesFromModels(
		[]string{"gpt-4o"},
		[]string{"gpt-4o", "claude-3-5-sonnet", "sora-video", "gpt-4.1"},
		[]string{"regex:^sora-.*$", "gpt-4.1"},
		nil,
	)

	require.Equal(t, []string{"claude-3-5-sonnet"}, pendingAddModels)
	require.Equal(t, []string{}, pendingRemoveModels)
}

func TestBuildUpstreamModelUpdateTaskNotificationContent_OmitOverflowDetails(t *testing.T) {
	channelSummaries := make([]upstreamModelUpdateChannelSummary, 0, 12)
	for i := range 12 {
		channelSummaries = append(channelSummaries, upstreamModelUpdateChannelSummary{
			ChannelName: "channel-" + string(rune('A'+i)),
			AddCount:    i + 1,
			RemoveCount: i,
		})
	}

	require.NoError(t, i18n.Init())
	content := buildUpstreamModelUpdateTaskNotificationContent(
		i18n.LangEn,
		24,
		12,
		56,
		21,
		9,
		[]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		channelSummaries,
		[]string{
			"gpt-4.1", "gpt-4.1-mini", "o3", "o4-mini", "gemini-2.5-pro", "claude-3.7-sonnet",
			"qwen-max", "deepseek-r1", "llama-3.3-70b", "mistral-large", "command-r-plus", "doubao-pro-32k",
			"hunyuan-large",
		},
		[]string{
			"gpt-3.5-turbo", "claude-2.1", "gemini-1.5-pro", "mixtral-8x7b", "qwen-plus", "glm-4",
			"yi-large", "moonshot-v1", "doubao-lite",
		},
	)

	require.Contains(t, content, i18n.Translate(i18n.LangEn, i18n.MsgChannelUpstreamUpdateMoreChannels, map[string]any{"Count": 4}))
	require.Contains(t, content, i18n.Translate(i18n.LangEn, i18n.MsgChannelUpstreamUpdateMoreOmitted, map[string]any{"Count": 1}))
	require.Contains(t, content, i18n.Translate(i18n.LangEn, i18n.MsgChannelUpstreamUpdateFailedChannels, map[string]any{
		"Shown": 10,
		"Total": 12,
		"Ids":   "1, 2, 3, 4, 5, 6, 7, 8, 9, 10",
	}))
	require.Contains(t, content, i18n.Translate(i18n.LangEn, i18n.MsgChannelUpstreamUpdateMoreOmitted, map[string]any{"Count": 2}))
}

func TestShouldSendUpstreamModelUpdateNotification(t *testing.T) {
	channelUpstreamModelUpdateNotifyState.Lock()
	channelUpstreamModelUpdateNotifyState.lastNotifiedAt = 0
	channelUpstreamModelUpdateNotifyState.lastChangedChannels = 0
	channelUpstreamModelUpdateNotifyState.lastFailedChannels = 0
	channelUpstreamModelUpdateNotifyState.Unlock()

	baseTime := int64(2000000)

	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime, 6, 0))
	require.False(t, shouldSendUpstreamModelUpdateNotification(baseTime+3600, 6, 0))
	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime+3600, 7, 0))
	require.False(t, shouldSendUpstreamModelUpdateNotification(baseTime+7200, 7, 0))
	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime+8000, 0, 3))
	require.False(t, shouldSendUpstreamModelUpdateNotification(baseTime+9000, 0, 3))
	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime+10000, 0, 4))
	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime+90000, 7, 0))
	require.True(t, shouldSendUpstreamModelUpdateNotification(baseTime+90001, 0, 0))
}

func TestDetectAllChannelUpstreamModelUpdatesRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeModelUpdate, nil, nil)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/upstream-models/detect-all", nil)

	DetectAllChannelUpstreamModelUpdates(ctx)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), existing.TaskID)
	require.Contains(t, recorder.Body.String(), "A model update task is already running or queued")
}

func TestCollectOpenAIModelContextMetadata(t *testing.T) {
	body := `{"data":[
		{"id":"gpt-explicit","context_length":128000,"max_output_tokens":16384},
		{"id":"vllm-model","max_model_len":32768},
		{"id":"window-only","context_window":"200000"},
		{"id":"both","context_length":100000,"max_model_len":50000,"context_window":120000},
		{"id":"invalid","context_length":-1,"max_output_tokens":1.5,"context_window":"abc"},
		{"id":"dup","context_length":64000,"max_output_tokens":4096},
		{"id":"dup","context_length":32000,"max_output_tokens":8192},
		{"id":"plain"}
	]}`
	ids, metadata, err := parseOpenAIModelList([]byte(body))
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-explicit", "vllm-model", "window-only", "both", "invalid", "dup", "plain"}, ids)
	assert.Equal(t, map[string]model.ModelContextMetadata{
		"gpt-explicit": {ContextLength: 128000, ContextWindow: 128000, MaxOutputTokens: 16384},
		"vllm-model":   {ContextLength: 32768, ContextWindow: 32768},
		"window-only":  {ContextLength: 200000, ContextWindow: 200000},
		"both":         {ContextLength: 100000, ContextWindow: 120000},
		"dup":          {ContextLength: 32000, ContextWindow: 32000, MaxOutputTokens: 4096},
	}, metadata)
}

func TestCollectOpenAIModelContextMetadataNormalizesGeminiNames(t *testing.T) {
	metadata := collectOpenAIModelContextMetadata([]OpenAIModel{
		{ID: "models/gemini-2.5-pro", ContextLength: float64(1048576), MaxOutputTokens: float64(65536)},
	}, constant.ChannelTypeGemini)
	assert.Equal(t, map[string]model.ModelContextMetadata{
		"gemini-2.5-pro": {ContextLength: 1048576, ContextWindow: 1048576, MaxOutputTokens: 65536},
	}, metadata)
}

func TestFetchChannelUpstreamModelsReturnsVLLMMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"object":"list","data":[{"id":"qwen3","object":"model","max_model_len":40960}]}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	baseURL := server.URL
	ids, metadata, err := fetchChannelUpstreamModels(&model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Key:     "vllm-key",
		BaseURL: &baseURL,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"qwen3"}, ids)
	assert.Equal(t, map[string]model.ModelContextMetadata{
		"qwen3": {ContextLength: 40960, ContextWindow: 40960},
	}, metadata)
}

func TestScopeChannelModelContextsUsesMappedUpstreamLimits(t *testing.T) {
	mapping := `{"alias":"upstream-a","chain":"alias","shadowed":"upstream-b","loop-a":"loop-b","loop-b":"loop-a","self":"self"}`
	channel := &model.Channel{ModelMapping: &mapping}
	upstream := map[string]model.ModelContextMetadata{
		"upstream-a": {ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096},
		// An upstream model named like a mapped alias must not leak into it.
		"shadowed": {ContextLength: 999999, ContextWindow: 999999},
		"loop-a":   {ContextLength: 1000, ContextWindow: 1000},
		"self":     {ContextLength: 2048, ContextWindow: 2048},
	}

	scoped := scopeChannelModelContexts(channel, upstream)

	assert.Equal(t, map[string]model.ModelContextMetadata{
		"upstream-a": {ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096},
		"alias":      {ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096},
		"chain":      {ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096},
		"self":       {ContextLength: 2048, ContextWindow: 2048},
	}, scoped)
}

func TestChannelModelProbesInvalidatedByEdit(t *testing.T) {
	baseURL, otherURL := "https://a.example", "https://b.example"
	mapping := `{"alias":"up-1"}`
	remapped := `{"alias":"up-2"}`
	previous := &model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &baseURL, Models: "alias,plain,dropped", ModelMapping: &mapping}
	tests := []struct {
		name        string
		current     model.Channel
		wantStale   []string
		wantRouting bool
	}{
		{name: "unrelated edit", current: model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &baseURL, Models: "dropped,plain,alias", ModelMapping: &mapping, Key: "new-key"}, wantStale: []string{}},
		{name: "added model only", current: model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &baseURL, Models: "alias,plain,dropped,new", ModelMapping: &mapping}, wantStale: []string{}, wantRouting: true},
		{name: "removed and remapped", current: model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &baseURL, Models: "alias,plain", ModelMapping: &remapped}, wantStale: []string{"alias", "dropped"}, wantRouting: true},
		{name: "endpoint changed", current: model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &otherURL, Models: "alias,plain,dropped", ModelMapping: &mapping}, wantStale: []string{"alias", "dropped", "plain"}, wantRouting: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stale, routingChanged := channelModelProbesInvalidatedByEdit(previous, &test.current)
			assert.ElementsMatch(t, test.wantStale, stale)
			assert.Equal(t, test.wantRouting, routingChanged)
		})
	}
}

func TestModelContextProbeSharedByAliasesOfOneUpstreamModel(t *testing.T) {
	t.Setenv(contextLengthProbeEnv, "true")
	t.Setenv(maxOutputTokensProbeEnv, "true")
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.ChannelModelContext{}))

	var mu sync.Mutex
	requests := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		assert.NoError(t, common.DecodeJson(r.Body, &request))
		mu.Lock()
		requests[request.Model]++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		if request.MaxTokens == 1 {
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 32768 tokens."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"message":"This model supports at most 4096 completion tokens."}}`))
	}))
	t.Cleanup(server.Close)

	baseURL := server.URL
	mapping := `{"alias-a":"up-x","alias-b":"up-x"}`
	channel := &model.Channel{Id: 931, Type: constant.ChannelTypeOpenAI, Key: "key", Status: common.ChannelStatusEnabled, BaseURL: &baseURL, Models: "alias-a,alias-b,direct", ModelMapping: &mapping}
	require.NoError(t, db.Create(channel).Error)

	probesSettled := func() bool {
		probed, err := model.GetChannelProbeModelNames(channel.Id)
		if err != nil {
			return false
		}
		modelContextProbesInFlight.Lock()
		defer modelContextProbesInFlight.Unlock()
		return len(probed) == 3 && len(modelContextProbesInFlight.keys) == 0
	}
	scheduleChannelModelContextProbes(channel)
	require.Eventually(t, probesSettled, 10*time.Second, 10*time.Millisecond)
	// A later save or refresh finds every model probed and sends nothing.
	scheduleChannelModelContextProbes(channel)
	require.Eventually(t, probesSettled, 10*time.Second, 10*time.Millisecond)

	mu.Lock()
	assert.Equal(t, map[string]int{"up-x": 2, "direct": 2}, requests)
	mu.Unlock()
	contexts, err := model.GetChannelModelContexts(channel.Id)
	require.NoError(t, err)
	want := model.ModelContextMetadata{ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096}
	assert.Equal(t, map[string]model.ModelContextMetadata{"alias-a": want, "alias-b": want, "direct": want}, contexts)
}

func TestParseContextLimitErrorTrustsOnlyExplicitLimits(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{
			name:   "openai and vllm",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"This model's maximum context length is 32768 tokens. However, you requested 131073 tokens (131072 in the messages, 1 in the completion)."}}`,
			want:   32768,
		},
		{
			name:   "anthropic",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"prompt is too long: 131080 tokens > 100,000 maximum"}}`,
			want:   100000,
		},
		{name: "accepted request", status: http.StatusOK, body: `{"usage":{"prompt_tokens":131072}}`, want: 0},
		{name: "unrelated error", status: http.StatusTooManyRequests, body: `{"error":{"message":"rate limit 60 per minute"}}`, want: 0},
		{name: "server error echoes a context limit", status: http.StatusInternalServerError, body: `{"error":{"message":"maximum context length is 32768 tokens"}}`, want: 0},
		{name: "rate limit echoes a context limit", status: http.StatusTooManyRequests, body: `{"error":{"message":"maximum context length is 32768 tokens"}}`, want: 0},
		{name: "no limit stated", status: http.StatusRequestEntityTooLarge, body: `request too large`, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, parseContextLimitError(test.status, []byte(test.body)))
		})
	}
}

func TestProbeContextModelLimitWithoutStatedLimit(t *testing.T) {
	t.Setenv(contextLengthProbeEnv, "true")
	t.Setenv(maxOutputTokensProbeEnv, "false")
	tests := []struct {
		name       string
		window     int // rejects prompts above this without stating a limit
		truncateAt int // silently truncates prompts above this instead
		wantMin    int
		wantMax    int
	}{
		{name: "bisects below an unexplained rejection", window: 393216, wantMin: 393216 - contextLengthProbeResolution, wantMax: 393216},
		{name: "silent truncation cannot inflate the bound", truncateAt: 200000, wantMin: 200000, wantMax: 200000},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []struct {
						Content string `json:"content"`
					} `json:"messages"`
				}
				require.NoError(t, common.DecodeJson(r.Body, &request))
				promptTokens := strings.Count(request.Messages[0].Content, " x") + 8
				if test.window > 0 && promptTokens+1 > test.window {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"input is too long"}}`))
					return
				}
				if test.truncateAt > 0 {
					promptTokens = min(promptTokens, test.truncateAt)
				}
				_, _ = w.Write([]byte(fmt.Sprintf(`{"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, promptTokens)))
			}))
			t.Cleanup(server.Close)

			baseURL := server.URL
			limit, err := probeContextModelLimit(&model.Channel{Type: constant.ChannelTypeOpenAI, Key: "key", BaseURL: &baseURL}, "model-a")
			require.NoError(t, err)
			assert.GreaterOrEqual(t, limit, test.wantMin)
			assert.LessOrEqual(t, limit, test.wantMax)
		})
	}
}

func TestParseMaxOutputLimitErrorTrustsOnlyExplicitLimits(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{
			name:   "openai",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"max_tokens is too large: 1000000. This model supports at most 16384 completion tokens, whereas you provided 1000000."}}`,
			want:   16384,
		},
		{
			name:   "anthropic",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"max_tokens: 1000000 > 64000, which is the maximum allowed number of output tokens for claude-sonnet"}}`,
			want:   64000,
		},
		{
			name:   "deepseek range",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"Invalid max_tokens value, the valid range of max_tokens is [1, 8192]"}}`,
			want:   8192,
		},
		{
			name:   "requested value echoed only",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"max_output_tokens: 1000000 is invalid"}}`,
			want:   0,
		},
		{
			name:   "vllm context error is not an output limit",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"'max_tokens' or 'max_completion_tokens' is too large: 1000000. This model's maximum context length is 32768 tokens and your request has 12 input tokens (1000000 > 32768 - 12)."}}`,
			want:   0,
		},
		{name: "accepted request", status: http.StatusOK, body: `{"usage":{"completion_tokens":3}}`, want: 0},
		{name: "server error echoes an output limit", status: http.StatusBadGateway, body: `{"error":{"message":"This model supports at most 16384 completion tokens."}}`, want: 0},
		{name: "rate limit echoes an output limit", status: http.StatusTooManyRequests, body: `{"error":{"message":"This model supports at most 16384 completion tokens."}}`, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, parseMaxOutputLimitError(test.status, []byte(test.body)))
		})
	}
}

func TestContextLengthProbeNativeProtocols(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		model       string
		path        string
		response    string
	}{
		{name: "anthropic messages and cached input", channelType: constant.ChannelTypeAnthropic, model: "claude-sonnet-4", path: "/v1/messages", response: `{"usage":{"input_tokens":5,"cache_creation_input_tokens":7,"cache_read_input_tokens":11}}`},
		{name: "responses only model", channelType: constant.ChannelTypeOpenAI, model: "o3-pro", path: "/v1/responses", response: `{"usage":{"input_tokens":23,"output_tokens":1}}`},
		{name: "azure deployment", channelType: constant.ChannelTypeAzure, model: "gpt-4.1", path: "/openai/deployments/gpt-4.1/chat/completions", response: `{"usage":{"prompt_tokens":23}}`},
		{name: "literal custom completions", channelType: constant.ChannelTypeCustom, model: "legacy-model", path: "/v1/completions", response: `{"usage":{"prompt_tokens":23}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, test.path, r.URL.Path)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var request map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, test.model, request["model"])
				switch test.channelType {
				case constant.ChannelTypeAnthropic:
					assert.Equal(t, "probe-key", r.Header.Get("x-api-key"))
					assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))
					assert.Empty(t, r.Header.Get("Authorization"))
					assert.Equal(t, float64(1), request["max_tokens"])
					assert.NotEmpty(t, request["messages"])
				case constant.ChannelTypeAzure:
					assert.Equal(t, "probe-key", r.Header.Get("api-key"))
					assert.Empty(t, r.Header.Get("Authorization"))
					assert.Equal(t, "2025-04-01-preview", r.URL.Query().Get("api-version"))
					assert.Equal(t, float64(1), request["max_tokens"])
					assert.NotEmpty(t, request["messages"])
				case constant.ChannelTypeCustom:
					assert.Equal(t, "Bearer probe-key", r.Header.Get("Authorization"))
					assert.Equal(t, strings.Repeat(" x", 8), request["prompt"])
					assert.Equal(t, float64(1), request["max_tokens"])
					assert.NotContains(t, request, "messages")
				default:
					assert.Equal(t, "Bearer probe-key", r.Header.Get("Authorization"))
					assert.NotEmpty(t, request["input"])
					assert.Equal(t, float64(16), request["max_output_tokens"])
					assert.Equal(t, false, request["store"])
					assert.NotContains(t, request, "max_tokens")
					assert.NotContains(t, request, "messages")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(test.response))
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL
			if test.channelType == constant.ChannelTypeCustom {
				baseURL += test.path
			}
			version := "2025-04-01-preview"
			channel := &model.Channel{Type: test.channelType, Key: "probe-key", BaseURL: &baseURL, Other: version, CreatedTime: constant.AzureNoRemoveDotTime + 1}

			outcome, err := sendContextLengthProbe(channel, test.model, 8)

			require.NoError(t, err)
			assert.Equal(t, 23, outcome.promptTokens)
			assert.Zero(t, outcome.limit)
			assert.False(t, outcome.rejected)
			assert.Equal(t, 1, requests)
		})
	}
}

func TestContextLengthProbeRejectsInvalidUsage(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		model       string
		usage       string
	}{
		{name: "negative chat input", channelType: constant.ChannelTypeOpenAI, model: "model-a", usage: `{"prompt_tokens":-1}`},
		{name: "oversized responses input", channelType: constant.ChannelTypeOpenAI, model: "o3-pro", usage: `{"input_tokens":2147483648}`},
		{name: "negative cache component", channelType: constant.ChannelTypeAnthropic, model: "claude-sonnet-4", usage: `{"input_tokens":23,"cache_read_input_tokens":-1}`},
		{name: "cache sum overflow", channelType: constant.ChannelTypeAnthropic, model: "claude-sonnet-4", usage: `{"input_tokens":2147483647,"cache_creation_input_tokens":1}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				_, _ = fmt.Fprintf(w, `{"usage":%s}`, test.usage)
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL
			outcome, err := sendContextLengthProbe(&model.Channel{Type: test.channelType, Key: "key", BaseURL: &baseURL}, test.model, 8)
			require.Error(t, err)
			assert.Zero(t, outcome.promptTokens)
			assert.Zero(t, outcome.limit)
			assert.False(t, outcome.rejected)
			assert.Equal(t, 1, requests)
		})
	}
}

func TestContextLengthProbeFallbackRequiresExplicitFeedback(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantPaths  []string
		wantReason bool
		wantError  bool
	}{
		{name: "unsupported token parameter", status: http.StatusBadRequest, body: `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead.","param":"max_tokens","code":"unsupported_parameter"}}`, wantPaths: []string{"/v1/chat/completions", "/v1/chat/completions"}, wantReason: true},
		{name: "explicit responses endpoint", status: http.StatusBadRequest, body: `{"error":{"message":"This model is only supported in the Responses API. Please use /v1/responses instead.","code":"unsupported_endpoint"}}`, wantPaths: []string{"/v1/chat/completions", "/v1/responses"}},
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{"error":{"message":"Use /v1/responses instead. This model's maximum context length is 32768 tokens."}}`, wantPaths: []string{"/v1/chat/completions"}, wantError: true},
		{name: "server error", status: http.StatusInternalServerError, body: `{"error":{"message":"Use /v1/responses instead. This model's maximum context length is 32768 tokens."}}`, wantPaths: []string{"/v1/chat/completions"}, wantError: true},
		{name: "unrelated client error", status: http.StatusBadRequest, body: `{"error":{"message":"invalid request"}}`, wantPaths: []string{"/v1/chat/completions"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				var request map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(paths) == 1 {
					assert.Equal(t, float64(1), request["max_tokens"])
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.body))
					return
				}
				assert.NotContains(t, request, "max_tokens")
				if test.wantReason {
					assert.Equal(t, float64(1), request["max_completion_tokens"])
					_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":23}}`))
					return
				}
				assert.NotEmpty(t, request["input"])
				assert.Equal(t, float64(16), request["max_output_tokens"])
				assert.Equal(t, false, request["store"])
				_, _ = w.Write([]byte(`{"usage":{"input_tokens":23}}`))
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL
			outcome, err := sendContextLengthProbe(&model.Channel{Type: constant.ChannelTypeOpenAI, Key: "key", BaseURL: &baseURL}, "model-a", 8)
			if test.wantError {
				require.Error(t, err)
				assert.Zero(t, outcome.limit)
			} else {
				require.NoError(t, err)
				if len(test.wantPaths) > 1 {
					assert.Equal(t, 23, outcome.promptTokens)
				} else {
					assert.True(t, outcome.rejected)
				}
			}
			assert.Equal(t, test.wantPaths, paths)
		})
	}
}

func TestContextLengthProbeAdvancedCustomAnthropicRoute(t *testing.T) {
	for _, converter := range []string{"none", "openai_chat_completions_to_anthropic_messages"} {
		t.Run(converter, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/provider/messages", r.URL.Path)
				assert.Equal(t, "override-key", r.Header.Get("x-api-key"))
				assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))
				var request map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "claude-sonnet-4", request["model"])
				assert.NotEmpty(t, request["messages"])
				assert.Equal(t, float64(1), request["max_tokens"])
				assert.NotContains(t, request, "max_completion_tokens")
				_, _ = w.Write([]byte(`{"usage":{"input_tokens":5,"cache_creation_input_tokens":7,"cache_read_input_tokens":11}}`))
			}))
			t.Cleanup(server.Close)
			incomingPath := "/v1/messages"
			if converter != "none" {
				incomingPath = "/v1/chat/completions"
			}
			baseURL := server.URL
			channel := &model.Channel{Type: constant.ChannelTypeAdvancedCustom, Key: "key", BaseURL: &baseURL}
			channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
				IncomingPath: incomingPath,
				UpstreamPath: "/provider/messages",
				Converter:    converter,
				Auth:         &dto.AdvancedCustomRouteAuth{Type: dto.AdvancedCustomAuthTypeHeader, Name: "x-api-key", Value: "route-{api_key}"},
			}}}})
			headerOverride := `{"x-api-key":"override-{api_key}"}`
			channel.HeaderOverride = &headerOverride

			outcome, err := sendContextLengthProbe(channel, "claude-sonnet-4", 8)

			require.NoError(t, err)
			assert.Equal(t, 23, outcome.promptTokens)
			assert.Equal(t, 1, requests)
		})
	}
}

func TestModelContextProbeNegotiatesOnceAcrossContextAndOutput(t *testing.T) {
	for _, fallback := range []string{"max_completion_tokens", "responses"} {
		t.Run(fallback, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "true")
			db := setupModelListControllerTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.ChannelModelContext{}))
			var paths []string
			acceptedContext := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				var request map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(paths) == 1 {
					assert.Equal(t, float64(1), request["max_tokens"])
					w.WriteHeader(http.StatusBadRequest)
					if fallback == "responses" {
						_, _ = w.Write([]byte(`{"error":{"message":"This model is only supported in the Responses API. Please use /v1/responses instead.","code":"unsupported_endpoint"}}`))
					} else {
						_, _ = w.Write([]byte(`{"error":{"message":"Unsupported parameter: 'max_tokens'. Use 'max_completion_tokens' instead.","param":"max_tokens","code":"unsupported_parameter"}}`))
					}
					return
				}
				assert.NotContains(t, request, "max_tokens")
				maxField := "max_completion_tokens"
				if fallback == "responses" {
					maxField = "max_output_tokens"
					assert.Equal(t, "/v1/responses", r.URL.Path)
					assert.Equal(t, false, request["store"])
				} else {
					assert.Equal(t, "/v1/chat/completions", r.URL.Path)
				}
				if request[maxField] == float64(maxOutputTokensProbeRequestedTokens) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"This model supports at most 4096 completion tokens."}}`))
					return
				}
				if acceptedContext {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 32768 tokens."}}`))
					return
				}
				acceptedContext = true
				if fallback == "responses" {
					_, _ = w.Write([]byte(`{"usage":{"input_tokens":4096}}`))
				} else {
					_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":4096}}`))
				}
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL
			channel := &model.Channel{Type: constant.ChannelTypeOpenAI, Key: "key", BaseURL: &baseURL, Models: "model-a", Status: common.ChannelStatusEnabled}
			require.NoError(t, db.Create(channel).Error)

			runModelContextProbe(channel, modelContextProbeJob{upstreamModel: "model-a", publicModels: []string{"model-a"}, probeContext: true, probeOutput: true})

			assert.Len(t, paths, 4)
			contexts, err := model.GetChannelModelContexts(channel.Id)
			require.NoError(t, err)
			assert.Equal(t, model.ModelContextMetadata{ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 4096}, contexts["model-a"])
			probed, err := model.GetChannelProbeModelNames(channel.Id)
			require.NoError(t, err)
			assert.Equal(t, map[string]struct{}{"model-a": {}}, probed)
		})
	}
}

func TestFetchUpstreamModelsAnthropicDiscoveryFailureStillProbesSavedModel(t *testing.T) {
	t.Setenv(contextLengthProbeEnv, "true")
	t.Setenv(maxOutputTokensProbeEnv, "true")
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.ChannelModelContext{}))
	var mu sync.Mutex
	requests := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		mu.Unlock()
		assert.Equal(t, "key", r.Header.Get("x-api-key"))
		if r.URL.Path == "/v1/models" {
			assert.Equal(t, http.MethodGet, r.Method)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Models endpoint unavailable"}}`))
			return
		}
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/messages", r.URL.Path)
		assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))
		var request struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "claude-sonnet-4", request.Model)
		w.WriteHeader(http.StatusBadRequest)
		if request.MaxTokens == 1 {
			_, _ = w.Write([]byte(`{"error":{"message":"prompt is too long: 131080 tokens > 100,000 maximum"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"message":"max_tokens: 1000000 > 64000, which is the maximum allowed number of output tokens"}}`))
	}))
	t.Cleanup(server.Close)
	baseURL := server.URL
	channel := &model.Channel{Type: constant.ChannelTypeAnthropic, Key: "key", BaseURL: &baseURL, Models: "claude-sonnet-4", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(channel).Error)

	for range 2 {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprint(channel.Id)}}
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel/fetch_models/"+fmt.Sprint(channel.Id), nil)
		FetchUpstreamModels(ctx)
		var response struct {
			Success bool `json:"success"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		assert.False(t, response.Success)
		require.Eventually(t, func() bool {
			probed, err := model.GetChannelProbeModelNames(channel.Id)
			if err != nil || len(probed) != 1 {
				return false
			}
			modelContextProbesInFlight.Lock()
			defer modelContextProbesInFlight.Unlock()
			return len(modelContextProbesInFlight.keys) == 0
		}, 5*time.Second, 10*time.Millisecond)
	}

	mu.Lock()
	assert.Equal(t, map[string]int{"/v1/models": 2, "/v1/messages": 2}, requests)
	mu.Unlock()
	contexts, err := model.GetChannelModelContexts(channel.Id)
	require.NoError(t, err)
	assert.Equal(t, model.ModelContextMetadata{ContextLength: 100000, ContextWindow: 100000, MaxOutputTokens: 64000}, contexts["claude-sonnet-4"])
}

func TestModelContextProbeSeparatesAliasesWithDifferentCustomRoutes(t *testing.T) {
	t.Setenv(contextLengthProbeEnv, "true")
	t.Setenv(maxOutputTokensProbeEnv, "false")
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.ChannelModelContext{}))
	var mu sync.Mutex
	requests := make(map[string]int)
	limits := map[string]int{"/provider-a/chat": 32768, "/provider-b/chat": 65536}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		mu.Unlock()
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "Bearer key", r.Header.Get("Authorization"))
		var request struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		assert.NoError(t, common.DecodeJson(r.Body, &request))
		assert.Equal(t, "upstream-model", request.Model)
		assert.Equal(t, 1, request.MaxTokens)
		limit, ok := limits[r.URL.Path]
		assert.True(t, ok, "unexpected probe path: %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"This model's maximum context length is %d tokens."}}`, limit)
	}))
	t.Cleanup(server.Close)
	baseURL := server.URL
	mapping := `{"alias-a":"upstream-model","alias-b":"upstream-model"}`
	channel := &model.Channel{Type: constant.ChannelTypeAdvancedCustom, Key: "key", BaseURL: &baseURL, Models: "alias-a,alias-b", ModelMapping: &mapping, Status: common.ChannelStatusEnabled}
	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{
		{IncomingPath: "/v1/chat/completions", UpstreamPath: "/provider-a/chat", Converter: "none", Models: []string{"alias-a"}},
		{IncomingPath: "/v1/chat/completions", UpstreamPath: "/provider-b/chat", Converter: "none", Models: []string{"alias-b"}},
	}}})
	require.NoError(t, db.Create(channel).Error)

	for range 2 {
		scheduleChannelModelContextProbes(channel)
		require.Eventually(t, func() bool {
			probed, err := model.GetChannelProbeModelNames(channel.Id)
			if err != nil || len(probed) != 2 {
				return false
			}
			modelContextProbesInFlight.Lock()
			defer modelContextProbesInFlight.Unlock()
			return len(modelContextProbesInFlight.keys) == 0
		}, 5*time.Second, 10*time.Millisecond)
	}

	mu.Lock()
	assert.Equal(t, map[string]int{"/provider-a/chat": 1, "/provider-b/chat": 1}, requests)
	mu.Unlock()
	contexts, err := model.GetChannelModelContexts(channel.Id)
	require.NoError(t, err)
	assert.Equal(t, map[string]model.ModelContextMetadata{
		"alias-a": {ContextLength: 32768, ContextWindow: 32768},
		"alias-b": {ContextLength: 65536, ContextWindow: 65536},
	}, contexts)
}

func TestChannelModelProbeInvalidationTracksProtocolConfiguration(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		wantStale   bool
	}{
		{name: "custom upstream path", channelType: constant.ChannelTypeAdvancedCustom, wantStale: true},
		{name: "custom converter", channelType: constant.ChannelTypeAdvancedCustom, wantStale: true},
		{name: "custom label", channelType: constant.ChannelTypeAdvancedCustom},
		{name: "azure API version", channelType: constant.ChannelTypeAzure, wantStale: true},
		{name: "azure Responses version", channelType: constant.ChannelTypeAzure, wantStale: true},
		{name: "azure label", channelType: constant.ChannelTypeAzure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "false")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			baseURL := "https://provider.example"
			previous := &model.Channel{Type: test.channelType, BaseURL: &baseURL, Models: "model-a", Other: "2025-04-01-preview", Name: "old label"}
			settings := dto.ChannelOtherSettings{AzureResponsesVersion: "preview"}
			if test.channelType == constant.ChannelTypeAdvancedCustom {
				settings.AdvancedCustom = &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/chat/completions", UpstreamPath: "/provider/chat", Converter: "none"}}}
			}
			previous.SetOtherSettings(settings)
			current := *previous
			switch test.name {
			case "custom upstream path":
				settings.AdvancedCustom.Routes[0].UpstreamPath = "/other/chat"
			case "custom converter":
				settings.AdvancedCustom.Routes[0].Converter = "openai_chat_completions_to_anthropic_messages"
			case "azure API version":
				current.Other = "2025-05-01-preview"
			case "azure Responses version":
				settings.AzureResponsesVersion = "2025-04-01-preview"
			default:
				current.Name = "new label"
			}
			current.SetOtherSettings(settings)

			stale, routingChanged := channelModelProbesInvalidatedByEdit(previous, &current)

			if test.wantStale {
				assert.Equal(t, []string{"model-a"}, stale)
			} else {
				assert.Empty(t, stale)
			}
			assert.Equal(t, test.wantStale, routingChanged)
		})
	}
}

func TestContextLengthProbeVendorNativeRequests(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		model       string
		path        string
	}{
		{name: "perplexity", channelType: constant.ChannelTypePerplexity, model: "sonar", path: "/chat/completions"},
		{name: "minimax", channelType: constant.ChannelTypeMiniMax, model: "MiniMax-M2.7", path: "/v1/text/chatcompletion_v2"},
		{name: "baidu", channelType: constant.ChannelTypeBaiduV2, model: "ernie-4.5-turbo-128k", path: "/v2/chat/completions"},
		{name: "zhipu", channelType: constant.ChannelTypeZhipu_v4, model: "glm-4.6", path: "/api/paas/v4/chat/completions"},
		{name: "ali", channelType: constant.ChannelTypeAli, model: "qwen-plus", path: "/compatible-mode/v1/chat/completions"},
		{name: "volcengine", channelType: constant.ChannelTypeVolcEngine, model: "ep-probe", path: "/api/v3/chat/completions"},
		{name: "moonshot messages", channelType: constant.ChannelTypeMoonshot, model: "kimi-k2.6", path: "/anthropic/v1/messages"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(contextLengthProbeEnv, "true")
			t.Setenv(maxOutputTokensProbeEnv, "false")
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, test.path, r.URL.Path)
				assert.Equal(t, "Bearer probe-key", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				if test.channelType == constant.ChannelTypeBaiduV2 {
					assert.Equal(t, "probe-app", r.Header.Get("appid"))
				}
				var request struct {
					Model     string `json:"model"`
					MaxTokens int    `json:"max_tokens"`
					Messages  []struct {
						Role    string `json:"role"`
						Content any    `json:"content"`
					} `json:"messages"`
				}
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, test.model, request.Model)
				assert.Equal(t, 1, request.MaxTokens)
				if assert.Len(t, request.Messages, 1) {
					assert.Equal(t, "user", request.Messages[0].Role)
					assert.Equal(t, strings.Repeat(" x", 8), request.Messages[0].Content)
				}
				w.Header().Set("Content-Type", "application/json")
				if test.channelType == constant.ChannelTypeMoonshot {
					assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))
					_, _ = w.Write([]byte(`{"usage":{"input_tokens":5,"cache_creation_input_tokens":7,"cache_read_input_tokens":11}}`))
					return
				}
				_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":23,"completion_tokens":1}}`))
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL
			key := "probe-key"
			if test.channelType == constant.ChannelTypeBaiduV2 {
				key += "|probe-app"
			}
			outcome, err := sendContextLengthProbe(&model.Channel{Type: test.channelType, Key: key, BaseURL: &baseURL}, test.model, 8)

			require.NoError(t, err)
			assert.Equal(t, 23, outcome.promptTokens)
			assert.Zero(t, outcome.limit)
			assert.False(t, outcome.rejected)
			assert.Equal(t, 1, requests)
		})
	}
}

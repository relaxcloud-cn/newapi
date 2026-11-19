package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupChannelModelContextTable(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&ChannelModelContext{}))
	require.NoError(t, DB.Exec("DELETE FROM channel_model_contexts").Error)
	t.Cleanup(func() {
		DB.Exec("DELETE FROM channel_model_contexts")
	})
}

func TestReplaceChannelUpstreamModelContextsReplacesPreviousListing(t *testing.T) {
	setupChannelModelContextTable(t)

	require.NoError(t, ReplaceChannelUpstreamModelContexts(7, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 128000, MaxOutputTokens: 4096},
		"model-b": {ContextWindow: 32768},
		"empty":   {},
	}))
	require.NoError(t, ReplaceChannelUpstreamModelContexts(8, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 1000},
	}))
	require.NoError(t, ReplaceChannelUpstreamModelContexts(7, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 64000},
	}))

	contexts, err := GetChannelModelContexts(7)
	require.NoError(t, err)
	assert.Equal(t, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 64000, ContextWindow: 64000},
	}, contexts)

	other, err := GetChannelModelContexts(8)
	require.NoError(t, err)
	assert.Equal(t, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 1000, ContextWindow: 1000},
	}, other)
}

func TestProbeLimitTightensUpstreamMetadataPerField(t *testing.T) {
	setupChannelModelContextTable(t)

	require.NoError(t, UpsertChannelProbeModelContext(9, "model-a", ModelContextMetadata{ContextLength: 4096}))
	require.NoError(t, UpsertChannelProbeModelContext(9, "model-a", ModelContextMetadata{MaxOutputTokens: 512}))
	require.NoError(t, UpsertChannelProbeModelContext(9, "model-a", ModelContextMetadata{}))
	probed, err := GetChannelProbeModelNames(9)
	require.NoError(t, err)
	assert.Contains(t, probed, "model-a")

	contexts, err := GetChannelModelContexts(9)
	require.NoError(t, err)
	assert.Equal(t, ModelContextMetadata{ContextLength: 4096, ContextWindow: 4096, MaxOutputTokens: 512}, contexts["model-a"])

	require.NoError(t, ReplaceChannelUpstreamModelContexts(9, map[string]ModelContextMetadata{
		"model-a": {ContextLength: 8192},
	}))
	contexts, err = GetChannelModelContexts(9)
	require.NoError(t, err)
	assert.Equal(t, ModelContextMetadata{ContextLength: 4096, ContextWindow: 4096, MaxOutputTokens: 512}, contexts["model-a"])
}

func TestConservativeModelContextRequiresEveryRouteToReportAField(t *testing.T) {
	assert.Equal(t, ModelContextMetadata{}, conservativeModelContext(nil))
	assert.Equal(t, ModelContextMetadata{}, conservativeModelContext([]ModelContextMetadata{
		{ContextLength: 131072, ContextWindow: 131072, MaxOutputTokens: 8192},
		{ContextLength: 32768, ContextWindow: 32768},
		{},
		{MaxOutputTokens: 16384},
	}))
	assert.Equal(t,
		ModelContextMetadata{ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 8192},
		conservativeModelContext([]ModelContextMetadata{
			{ContextLength: 131072, ContextWindow: 131072, MaxOutputTokens: 8192},
			{ContextLength: 32768, ContextWindow: 32768, MaxOutputTokens: 16384},
		}),
	)
}

func TestModelContextMetadataNormalized(t *testing.T) {
	assert.Equal(t, ModelContextMetadata{ContextLength: 100, ContextWindow: 100}, ModelContextMetadata{ContextWindow: 100}.Normalized())
	assert.Equal(t, ModelContextMetadata{MaxOutputTokens: 5}, ModelContextMetadata{ContextLength: -1, MaxOutputTokens: 5}.Normalized())
	assert.True(t, ModelContextMetadata{ContextLength: -3}.Normalized().IsEmpty())
}

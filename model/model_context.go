package model

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	// ChannelModelContextSourceUpstream marks limits reported by a channel's
	// own model-list endpoint. A fresh listing replaces the previous one.
	ChannelModelContextSourceUpstream = "upstream"
	// ChannelModelContextSourceProbe marks limits parsed from an explicit
	// upstream limit error returned to an opt-in probe request.
	ChannelModelContextSourceProbe = "probe"
)

// ModelContextMetadata carries the model limits exposed through /v1/models.
type ModelContextMetadata struct {
	ContextLength   int `json:"context_length,omitempty"`
	ContextWindow   int `json:"context_window,omitempty"`
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// IsEmpty reports whether no positive limit is known.
func (m ModelContextMetadata) IsEmpty() bool {
	return m.ContextLength <= 0 && m.ContextWindow <= 0 && m.MaxOutputTokens <= 0
}

// Normalized drops non-positive values and fills context_length and
// context_window from each other, since upstreams usually report only one.
func (m ModelContextMetadata) Normalized() ModelContextMetadata {
	m.ContextLength = max(m.ContextLength, 0)
	m.ContextWindow = max(m.ContextWindow, 0)
	m.MaxOutputTokens = max(m.MaxOutputTokens, 0)
	if m.ContextLength == 0 {
		m.ContextLength = m.ContextWindow
	}
	if m.ContextWindow == 0 {
		m.ContextWindow = m.ContextLength
	}
	return m
}

// overlay returns m with every positive field of override applied.
func (m ModelContextMetadata) overlay(override ModelContextMetadata) ModelContextMetadata {
	if override.ContextLength > 0 {
		m.ContextLength = override.ContextLength
	}
	if override.ContextWindow > 0 {
		m.ContextWindow = override.ContextWindow
	}
	if override.MaxOutputTokens > 0 {
		m.MaxOutputTokens = override.MaxOutputTokens
	}
	return m
}

// ChannelModelContext stores limits observed for one public model name on one
// channel. Model-mapping aliases are stored under the public name the channel
// serves, carrying the limits of the upstream model they resolve to.
type ChannelModelContext struct {
	Id              int    `json:"id"`
	ChannelId       int    `json:"channel_id" gorm:"not null;uniqueIndex:uk_channel_model_context,priority:1"`
	ModelName       string `json:"model_name" gorm:"type:varchar(255);not null;uniqueIndex:uk_channel_model_context,priority:2"`
	Source          string `json:"source" gorm:"type:varchar(16);not null;uniqueIndex:uk_channel_model_context,priority:3"`
	ContextLength   int    `json:"context_length"`
	ContextWindow   int    `json:"context_window"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	UpdatedTime     int64  `json:"updated_time" gorm:"bigint"`
}

func (c ChannelModelContext) metadata() ModelContextMetadata {
	return ModelContextMetadata{
		ContextLength:   c.ContextLength,
		ContextWindow:   c.ContextWindow,
		MaxOutputTokens: c.MaxOutputTokens,
	}
}

// ReplaceChannelUpstreamModelContexts replaces the upstream-reported limits of
// a channel with the latest model listing. Models absent from the listing lose
// their previous upstream observation so stale values are never exposed.
func ReplaceChannelUpstreamModelContexts(channelID int, metadata map[string]ModelContextMetadata) error {
	if channelID <= 0 {
		return nil
	}
	now := common.GetTimestamp()
	rows := make([]ChannelModelContext, 0, len(metadata))
	for modelName, values := range metadata {
		modelName = strings.TrimSpace(modelName)
		values = values.Normalized()
		if modelName == "" || values.IsEmpty() {
			continue
		}
		rows = append(rows, ChannelModelContext{
			ChannelId:       channelID,
			ModelName:       modelName,
			Source:          ChannelModelContextSourceUpstream,
			ContextLength:   values.ContextLength,
			ContextWindow:   values.ContextWindow,
			MaxOutputTokens: values.MaxOutputTokens,
			UpdatedTime:     now,
		})
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("channel_id = ? AND source = ?", channelID, ChannelModelContextSourceUpstream).
			Delete(&ChannelModelContext{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		return tx.CreateInBatches(rows, 100).Error
	})
}

// UpsertChannelProbeModelContext merges limits parsed from an upstream probe.
// An empty values record is still persisted: it marks the model as probed so
// an upstream that exposes no usable limit is not probed after every restart.
func UpsertChannelProbeModelContext(channelID int, modelName string, values ModelContextMetadata) error {
	modelName = strings.TrimSpace(modelName)
	values = values.Normalized()
	if channelID <= 0 || modelName == "" {
		return nil
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var existing ChannelModelContext
		result := tx.Where("channel_id = ? AND model_name = ? AND source = ?", channelID, modelName, ChannelModelContextSourceProbe).
			Limit(1).Find(&existing)
		if result.Error != nil {
			return result.Error
		}
		merged := existing.metadata().overlay(values)
		if result.RowsAffected == 0 {
			return tx.Create(&ChannelModelContext{
				ChannelId:       channelID,
				ModelName:       modelName,
				Source:          ChannelModelContextSourceProbe,
				ContextLength:   merged.ContextLength,
				ContextWindow:   merged.ContextWindow,
				MaxOutputTokens: merged.MaxOutputTokens,
				UpdatedTime:     common.GetTimestamp(),
			}).Error
		}
		return tx.Model(&ChannelModelContext{}).Where("id = ?", existing.Id).Updates(map[string]any{
			"context_length":    merged.ContextLength,
			"context_window":    merged.ContextWindow,
			"max_output_tokens": merged.MaxOutputTokens,
			"updated_time":      common.GetTimestamp(),
		}).Error
	})
}

// GetChannelProbeModelNames returns models whose one-time automatic probe has
// already completed, including probes that found no usable limit.
func GetChannelProbeModelNames(channelID int) (map[string]struct{}, error) {
	probed := make(map[string]struct{})
	if channelID <= 0 {
		return probed, nil
	}
	var rows []ChannelModelContext
	if err := DB.Select("model_name").Where("channel_id = ? AND source = ?", channelID, ChannelModelContextSourceProbe).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		probed[row.ModelName] = struct{}{}
	}
	return probed, nil
}

// DeleteChannelProbeModelContexts clears the probe results and completion
// markers of the given models so their next save probes them again.
func DeleteChannelProbeModelContexts(channelID int, modelNames []string) error {
	if channelID <= 0 || len(modelNames) == 0 {
		return nil
	}
	return DB.Where("channel_id = ? AND source = ? AND model_name IN ?", channelID, ChannelModelContextSourceProbe, modelNames).
		Delete(&ChannelModelContext{}).Error
}

// GetChannelModelContexts returns the effective observed limits of a channel:
// upstream-reported values win over probe values field by field.
func GetChannelModelContexts(channelID int) (map[string]ModelContextMetadata, error) {
	var rows []ChannelModelContext
	if err := DB.Where("channel_id = ?", channelID).Find(&rows).Error; err != nil {
		return nil, err
	}
	return mergeChannelModelContextRows(rows)[channelID], nil
}

// mergeChannelModelContextRows indexes rows by channel and model. Explicit
// probe errors can only tighten an upstream declaration, never raise it.
func mergeChannelModelContextRows(rows []ChannelModelContext) map[int]map[string]ModelContextMetadata {
	merged := make(map[int]map[string]ModelContextMetadata)
	for _, row := range rows {
		if merged[row.ChannelId] == nil {
			merged[row.ChannelId] = make(map[string]ModelContextMetadata)
		}
		current := merged[row.ChannelId][row.ModelName]
		observed := row.metadata().Normalized()
		merged[row.ChannelId][row.ModelName] = ModelContextMetadata{
			ContextLength:   minPositiveContextLimit(current.ContextLength, observed.ContextLength),
			ContextWindow:   minPositiveContextLimit(current.ContextWindow, observed.ContextWindow),
			MaxOutputTokens: minPositiveContextLimit(current.MaxOutputTokens, observed.MaxOutputTokens),
		}
	}
	return merged
}

func minPositiveContextLimit(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

// conservativeModelContext keeps, per field, the smallest value observed on every route.
// A field stays unknown when any eligible route has no observation, because exposing
// the minimum of only observed routes could still exceed an unseen channel's limit.
func conservativeModelContext(routes []ModelContextMetadata) ModelContextMetadata {
	minimum := func(field func(ModelContextMetadata) int) int {
		if len(routes) == 0 {
			return 0
		}
		result := 0
		for _, route := range routes {
			value := field(route)
			if value <= 0 {
				return 0
			}
			if result == 0 || value < result {
				result = value
			}
		}
		return result
	}
	return ModelContextMetadata{
		ContextLength:   minimum(func(m ModelContextMetadata) int { return m.ContextLength }),
		ContextWindow:   minimum(func(m ModelContextMetadata) int { return m.ContextWindow }),
		MaxOutputTokens: minimum(func(m ModelContextMetadata) int { return m.MaxOutputTokens }),
	}
}

// GetModelContextMetadataForGroups resolves the limits to expose for the given
// public model names to a caller whose requests may route through groups.
// Administrator-configured model metadata wins per field; otherwise the value
// is the minimum only when every enabled channel serving the model in those
// groups reports that field (all groups when none are given).
func GetModelContextMetadataForGroups(modelNames []string, groups []string) (map[string]ModelContextMetadata, error) {
	result := make(map[string]ModelContextMetadata)
	modelNames = normalizeLookupValues(modelNames)
	if len(modelNames) == 0 {
		return result, nil
	}

	type route struct {
		Model     string
		ChannelId int
	}
	var routes []route
	query := DB.Table("abilities").
		Select("DISTINCT abilities.model as model, abilities.channel_id as channel_id").
		Joins("JOIN channels ON abilities.channel_id = channels.id").
		Where("abilities.model IN ? AND abilities.enabled = ? AND channels.status = ?", modelNames, true, common.ChannelStatusEnabled)
	groups = normalizeLookupValues(groups)
	if len(groups) > 0 {
		query = query.Where("abilities."+commonGroupCol+" IN ?", groups)
	}
	if err := query.Scan(&routes).Error; err != nil {
		return nil, err
	}

	observed := make(map[int]map[string]ModelContextMetadata)
	if len(routes) > 0 {
		channelIDs := make([]int, 0, len(routes))
		seen := make(map[int]struct{}, len(routes))
		for _, r := range routes {
			if _, ok := seen[r.ChannelId]; ok {
				continue
			}
			seen[r.ChannelId] = struct{}{}
			channelIDs = append(channelIDs, r.ChannelId)
		}
		var rows []ChannelModelContext
		if err := DB.Where("channel_id IN ? AND model_name IN ?", channelIDs, modelNames).Find(&rows).Error; err != nil {
			return nil, err
		}
		observed = mergeChannelModelContextRows(rows)
	}

	routeValues := make(map[string][]ModelContextMetadata, len(modelNames))
	for _, r := range routes {
		routeValues[r.Model] = append(routeValues[r.Model], observed[r.ChannelId][r.Model])
	}

	// Configured metadata lives in the pricing cache; refresh it if stale.
	GetPricing()
	for _, modelName := range modelNames {
		values := conservativeModelContext(routeValues[modelName]).
			overlay(GetModelConfiguredContextMetadata(modelName))
		if !values.IsEmpty() {
			result[modelName] = values
		}
	}
	return result, nil
}

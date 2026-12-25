package service

import (
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// LiveUsage is only updated by the upstream reader. GPT reports a cumulative
// clock. Gemini reports prompt and response tokens for each generation.
type LiveUsage struct {
	LiveAudit
	Tokens          dto.RealtimeUsage
	Active, Standby float64
	Reported, Final bool
}

type liveModality struct {
	Modality   string
	TokenCount int
}

type geminiLiveUsage struct {
	TotalTokenCount, CachedContentTokenCount                                                                int
	PromptTokenCount, ResponseTokenCount, CandidatesTokenCount, ThoughtsTokenCount, ToolUsePromptTokenCount int
	PromptTokensDetails, ResponseTokensDetails, CandidatesTokensDetails, ToolUsePromptTokensDetails         []liveModality
}

func (u *LiveUsage) AddGemini(data []byte) (bool, error) {
	var event struct {
		UsageMetadata *geminiLiveUsage
		SetupComplete *struct {
			Model        string
			ModelVersion string
		}
		ServerContent *struct {
			TurnComplete       bool
			GenerationComplete bool
		}
		ToolCall *struct{}
	}
	if err := common.Unmarshal(data, &event); err != nil {
		return false, err
	}
	if setup := event.SetupComplete; setup != nil {
		u.ObserveModel(setup.Model)
		u.ObserveModel(setup.ModelVersion)
	}
	if event.ToolCall != nil {
		u.toolCalls++
	}
	if event.ServerContent != nil {
		if event.ServerContent.TurnComplete {
			u.turns++
		}
		if event.ServerContent.GenerationComplete {
			u.generations++
		}
	}
	g := event.UsageMetadata
	if g == nil {
		return false, nil
	}
	if g.ResponseTokenCount == 0 {
		g.ResponseTokenCount = g.CandidatesTokenCount
	}
	if len(g.ResponseTokensDetails) == 0 {
		g.ResponseTokensDetails = g.CandidatesTokensDetails
	}
	invalid := errors.New("invalid Gemini live usage")
	for _, n := range []int{g.PromptTokenCount, g.ToolUsePromptTokenCount, g.ResponseTokenCount, g.ThoughtsTokenCount, g.CandidatesTokenCount} {
		if n < 0 || n > math.MaxInt32 {
			return false, invalid
		}
	}
	input := g.PromptTokenCount + g.ToolUsePromptTokenCount
	output := g.ResponseTokenCount + g.ThoughtsTokenCount
	if input+output > math.MaxInt32-u.Tokens.TotalTokens {
		return false, invalid
	}
	var ai, ao, image int
	for _, m := range append(g.PromptTokensDetails, g.ToolUsePromptTokensDetails...) {
		if m.TokenCount < 0 || m.TokenCount > input {
			return false, invalid
		}
		switch m.Modality {
		case "AUDIO":
			ai += m.TokenCount
		case "IMAGE", "VIDEO":
			image += m.TokenCount
		}
	}
	for _, m := range g.ResponseTokensDetails {
		if m.TokenCount < 0 || m.TokenCount > output {
			return false, invalid
		}
		if m.Modality == "AUDIO" {
			ao += m.TokenCount
		}
	}
	if ai+image > input || ao > output {
		return false, invalid
	}
	u.usageCount++
	if len(u.events) < maxLiveAudit {
		u.events = append(u.events, liveUsageEvent{
			Seq: u.usageCount, Prompt: g.PromptTokenCount, Tool: g.ToolUsePromptTokenCount, Response: g.ResponseTokenCount,
			Thoughts: g.ThoughtsTokenCount, Total: g.TotalTokenCount, Cached: g.CachedContentTokenCount,
			Image: image, AudioIn: ai, AudioOut: ao, ToolCalls: u.toolCalls, ToolResponses: u.toolResponses,
			Turns: u.turns, Generations: u.generations,
		})
	}
	u.Tokens.InputTokens += input
	u.Tokens.OutputTokens += output
	u.Tokens.TotalTokens += input + output
	u.Tokens.InputTokenDetails.AudioTokens += ai
	u.Tokens.InputTokenDetails.ImageTokens += image
	u.Tokens.InputTokenDetails.TextTokens += input - ai - image
	u.Tokens.OutputTokenDetails.AudioTokens += ao
	u.Tokens.OutputTokenDetails.TextTokens += output - ao
	u.Reported = true
	return true, nil
}

func (u *LiveUsage) UpdateGPT(data []byte) (string, error) {
	var event struct {
		Type    string
		Session *struct{ Model string }
		Usage   *struct {
			Seconds *float64 `json:"seconds"`
			Active  *float64 `json:"active_seconds"`
			Paused  *float64 `json:"paused_seconds"`
		}
	}
	if err := common.Unmarshal(data, &event); err != nil {
		return "", err
	}
	if event.Type == "session.started" && event.Session != nil {
		u.ObserveModel(event.Session.Model)
	}
	if event.Type != "session.usage.updated" && event.Type != "session.closed" {
		return event.Type, nil
	}
	v := event.Usage
	invalid := errors.New("invalid GPT live usage")
	if v == nil || v.Seconds == nil {
		return event.Type, invalid
	}
	total := *v.Seconds
	if math.IsNaN(total) || total < 0 || total > billingexpr.MaxAudioBillingSeconds {
		return event.Type, invalid
	}
	active, standby := total, 0.0
	if v.Paused != nil {
		standby = *v.Paused
		active = total - standby
	}
	if v.Active != nil {
		active = *v.Active
		if v.Paused == nil {
			standby = total - active
		}
	}
	if math.IsNaN(active+standby) || active < 0 || standby < 0 || math.Abs(active+standby-total) > 0.001 {
		return event.Type, invalid
	}
	if total+0.001 < u.Active+u.Standby {
		return event.Type, nil
	} // sideband replay
	u.Active, u.Standby = active, standby
	u.Reported = true
	u.Final = event.Type == "session.closed"
	return event.Type, nil
}

func (u LiveUsage) price(info *relaycommon.RelayInfo) (int, *billingexpr.TieredResult) {
	params := realtimeBillingParams(info, &u.Tokens)
	params.LiveActiveSeconds, params.LiveStandbySeconds = u.Active, u.Standby
	_, quota, result := TryTieredSettle(info, params)
	return quota, result
}

// Reserve the next interval on the existing billing session. No separate
// charge is posted for updates, so close and disconnect settle identically.
func (u LiveUsage) Reserve(info *relaycommon.RelayInfo, duration bool) error {
	if duration {
		u.Active += 60
	}
	quota, result := u.price(info)
	if result == nil || info.QuotaClamp != nil || quota < 0 {
		return errors.New("invalid live reservation")
	}
	if !duration {
		headroom := info.PriceData.QuotaToPreConsume
		if headroom > math.MaxInt32-quota {
			return errors.New("live reservation exceeds quota limit")
		}
		quota += headroom
	}
	if quota <= info.Billing.GetPreConsumedQuota() {
		return nil
	}
	return info.Billing.ReserveBeforeSubmit(quota)
}

func (u LiveUsage) Settle(c *gin.Context, info *relaycommon.RelayInfo, transport string) {
	if !u.Reported {
		logger.LogWarn(c, "live session ended without provider usage")
		info.Billing.Refund(c)
		return
	}
	quota, result := u.price(info)
	if quota < 0 || result == nil {
		quota = info.Billing.GetPreConsumedQuota()
		logger.LogError(c, "live settlement retained reservation after pricing failure")
	}
	if err := SettleBilling(c, info, quota); err != nil {
		logger.LogError(c, "live billing settlement failed")
		return
	}
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
	model.UpdateChannelUsedQuota(info.ChannelId, quota)
	ratios := info.PriceData.GroupRatioInfo
	other := GenerateWssOtherInfo(c, info, &u.Tokens, 0, ratios.GroupRatio, 0, 0, 0, 0, ratios.GroupSpecialRatio)
	other.SetPublic("ws", transport != "webrtc")
	other.SetPublic("live_transport", transport)
	u.addAudit(other, transport)
	other.SetPublic("live_final_usage", u.Final)
	other.SetPublic("image_input", u.Tokens.InputTokenDetails.ImageTokens)
	InjectTieredBillingInfo(other, info, result)
	attachQuotaSaturation(c, info, other)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId, ModelName: info.OriginModelName, TokenId: info.TokenId,
		TokenName: c.GetString("token_name"), Quota: quota, Group: info.UsingGroup, IsStream: true,
		PromptTokens: u.Tokens.InputTokens, CompletionTokens: u.Tokens.OutputTokens,
		UseTimeSeconds: int(time.Since(info.StartTime) / time.Second), Other: other,
	})
}

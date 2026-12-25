package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// Bound the log, never the usage counters. Do not retain prompts, media,
// SDP, session handles, tool arguments, results or raw delegation IDs.
const maxLiveAudit = 64

type liveUsageEvent struct {
	Seq           int   `json:"seq"`
	At            int64 `json:"at_ms"`
	Prompt        int   `json:"prompt"`
	Tool          int   `json:"tool_prompt"`
	Response      int   `json:"response"`
	Thoughts      int   `json:"thoughts"`
	Total         int   `json:"upstream_total"`
	Cached        int   `json:"cached"`
	Image         int   `json:"image"`
	AudioIn       int   `json:"audio_in"`
	AudioOut      int   `json:"audio_out"`
	ToolCalls     int   `json:"tool_calls"`
	ToolResponses int   `json:"tool_responses"`
	Turns         int   `json:"turns_completed"`
	Generations   int   `json:"generations_completed"`
	Draining      bool  `json:"draining"`
	Written       bool  `json:"ws_write_ok"`
}

type liveDelegation struct {
	Kind    string `json:"kind"`
	At      int64  `json:"at_ms"`
	ID      string `json:"id_sha256_prefix,omitempty"`
	EventID string `json:"event_sha256_prefix,omitempty"`
	Offset  *int64 `json:"offset_ms,omitempty"`
	Status  string `json:"status"`
}

type LiveAudit struct {
	RequestModel, SentModel, reportedModel                                 string
	VideoAnswer                                                            bool
	usageCount, writtenUsage, turns, generations, toolCalls, toolResponses int
	events                                                                 []liveUsageEvent
	delegationEvents                                                       []liveDelegation
	received, forwarded, suppressed, updates                               int
	recent                                                                 map[[32]byte]bool
	window                                                                 [][32]byte
	next                                                                   int
	pending                                                                [32]byte
	canRemember                                                            bool
}

var liveModelID = regexp.MustCompile(`^(models/)?[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (a *LiveAudit) ObserveModel(name string) {
	if liveModelID.MatchString(name) {
		a.reportedModel = name
	}
}

func (a *LiveAudit) MarkGeminiEvent(ms int64, draining bool) {
	if a.usageCount > 0 && a.usageCount <= len(a.events) {
		e := &a.events[a.usageCount-1]
		e.At = ms
		e.Draining = draining
	}
}

func liveIDHash(id string) string {
	if id == "" {
		return ""
	}
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:12])
}

func (a *LiveAudit) ObserveClient(data []byte, gemini bool, elapsed time.Duration) {
	if gemini {
		if bytes.Contains(data, []byte("toolResponse")) || bytes.Contains(data, []byte("tool_response")) {
			var fields map[string]any
			if common.Unmarshal(data, &fields) == nil && (fields["toolResponse"] != nil || fields["tool_response"] != nil) {
				a.toolResponses++
			}
		}
		return
	}
	if !bytes.Contains(data, []byte("delegation_id")) {
		return
	}
	var event struct {
		Type string
		ID   string `json:"delegation_id"`
	}
	if common.Unmarshal(data, &event) != nil || event.ID == "" {
		return
	}
	a.updates++
	if len(a.delegationEvents) < maxLiveAudit {
		a.delegationEvents = append(a.delegationEvents, liveDelegation{Kind: event.Type, At: elapsed.Milliseconds(), ID: liveIDHash(event.ID), Status: "sent_upstream"})
	}
}

// Only an identical creation frame previously written to this WebSocket
// can be suppressed. Never infer identity from transcript text or offset.
// WebRTC sideband is observation only: media and data go directly to the peer.
func (a *LiveAudit) ObserveDelegation(data []byte, ms int64, sideband bool) bool {
	var event struct {
		EventID    string `json:"event_id"`
		Offset     *int64 `json:"offset_ms"`
		Delegation struct{ ID string }
	}
	_ = common.Unmarshal(data, &event)
	a.received++
	a.canRemember = !sideband && event.Delegation.ID != ""
	status := "ws_write_failed"
	if sideband {
		status = "sideband"
	}
	replay := false
	if a.canRemember {
		a.pending = sha256.Sum256(data)
		replay = a.recent[a.pending]
		if replay {
			a.suppressed++
			status = "exact_replay"
		}
	}
	if len(a.delegationEvents) < maxLiveAudit {
		a.delegationEvents = append(a.delegationEvents, liveDelegation{Kind: "session.delegation.created", At: ms, ID: liveIDHash(event.Delegation.ID), EventID: liveIDHash(event.EventID), Offset: event.Offset, Status: status})
	}
	return replay
}

func (a *LiveAudit) MarkForwarded(usage, delegation bool) {
	if usage {
		a.writtenUsage++
		if a.usageCount > 0 && a.usageCount <= len(a.events) {
			a.events[a.usageCount-1].Written = true
		}
	}
	if !delegation {
		return
	}
	a.forwarded++
	if a.received+a.updates <= len(a.delegationEvents) {
		a.delegationEvents[len(a.delegationEvents)-1].Status = "ws_write_ok"
	}
	if !a.canRemember {
		return
	}
	if a.recent == nil {
		a.recent = make(map[[32]byte]bool)
	}
	if len(a.window) < maxLiveAudit {
		a.window = append(a.window, a.pending)
	} else {
		delete(a.recent, a.window[a.next])
		a.window[a.next] = a.pending
		a.next = (a.next + 1) % maxLiveAudit
	}
	a.recent[a.pending] = true
}

func (a *LiveAudit) addAudit(other *model.LogOther, transport string) {
	other.SetAdmin("live_requested_model", a.RequestModel)
	other.SetAdmin("live_sent_model", a.SentModel)
	if a.reportedModel != "" {
		other.SetAdmin("live_reported_model", a.reportedModel)
	}
	if transport == "webrtc" {
		other.SetPublic("live_video_negotiated", a.VideoAnswer)
	}
	if a.usageCount > 0 {
		other.SetPublic("live_usage_event_count", a.usageCount)
		other.SetPublic("live_usage_ws_writes", a.writtenUsage)
		other.SetPublic("live_usage_events", a.events)
		other.SetPublic("live_usage_truncated", a.usageCount > len(a.events))
		other.SetPublic("live_tool_responses", a.toolResponses)
	}
	if a.received+a.updates > 0 {
		other.SetAdmin("live_delegations", a.delegationEvents)
		other.SetAdmin("live_delegations_truncated", a.received+a.updates > len(a.delegationEvents))
		other.SetAdmin("live_delegations_received", a.received)
		other.SetAdmin("live_delegations_forwarded", a.forwarded)
		other.SetAdmin("live_delegations_suppressed", a.suppressed)
	}
}

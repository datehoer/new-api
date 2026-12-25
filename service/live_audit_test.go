package service

import (
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestLiveGeminiReceiptScope(t *testing.T) {
	var u LiveUsage
	// Synthetic second generation illustrating the billing delta, not a captured frame.
	_, err := u.AddGemini([]byte(`{"toolCall":{},"usageMetadata":{"promptTokenCount":6361,"responseTokenCount":509,"thoughtsTokenCount":50,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":1100}]}}`))
	require.NoError(t, err)
	u.MarkGeminiEvent(1200, false)
	u.MarkForwarded(true, false)
	u.ObserveClient([]byte(`{"toolResponse":{"functionResponses":[]}}`), true, 2*time.Second)
	_, err = u.AddGemini([]byte(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":6493,"responseTokenCount":168,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":1100}]}}`))
	require.NoError(t, err)
	u.MarkGeminiEvent(2500, true)
	require.Len(t, u.events, 2)
	assert.True(t, u.events[0].Written)
	assert.Equal(t, 0, u.events[0].ToolResponses)
	assert.Equal(t, 1, u.events[1].ToolResponses)
	assert.True(t, u.events[1].Draining)
	assert.False(t, u.events[1].Written)
	assert.Equal(t, 12854, u.Tokens.InputTokens)
	assert.Equal(t, 727, u.Tokens.OutputTokens)
	assert.Equal(t, 2200, u.Tokens.InputTokenDetails.ImageTokens)
	assert.Equal(t, 1, u.writtenUsage)
	for range maxLiveAudit {
		_, err = u.AddGemini([]byte(`{"usageMetadata":{"promptTokenCount":1}}`))
		require.NoError(t, err)
		u.MarkGeminiEvent(3000, false)
		u.MarkForwarded(true, false)
	}
	assert.Equal(t, 12854+maxLiveAudit, u.Tokens.InputTokens)
	assert.Len(t, u.events, maxLiveAudit)
	other := model.NewLogOther()
	u.addAudit(other, "websocket")
	assert.Equal(t, true, other.Snapshot()["live_usage_truncated"])
}

func TestLiveDelegationScope(t *testing.T) {
	var a LiveAudit
	b := []byte(`{"type":"session.delegation.created","delegation":{"id":"id_hidden"},"offset_ms":13000}`)
	assert.False(t, a.ObserveDelegation(b, 1, false))
	assert.False(t, a.ObserveDelegation(b, 2, false)) // no successful write yet
	a.MarkForwarded(false, true)
	assert.True(t, a.ObserveDelegation(b, 3, false))
	assert.False(t, a.ObserveDelegation(b, 4, true))
	a.ObserveClient([]byte(`{"type":"session.commentary.append","delegation_id":"id_hidden","content":"private_result"}`), false, 5*time.Millisecond)
	assert.False(t, a.ObserveDelegation([]byte(`{"type":"session.delegation.created","delegation":{"id":"id_hidden"},"offset_ms":20400}`), 6, false))
	assert.Equal(t, a.delegationEvents[0].ID, a.delegationEvents[4].ID)
	assert.Equal(t, int64(20400), *a.delegationEvents[5].Offset)
	other := model.NewLogOther()
	a.addAudit(other, "websocket")
	assert.NotContains(t, other.JSONString(), "id_hidden")
	assert.NotContains(t, other.JSONString(), "private_result")
	assert.NotContains(t, other.Snapshot(), "live_delegations")
	assert.Contains(t, other.JSONString(), "live_delegations")
}

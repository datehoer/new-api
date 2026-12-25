package controller

import (
	"context"
	"github.com/QuantumNous/new-api/relaykit/types"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLiveSDP = "v=0\r\na=group:BUNDLE 0 1 2\r\nm=audio 9 UDP/TLS/RTP/SAVPF 96 9 0 8\r\na=mid:0\r\na=sendrecv\r\nm=video 9 UDP/TLS/RTP/SAVPF 97 98 99 100 101 102\r\na=mid:1\r\na=sendonly\r\na=rtpmap:97 H264/90000\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=mid:2\r\n"
const testLiveAnswer = "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 96\r\nm=video 9 UDP/TLS/RTP/SAVPF 97\r\na=recvonly\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"
const testDelegation = `{"type":"session.delegation.created","event_id":"evt_a","delegation":{"id":"item_secret"},"offset_ms":17800}`
const testLaterDelegation = `{"type":"session.delegation.created","event_id":"evt_b","delegation":{"id":"item_second"},"offset_ms":27400}`

func TestLiveNativeRelay(t *testing.T) {
	require.NoError(t, i18n.Init())
	user, token := setupResponsesWSRequestTest(t)
	db := model.DB
	prevBatch, prevLog, prevUnit := common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit
	common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = false, true, 500000
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error {
		if k == "group_ratio_setting.group_ratio" {
			saved[k] = v
		}
		return nil
	}))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"group_ratio_setting.group_ratio": `{"default":1}`}))
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = prevBatch, prevLog, prevUnit
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, db.Model(user).Updates(map[string]any{"quota": 500000, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	require.NoError(t, db.Model(token).Update("remain_quota", 500000).Error)
	for name, base := range map[string]string{geminiLiveModel: "https://generativelanguage.googleapis.com/v1beta/openai", gptLiveModel: "https://api.openai.com"} {
		ch := &model.Channel{Name: name, Key: "provider", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: name, BaseURL: &base}
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Group: "default", Model: name, Enabled: true}).Error)
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.RawQuery)
		assert.Empty(t, r.Header.Get("Cookie"))
		if r.URL.Path == GeminiLivePath {
			assert.Equal(t, "provider", r.Header.Get("x-goog-api-key"))
			assert.Empty(t, r.Header.Get("Authorization"))
		} else {
			assert.Equal(t, "Bearer provider", r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("x-goog-api-key"))
		}
		if r.Method == "POST" {
			assert.Equal(t, OpenAILivePath, r.URL.Path)
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "m=video") {
				var received struct{ Transport struct{ SDP string } }
				assert.NoError(t, common.Unmarshal(body, &received))
				assert.Equal(t, testLiveSDP, received.Transport.SDP)
				reply, _ := common.Marshal(gin.H{"session": gin.H{"id": "live_test", "model": gptLiveModel}, "transport": gin.H{"type": "webrtc", "sdp": testLiveAnswer}})
				w.WriteHeader(201)
				_, _ = w.Write(reply)
				return
			}
			assert.Contains(t, string(body), "offer")
			if strings.Contains(string(body), "bad-offer") {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"session":{"id":"live_test"},"transport":{"type":"webrtc","sdp":"answer"}}`)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		send := func(msg string) { assert.NoError(t, conn.WriteMessage(1, []byte(msg))) }
		if r.URL.Path == OpenAILivePath+"/live_test/attach" {
			send(`{"type":"session.closed","usage":{"seconds":60,"active_seconds":30,"paused_seconds":30}}`)
			return
		}
		_, first, err := conn.ReadMessage()
		if !assert.NoError(t, err) {
			return
		}
		if r.URL.Path == GeminiLivePath {
			assert.Contains(t, string(first), geminiLiveModel)
			send(`{"setupComplete":{}}`)
			_, frame, err := conn.ReadMessage()
			if !assert.NoError(t, err) {
				return
			}
			assert.Contains(t, string(frame), "image/jpeg")
			_, text, err := conn.ReadMessage()
			if !assert.NoError(t, err) {
				return
			}
			assert.JSONEq(t, `{"realtimeInput":{"text":"test"}}`, string(text))
			send(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":300,"promptTokensDetails":[{"modality":"AUDIO","tokenCount":100}],"responseTokenCount":100,"responseTokensDetails":[{"modality":"AUDIO","tokenCount":100}]}}`)
			send(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":400,"responseTokenCount":20,"thoughtsTokenCount":10}}`)
		} else {
			assert.Contains(t, string(first), gptLiveModel)
			send(`{"type":"session.started"}`)
			_, frame, err := conn.ReadMessage()
			if !assert.NoError(t, err) {
				return
			}
			assert.Contains(t, string(frame), "session.input_audio.append")
			send(testDelegation)
			send(testDelegation)
			send(testLaterDelegation)
			send(`{"type":"session.usage.updated","usage":{"seconds":12}}`)
			send(`{"type":"session.closed","usage":{"seconds":60}}`)
		}
	}))
	defer upstream.Close()
	tr := upstream.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	defer tr.CloseIdleConnections()
	engine := gin.New()
	live := engine.Group("", LiveCredentials, middleware.TokenAuth(), middleware.ModelRequestRateLimit(), LiveStart, middleware.Distribute(), func(c *gin.Context) {
		c.MustGet("live_session").(*liveSession).transport = tr
	})
	live.GET(GeminiLivePath, LiveRelay)
	live.GET(OpenAILivePath, LiveRelay)
	live.POST(OpenAILivePath, LiveRelay)
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	wsURL := "ws" + strings.TrimPrefix(gateway.URL, "http")
	headers := http.Header{"Authorization": {"Bearer sk-" + token.Key}}
	for _, tc := range []struct {
		path    string
		headers http.Header
		status  int
	}{
		{GeminiLivePath, nil, 401}, {OpenAILivePath, http.Header{"Origin": {"https://other.invalid"}}, 403},
	} {
		_, resp, err := websocket.DefaultDialer.Dial(wsURL+tc.path, tc.headers)
		require.Error(t, err)
		require.NotNil(t, resp)
		resp.Body.Close()
		assert.Equal(t, tc.status, resp.StatusCode)
	}
	check := func(rows, quota int) {
		t.Helper()
		require.Eventually(t, func() bool {
			liveSlots.Lock()
			defer liveSlots.Unlock()
			return liveSlots.counts[user.Id] == 0
		}, 5*time.Second, 10*time.Millisecond)
		var logs []model.Log
		require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", token.Id, model.LogTypeConsume).Order("id ASC").Find(&logs).Error)
		require.Len(t, logs, rows)
		assert.Equal(t, quota, logs[rows-1].Quota)
		switch rows {
		case 1:
			assert.Contains(t, logs[0].Other, `"live_usage_event_count":2`)
			assert.Contains(t, logs[0].Other, `"live_usage_ws_writes":2`)
			assert.NotContains(t, logs[0].Other, "live_reported_model")
		case 2:
			assert.Contains(t, logs[1].Other, `"live_delegations_received":3`)
			assert.Contains(t, logs[1].Other, `"live_delegations_forwarded":2`)
			assert.Contains(t, logs[1].Other, `"live_delegations_suppressed":1`)
			assert.NotContains(t, logs[1].Other, "item_secret")
		case 4:
			assert.Contains(t, logs[3].Other, `"live_video_negotiated":true`)
			assert.NotContains(t, logs[3].Other, "m=video")
		}
		expected := 500000
		for _, l := range logs {
			expected -= l.Quota
			assert.NotContains(t, l.Other, token.Key)
			assert.NotContains(t, l.Other, "provider\"")
		}
		wallet, err := model.GetUserQuota(user.Id, true)
		require.NoError(t, err)
		assert.Equal(t, expected, wallet)
		updated, err := model.GetTokenById(token.Id)
		require.NoError(t, err)
		assert.Equal(t, expected, updated.RemainQuota)
	}
	for i, tc := range []struct {
		path, first, next, ack string
		quota                  int
		headers                http.Header
	}{
		{GeminiLivePath + "?key=sk-" + token.Key, `{"setup":{"model":"models/gemini-4-live"}}`, `{"realtimeInput":{"text":"test"}}`, "setupComplete", 1043, nil},
		{OpenAILivePath, `{"type":"session.start","session":{"model":"gpt-live-1.2"}}`, `{"type":"session.input_audio.append","audio":"AAAA"}`, "session.started", 25000, headers},
	} {
		ws, _, err := websocket.DefaultDialer.Dial(wsURL+tc.path, tc.headers)
		require.NoError(t, err)
		_ = ws.SetReadDeadline(time.Now().Add(8 * time.Second))
		require.NoError(t, ws.WriteMessage(1, []byte(tc.first)))
		_, ack, err := ws.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(ack), tc.ack)
		if i == 0 {
			require.NoError(t, ws.WriteMessage(1, []byte(`{"realtimeInput":{"video":{"mimeType":"image/jpeg","data":"AAAA"}}}`)))
		}
		require.NoError(t, ws.WriteMessage(1, []byte(tc.next)))
		if i == 1 {
			for _, want := range []string{testDelegation, testLaterDelegation} {
				_, got, err := ws.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, want, string(got))
			}
		}
		for range 2 {
			_, _, err = ws.ReadMessage()
			require.NoError(t, err)
		}
		ws.Close()
		check(i+1, tc.quota)
	}
	post, err := http.NewRequest(http.MethodPost, gateway.URL+OpenAILivePath, strings.NewReader(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"offer"}}`))
	require.NoError(t, err)
	post.Header = headers.Clone()
	post.Header.Set("Content-Type", "application/json")
	resp, err := gateway.Client().Do(post)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, 201, resp.StatusCode, string(b))
	assert.Contains(t, string(b), "answer")
	check(3, 17500)
	videoBody, err := common.Marshal(gin.H{
		"session":   gin.H{"model": gptLiveModel, "delegation": gin.H{"type": "client"}, "audio": gin.H{"output": gin.H{"voice": "marin"}}},
		"transport": gin.H{"type": "webrtc", "sdp": testLiveSDP},
	})
	require.NoError(t, err)
	videoPost, err := http.NewRequest(http.MethodPost, gateway.URL+OpenAILivePath, strings.NewReader(string(videoBody)))
	require.NoError(t, err)
	videoPost.Header = post.Header.Clone()
	videoRes, err := gateway.Client().Do(videoPost)
	require.NoError(t, err)
	defer videoRes.Body.Close()
	require.Equal(t, 201, videoRes.StatusCode)
	var answer struct{ Transport struct{ SDP string } }
	require.NoError(t, common.DecodeJson(videoRes.Body, &answer))
	require.Equal(t, testLiveAnswer, answer.Transport.SDP)
	check(4, 17500)
	// Reject before returning SDP, and return both the token and wallet holds.
	failed, err := http.NewRequest(http.MethodPost, gateway.URL+OpenAILivePath, strings.NewReader(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"bad-offer"}}`))
	require.NoError(t, err)
	failed.Header = post.Header.Clone()
	rejected, err := gateway.Client().Do(failed)
	require.NoError(t, err)
	rejected.Body.Close()
	require.Equal(t, 400, rejected.StatusCode)
	require.Eventually(t, func() bool {
		updated, err := model.GetTokenById(token.Id)
		return err == nil && updated.RemainQuota == 500000-1043-25000-2*17500
	}, 5*time.Second, 10*time.Millisecond)
	check(4, 17500)
	require.NoError(t, db.Model(token).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "other"}).Error)
	ws, _, err := websocket.DefaultDialer.Dial(wsURL+OpenAILivePath, headers)
	require.NoError(t, err)
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(4 * time.Second))
	require.NoError(t, ws.WriteMessage(1, []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2"}}`)))
	_, msg, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(msg), "403")
	check(4, 17500)
}

func TestLiveSessionBoundaries(t *testing.T) {
	for _, bad := range []string{
		`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"sip","sdp":"a"}}`,
		`{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses"}},"transport":{"type":"webrtc","sdp":"a"}}`,
		`{"session":{"model":"other"},"transport":{"type":"webrtc","sdp":"a"}}`,
	} {
		_, _, err := liveHandshake([]byte(bad), OpenAILivePath, true)
		require.Error(t, err)
	}
	_, _, err := liveHandshake([]byte(`{"setup":{"model":"gemini-4-live","generationConfig":{"maxOutputTokens":18446744073709551615}}}`), GeminiLivePath, false)
	require.Error(t, err)
	assert.False(t, validLiveFrame(geminiLiveModel, []byte(`{"setup":{"model":"other"}}`)))
	assert.False(t, validLiveFrame(gptLiveModel, []byte(`{"type":"session.start"}`)))
	var u service.LiveUsage
	_, err = u.UpdateGPT([]byte(`{"type":"session.usage.updated","usage":{"seconds":-1}}`))
	require.Error(t, err)
	_, err = u.AddGemini([]byte(`{"usageMetadata":{"promptTokenCount":2147483647,"responseTokenCount":20}}`))
	require.Error(t, err)
	assert.False(t, u.Reported)
}

func TestLiveDiscoveryAndRealtimeHint(t *testing.T) {
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) { Relay(c, types.RelayFormatOpenAIRealtime) })
	server := httptest.NewServer(engine)
	defer server.Close()
	for _, tc := range []struct{ name, endpoint, path, transport string }{
		{geminiLiveModel, "gemini-live", GeminiLivePath, "websocket"},
		{gptLiveModel, "openai-live", OpenAILivePath, "webrtc"},
	} {
		item := buildOpenAIModel(tc.name, nil)
		assert.Equal(t, []types.EndpointType{types.EndpointType(tc.endpoint)}, item.SupportedEndpointTypes)
		assert.Equal(t, tc.path, item.Capabilities["websocket_path"])
		assert.Equal(t, tc.transport, item.Capabilities["video_transport"])
		assert.Equal(t, false, item.Capabilities["openai_realtime"])
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/realtime?model="+url.QueryEscape(tc.name), nil)
		require.NoError(t, err)
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, b, err := ws.ReadMessage()
		ws.Close()
		require.NoError(t, err)
		assert.Contains(t, string(b), "native_live_endpoint_required")
		assert.Contains(t, string(b), tc.path)
	}
	normal, err := common.Marshal(buildOpenAIModel("gpt-realtime", nil))
	require.NoError(t, err)
	assert.NotContains(t, string(normal), "capabilities")
}

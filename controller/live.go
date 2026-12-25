package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const (
	GeminiLivePath   = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	OpenAILivePath   = "/v1/live/sessions"
	geminiLiveModel  = "models/gemini-4-live"
	gptLiveModel     = "gpt-live-1.2"
	liveMaxFrame     = 1 << 20
	liveWriteTimeout = 10 * time.Second
)

func LiveCredentials(c *gin.Context) {
	r := c.Request
	if r.URL.Path == GeminiLivePath {
		key := r.Header.Get("x-goog-api-key")
		if key == "" {
			key = r.URL.Query().Get("key")
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		r.Header.Del("x-goog-api-key")
	}
	r.URL.RawQuery = ""
	r.URL.ForceQuery = false
	r.RequestURI = r.URL.Path
	if r.Method == http.MethodGet {
		if !websocket.IsWebSocketUpgrade(r) {
			c.AbortWithStatusJSON(426, gin.H{"error": "WebSocket upgrade required"})
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			origin, err := url.Parse(origins[0])
			if len(origins) != 1 || err != nil || origin.Scheme != "https" || !strings.EqualFold(origin.Host, r.Host) || origin.User != nil {
				c.AbortWithStatus(403)
				return
			}
		}
	}
}

type liveSession struct {
	client       *websocket.Conn
	first        []byte
	name         string
	info         *relaycommon.RelayInfo
	base         string
	headers      http.Header
	usage        service.LiveUsage
	started      time.Time
	attachedPath string
	transport    *http.Transport
}

// Once upgraded, middleware rejections must be sent as frames. Do not let
// Gin write HTTP error bodies to the hijacked socket.
type liveWriter struct {
	gin.ResponseWriter
	status int
}

func (w *liveWriter) WriteHeader(code int)              { w.status = code }
func (w *liveWriter) WriteHeaderNow()                   {}
func (w *liveWriter) Status() int                       { return w.status }
func (w *liveWriter) Write(b []byte) (int, error)       { return len(b), nil }
func (w *liveWriter) WriteString(b string) (int, error) { return len(b), nil }
func (w *liveWriter) Written() bool                     { return true }

var liveSlots = struct {
	sync.Mutex
	counts map[int]int
}{counts: make(map[int]int)}

func releaseLive(id int) {
	liveSlots.Lock()
	defer liveSlots.Unlock()
	liveSlots.counts[id]--
	if liveSlots.counts[id] == 0 {
		delete(liveSlots.counts, id)
	}
}

func LiveStart(c *gin.Context) {
	id := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	liveSlots.Lock()
	if liveSlots.counts[id] >= 8 {
		liveSlots.Unlock()
		c.AbortWithStatusJSON(429, gin.H{"error": "too many live sessions"})
		return
	}
	liveSlots.counts[id]++
	liveSlots.Unlock()
	s := &liveSession{}
	defer func() {
		if s.attachedPath == "" {
			releaseLive(id)
		}
	}()
	var data []byte
	var err error
	if c.Request.Method == http.MethodGet {
		up := websocket.Upgrader{HandshakeTimeout: liveWriteTimeout}
		s.client, err = up.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			c.Abort()
			return
		}
		defer s.client.Close()
		w := &liveWriter{ResponseWriter: c.Writer, status: 101}
		c.Writer = w
		defer func() {
			if w.status >= 400 {
				msg := c.GetString("live_error")
				if msg == "" {
					msg = http.StatusText(w.status)
				}
				body, _ := common.Marshal(gin.H{"type": "error", "error": gin.H{"code": w.status, "message": msg}})
				_ = liveWrite(s.client, websocket.TextMessage, body)
			}
			_ = s.client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		}()
		s.client.SetReadLimit(liveMaxFrame)
		_ = s.client.SetReadDeadline(time.Now().Add(15 * time.Second))
		_, data, err = s.client.ReadMessage()
		_ = s.client.SetReadDeadline(time.Time{})
	} else {
		data, err = io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, liveMaxFrame))
	}
	if err != nil {
		c.AbortWithStatus(400)
		return
	}
	s.first, s.name, err = liveHandshake(data, c.Request.URL.Path, s.client == nil)
	if err != nil {
		liveError(c, 400, err.Error())
		return
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		allowed, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
		if !middleware.TokenModelLimitAllows(allowed, s.name) {
			liveError(c, 403, "model access denied")
			return
		}
	}
	s.usage.RequestModel = s.name
	if s.name == geminiLiveModel {
		var request struct{ Setup struct{ Model string } }
		if common.Unmarshal(data, &request) == nil && request.Setup.Model == "gemini-4-live" {
			s.usage.RequestModel = request.Setup.Model
		}
	}
	c.Set("native_live_model", s.name)
	c.Set("live_session", s)
	c.Next()
}

func liveError(c *gin.Context, status int, message string) {
	c.Set("live_error", message)
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"message": message, "type": "live_error"}})
}

// Re-encode the validated object so that duplicate JSON members can never
// select a different model, transport or delegation at the provider.
func liveHandshake(data []byte, path string, rtc bool) ([]byte, string, error) {
	var event map[string]any
	if common.Unmarshal(data, &event) != nil {
		return nil, "", errors.New("invalid live configuration")
	}
	name := gptLiveModel
	if path == GeminiLivePath {
		name = geminiLiveModel
		setup, _ := event["setup"].(map[string]any)
		if len(event) != 1 || (setup["model"] != name && setup["model"] != "gemini-4-live") {
			return nil, "", errors.New("expected setup.model models/gemini-4-live")
		}
		setup["model"] = name
		for key, v := range setup {
			switch key {
			case "tools":
				tools, ok := v.([]any)
				if !ok {
					return nil, "", errors.New("invalid tools")
				}
				for _, tool := range tools {
					fields, _ := tool.(map[string]any)
					if len(fields) != 1 || (fields["functionDeclarations"] == nil && fields["function_declarations"] == nil) {
						return nil, "", errors.New("only client function declarations are supported")
					}
				}
			case "sessionResumption", "session_resumption":
				if cfg, ok := v.(map[string]any); !ok || cfg["handle"] != nil {
					return nil, "", errors.New("cross-session resumption is unavailable")
				}
			case "generationConfig", "generation_config":
				cfg, _ := v.(map[string]any)
				for k, val := range cfg {
					switch strings.ToLower(strings.ReplaceAll(k, "_", "")) {
					case "maxoutputtokens", "candidatecount":
						n, ok := val.(float64)
						if !ok || n < 0 || n > 1<<31-1 || n != float64(uint(n)) {
							return nil, "", errors.New("invalid generation limit")
						}
						limit := uint(n)
						if helper.ExceedsMaxTokensLimit(&limit) || (strings.EqualFold(strings.ReplaceAll(k, "_", ""), "candidateCount") && n != 1) {
							return nil, "", errors.New("invalid generation limit")
						}
					}
				}
			}
		}
	} else {
		cfg, _ := event["session"].(map[string]any)
		if cfg["model"] != name {
			return nil, "", errors.New("expected session.model gpt-live-1.2")
		}
		if d := cfg["delegation"]; d != nil {
			delegation, _ := d.(map[string]any)
			if delegation["type"] != "client" || delegation["responses"] != nil || delegation["decisions"] != nil {
				return nil, "", errors.New("use client delegation for live sessions")
			}
		}
		if cfg["video"] != nil || cfg["recording"] != nil || cfg["store"] == true {
			return nil, "", errors.New("recording, storage and session.video are unsupported; send video via WebRTC SDP")
		}
		if rtc {
			transport, _ := event["transport"].(map[string]any)
			sdp, _ := transport["sdp"].(string)
			if transport["type"] != "webrtc" || strings.TrimSpace(sdp) == "" {
				return nil, "", errors.New("expected a non-empty WebRTC SDP offer")
			}
			// Forward the entire offer. The provider negotiates codecs,
			// BUNDLE, audio, optional send-only video and the data channel.
			event = map[string]any{"session": cfg, "transport": map[string]any{"type": "webrtc", "sdp": sdp}}
		} else if event["type"] != "session.start" || event["transport"] != nil {
			return nil, "", errors.New("expected session.start")
		}
	}
	b, err := common.Marshal(event)
	return b, name, err
}

func liveWrite(ws *websocket.Conn, kind int, b []byte) error {
	_ = ws.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	return ws.WriteMessage(kind, b)
}

func LiveRelay(c *gin.Context) {
	s := c.MustGet("live_session").(*liveSession)
	info := relaycommon.GenRelayInfoWs(c, s.client)
	info.InitChannelMeta(c)
	info.IsStream = true
	info.ForcePreConsume = true
	s.info = info
	s.usage.SentModel = s.name
	if !s.configure() || info.OriginModelName != s.name {
		liveError(c, 503, "no compatible native live channel")
		return
	}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: s.first}
	estimate := 0
	if s.name == geminiLiveModel {
		estimate = 4096
	}
	price, err := helper.ModelPriceHelper(c, info, estimate, nil)
	if err != nil || info.TieredBillingSnapshot == nil {
		liveError(c, 400, "live pricing unavailable")
		return
	}
	vars := billingexpr.UsedVars(info.TieredBillingSnapshot.ExprString)
	if (s.name == gptLiveModel) != vars["live_active_seconds"] {
		liveError(c, 400, "incompatible live price")
		return
	}
	if e := service.PreConsumeBilling(c, price.QuotaToPreConsume, info); e != nil {
		liveError(c, e.StatusCode, "live quota reservation failed")
		return
	}
	defer func() {
		if s.attachedPath == "" && info.Billing != nil {
			info.Billing.Refund(c)
		}
	}()
	if s.client == nil {
		s.webRTC(c)
		return
	}
	upstream, status := s.connect(c.Request.Context(), c.Request.URL.Path)
	if upstream == nil {
		liveError(c, status, "live upstream handshake failed")
		return
	}
	defer upstream.Close()
	if liveWrite(upstream, websocket.TextMessage, s.first) != nil {
		liveError(c, 502, "upstream setup failed")
		return
	}
	s.first = nil
	s.pump(c, upstream)
}

// Only the native, approved origins receive provider credentials. Channel 27
// uses Google's OpenAI-compatible base for HTTP requests.
func (s *liveSession) configure() bool {
	i := s.info
	if i.ApiKey == "" || i.ChannelSetting.Proxy != "" || i.ChannelSetting.SystemPrompt != "" || len(i.ParamOverride) > 0 || len(i.HeadersOverride) > 0 {
		return false
	}
	base := strings.TrimRight(i.ChannelBaseUrl, "/")
	s.headers = make(http.Header)
	if s.name == geminiLiveModel {
		if i.ChannelType != constant.ChannelTypeOpenAI && i.ChannelType != constant.ChannelTypeGemini {
			return false
		}
		s.base = strings.TrimSuffix(base, "/v1beta/openai")
		s.headers.Set("x-goog-api-key", i.ApiKey)
		return s.base == "https://generativelanguage.googleapis.com"
	}
	s.base = base
	s.headers.Set("Authorization", "Bearer "+i.ApiKey)
	if i.Organization != "" {
		s.headers.Set("OpenAI-Organization", i.Organization)
	}
	return i.ChannelType == constant.ChannelTypeOpenAI && base == "https://api.openai.com"
}

func (s *liveSession) connect(ctx context.Context, path string) (*websocket.Conn, int) {
	dialer := websocket.Dialer{HandshakeTimeout: 12 * time.Second}
	if s.transport != nil {
		dialer.NetDialContext = s.transport.DialContext
		dialer.TLSClientConfig = s.transport.TLSClientConfig
	}
	ws, res, err := dialer.DialContext(ctx, "wss"+strings.TrimPrefix(s.base, "https")+path, s.headers)
	if err != nil {
		if res != nil {
			res.Body.Close()
			if res.StatusCode == 429 || res.StatusCode == 503 {
				return nil, res.StatusCode
			}
		}
		return nil, 502
	}
	ws.SetReadLimit(4 * liveMaxFrame)
	return ws, 101
}

// SDP may negotiate an idle transceiver. Its presence is not billable time.
var liveVideoMedia = regexp.MustCompile(`(?im)^m=video[ \t]+[1-9]\d*[ \t]`)
var liveID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)

func (s *liveSession) webRTC(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+OpenAILivePath, bytes.NewReader(s.first))
	if err != nil {
		liveError(c, 500, "invalid upstream endpoint")
		return
	}
	req.Header = s.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.transport != nil {
		client.Transport = s.transport
	}
	res, err := client.Do(req)
	if err != nil {
		liveError(c, 502, "WebRTC initialization failed")
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 200 {
		status := 502
		if res.StatusCode == 400 || res.StatusCode == 422 || res.StatusCode == 429 {
			status = res.StatusCode
		}
		liveError(c, status, "upstream rejected the WebRTC offer")
		return
	}
	answer, err := io.ReadAll(io.LimitReader(res.Body, liveMaxFrame+1))
	var out struct {
		Session struct {
			ID    string `json:"id"`
			Model string `json:"model,omitempty"`
		} `json:"session"`
		Transport struct {
			Type string `json:"type"`
			SDP  string `json:"sdp"`
		} `json:"transport"`
	}
	if err != nil || len(answer) > liveMaxFrame || common.Unmarshal(answer, &out) != nil || !liveID.MatchString(out.Session.ID) || out.Transport.Type != "webrtc" || out.Transport.SDP == "" {
		liveError(c, 502, "invalid WebRTC answer")
		return
	}
	// Attach with the same channel credential before returning the SDP. The
	// browser cannot relay or suppress the authoritative usage events.
	path := OpenAILivePath + "/" + out.Session.ID + "/attach"
	upstream, status := s.connect(ctx, path)
	if upstream == nil {
		liveError(c, status, "could not attach live usage monitor")
		return
	}
	s.usage.ObserveModel(out.Session.Model)
	s.usage.VideoAnswer = liveVideoMedia.MatchString(out.Transport.SDP)
	s.started = time.Now()
	s.info.SetFirstResponseTime()
	s.first = nil
	detached := c.Copy()
	detached.Request = c.Request.Clone(context.WithoutCancel(c.Request.Context()))
	detached.Request.Body = http.NoBody
	detached.Request.Header = make(http.Header)
	s.attachedPath = path
	go func() {
		defer releaseLive(s.info.UserId)
		defer func() {
			if recover() != nil {
				logger.LogError(detached, "WebRTC monitor failed")
			}
		}()
		s.pump(detached, upstream)
	}()
	c.Header("Cache-Control", "no-store")
	c.JSON(res.StatusCode, out)
}

type liveFrame struct {
	kind int
	data []byte
	err  error
}

func readLiveFrames(done <-chan struct{}, ws *websocket.Conn) <-chan liveFrame {
	if ws == nil {
		return nil
	}
	frames := make(chan liveFrame, 2)
	go func() {
		defer close(frames)
		_ = ws.SetReadDeadline(time.Now().Add(75 * time.Second))
		ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(75 * time.Second)) })
		for {
			kind, data, err := ws.ReadMessage()
			if err == nil {
				_ = ws.SetReadDeadline(time.Now().Add(75 * time.Second))
			}
			select {
			case <-done:
				return
			case frames <- liveFrame{kind, data, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	return frames
}

func validLiveFrame(name string, b []byte) bool {
	var msg map[string]any
	if common.Unmarshal(b, &msg) != nil {
		return false
	}
	if name == geminiLiveModel {
		if len(msg) != 1 {
			return false
		}
		for k := range msg {
			switch k {
			case "clientContent", "client_content", "realtimeInput", "realtime_input", "toolResponse", "tool_response":
				return true
			}
		}
		return false
	}
	kind, _ := msg["type"].(string)
	switch kind {
	case "session.close", "session.input_audio.append", "session.input_audio.mute", "session.input_audio.unmute", "session.instructions.append", "session.thinking.append", "session.commentary.append", "session.output_audio.clear", "session.interrupt", "session.input_audio.commit", "session.input_audio.clear", "session.delegation.result", "session.delegation.cancel", "session.delegation.respond", "session.delegation.complete", "session.delegation.failed":
		return true
	}
	return false
}

func (s *liveSession) authorized() bool {
	i := s.info
	token, err := model.GetTokenByIds(i.TokenId, i.UserId)
	if err != nil || token.Status != common.TokenStatusEnabled || token.Key != i.TokenKey || (token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix()) || token.UnlimitedQuota != i.TokenUnlimited {
		return false
	}
	if token.ModelLimitsEnabled && !middleware.TokenModelLimitAllows(token.GetModelLimitsMap(), s.name) {
		return false
	}
	user, err := model.GetUserById(i.UserId, false)
	if err != nil || user.Status != common.UserStatusEnabled || user.Group != i.UserGroup {
		return false
	}
	return token.Group == "" && i.TokenGroup == user.Group || token.Group == i.TokenGroup
}

// All writes and usage updates have a single owner. Client disconnects enter
// a short drain window so the final upstream usage can still be collected.
func (s *liveSession) pump(c *gin.Context, up *websocket.Conn) {
	done := make(chan struct{})
	defer close(done)
	defer func() { up.Close() }()
	transport := "websocket"
	if s.client == nil {
		transport = "webrtc"
	}
	gemini := s.name == geminiLiveModel
	defer func() { s.usage.Settle(c, s.info, transport) }()
	clientFrames := readLiveFrames(done, s.client)
	serverFrames := readLiveFrames(done, up)
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	if !s.started.IsZero() {
		timeout.Reset(2 * time.Hour)
	}
	closing := false
	closeSession := func() {
		if closing {
			return
		}
		closing = true
		clientFrames = nil
		if gemini {
			timeout.Reset(1500 * time.Millisecond)
		} else {
			_ = liveWrite(up, websocket.TextMessage, []byte(`{"type":"session.close"}`))
			timeout.Reset(5 * time.Second)
		}
	}
	var lastWindow time.Time
	var count, size int
	var reconnects int
	lastMeter := time.Now()
	lastReservation := 0.0
	for {
		select {
		case <-timeout.C:
			if closing {
				return
			}
			closeSession()
		case <-tick.C:
			if closing {
				continue
			}
			if !s.authorized() || (!gemini && time.Since(lastMeter) > 90*time.Second) {
				logger.LogWarn(c, "live session closed after authorization or usage timeout")
				closeSession()
				continue
			}
			if up.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				closeSession()
			}
			if s.client != nil && s.client.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				closeSession()
			}
		case f, ok := <-clientFrames:
			if !ok || f.err != nil {
				closeSession()
				continue
			}
			if time.Since(lastWindow) >= time.Second {
				lastWindow = time.Now()
				count = 0
				size = 0
			}
			count++
			size += len(f.data)
			if count > 250 || size > 4*liveMaxFrame || !validLiveFrame(s.name, f.data) {
				c.Set("live_error", "invalid or excessive live input")
				c.Writer.WriteHeader(400)
				closeSession()
				continue
			}
			if liveWrite(up, f.kind, f.data) != nil {
				closeSession()
			} else {
				s.usage.ObserveClient(f.data, gemini, time.Since(s.info.StartTime))
			}
		case f, ok := <-serverFrames:
			if !ok || f.err != nil {
				if s.attachedPath != "" && !s.usage.Final && reconnects < 2 {
					reconnects++
					next, _ := s.connect(c.Request.Context(), s.attachedPath)
					if next == nil && reconnects < 2 {
						reconnects++
						time.Sleep(time.Second)
						next, _ = s.connect(c.Request.Context(), s.attachedPath)
					}
					if next != nil {
						up.Close()
						up = next
						serverFrames = readLiveFrames(done, up)
						if closing {
							_ = liveWrite(up, websocket.TextMessage, []byte(`{"type":"session.close"}`))
						}
						continue
					}
				}
				if s.client != nil && !closing && !s.usage.Reported && !websocket.IsCloseError(f.err, websocket.CloseNormalClosure) {
					c.Set("live_error", "provider closed the live session before reporting usage")
					c.Writer.WriteHeader(502)
				}
				if !s.usage.Final && !gemini {
					logger.LogWarn(c, "live final usage not confirmed")
				}
				return
			}
			s.info.SetFirstResponseTime()
			var err error
			var changed, finished bool
			var kind string
			if gemini {
				changed, err = s.usage.AddGemini(f.data)
				if changed {
					s.usage.Final = true
				}
			} else {
				kind, err = s.usage.UpdateGPT(f.data)
				finished = kind == "session.closed"
				changed = kind == "session.usage.updated"
			}
			if err != nil {
				logger.LogWarn(c, "invalid live usage event")
				closeSession()
				continue
			}
			if !closing && s.started.IsZero() {
				s.started = time.Now()
				timeout.Reset(2 * time.Hour)
			}
			elapsedMS := time.Since(s.info.StartTime).Milliseconds()
			if gemini && changed {
				s.usage.MarkGeminiEvent(elapsedMS, closing)
			}
			if kind == "session.delegation.created" && s.usage.ObserveDelegation(f.data, elapsedMS, s.client == nil) {
				continue
			}
			if s.client != nil {
				if liveWrite(s.client, f.kind, f.data) != nil {
					closeSession()
				} else {
					s.usage.MarkForwarded(gemini && changed, kind == "session.delegation.created")
				}
			}
			if finished {
				return
			}
			if changed {
				lastMeter = time.Now()
			}
			// The initial GPT reservation covers one minute. Replenish in
			// half-minute steps, not on every cumulative event.
			elapsed := s.usage.Active + s.usage.Standby
			if !closing && changed && (gemini || elapsed >= lastReservation+30) {
				lastReservation = elapsed
				if s.usage.Reserve(s.info, !gemini) == nil {
					continue
				}
				logger.LogWarn(c, "live session stopped at quota boundary")
				closeSession()
			}
		}
	}
}

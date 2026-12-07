package controller

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type voiceSocketState struct {
	client                          *websocket.Conn
	model, requestID, upstreamQuery string
	first                           []byte
	reservation                     billingexpr.TokenParams
	relay                           func(*websocket.Conn, *websocket.Conn, string, []byte) (billingexpr.TokenParams, bool)
}

type voiceSocketContextKey struct{}

var voiceSessionEngine = sync.OnceValue(func() *gin.Engine {
	engine := gin.New()
	engine.ForwardedByClientIP = false
	_ = engine.SetTrustedProxies(nil)
	for _, path := range []string{"/v1/live/sessions", "/v1/realtime"} {
		engine.POST(path, func(c *gin.Context) {
			state := c.Request.Context().Value(voiceSocketContextKey{}).(*voiceSocketState)
			c.Set(common.RequestIdKey, state.requestID)
		}, middleware.BodyStorageCleanup(), middleware.TokenAuth(), middleware.ModelRequestRateLimit(), middleware.Distribute(), relaySelectedVoiceSession)
	}
	return engine
})

// Live and transcription select a model in their first frame. Authenticate the
// upgrade first; then run the ordinary auth, limit and distributor on that exact model.
func serveVoiceSocket(c *gin.Context, decodeStart func([]byte) (string, []byte, error), reservation billingexpr.TokenParams,
	relay func(*websocket.Conn, *websocket.Conn, string, []byte) (billingexpr.TokenParams, bool)) {
	up := websocket.Upgrader{} // server clients send Bearer tokens; default origin check
	ws, err := up.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(2 << 20)
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	typ, raw, err := ws.ReadMessage()
	if err != nil || typ != websocket.TextMessage {
		return
	}
	model, first, err := decodeStart(raw)
	if err != nil {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "invalid session configuration"), time.Now().Add(time.Second))
		return
	}
	_ = ws.SetReadDeadline(time.Time{})
	state := &voiceSocketState{client: ws, model: model, requestID: c.GetString(common.RequestIdKey), upstreamQuery: c.Request.URL.RawQuery, first: first, reservation: reservation, relay: relay}
	ctx := context.WithValue(c.Request.Context(), voiceSocketContextKey{}, state)
	req := c.Request.Clone(ctx)
	req.Method = http.MethodPost
	req.RemoteAddr = net.JoinHostPort(c.ClientIP(), "0")
	if req.URL.Path == "/v1/realtime" {
		q := req.URL.Query()
		q.Set("model", model)
		req.URL.RawQuery = q.Encode()
	}
	for _, h := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Content-Encoding", "Content-Length"} {
		req.Header.Del(h)
	}
	req.Header.Set("Content-Type", "application/json")
	b, _ := common.Marshal(map[string]string{"model": model})
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.ContentLength = int64(len(b))
	w := &responsesWSResponseWriter{header: make(http.Header)}
	voiceSessionEngine().ServeHTTP(w, req)
	if w.status >= 400 {
		// Never forward provider diagnostics or API keys.
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, http.StatusText(w.status)), time.Now().Add(time.Second))
	}
}

func relaySelectedVoiceSession(c *gin.Context) {
	state := c.Request.Context().Value(voiceSocketContextKey{}).(*voiceSocketState)
	c.Request.URL.RawQuery = state.upstreamQuery
	info := relaycommon.GenRelayInfoWs(c, state.client)
	info.InitChannelMeta(c)
	// A pinned channel does not bypass the token's model allowlist.
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		raw, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		names, _ := raw.(map[string]bool)
		if !middleware.TokenModelLimitAllows(names, state.model) {
			c.Status(http.StatusForbidden)
			return
		}
	}
	requestplugin.StartRealtime(c)
	if requestplugin.NewRealtime(c, info, nil, nil) != nil {
		// These two protocols have different event shapes; never skip a required hook.
		c.Status(http.StatusBadRequest)
		return
	}
	info.IsStream = true
	info.ForcePreConsume = true
	// Only the audited OpenAI voice wire protocol is supported here. Do not
	// silently ignore channel payload overrides or forward another model.
	if info.ChannelType != constant.ChannelTypeOpenAI || info.OriginModelName != state.model || len(info.ParamOverride) != 0 || helper.ModelMappedHelper(c, info, nil) != nil || info.UpstreamModelName != state.model {
		c.Status(http.StatusBadRequest)
		return
	}
	var err error
	info.PriceData, err = helper.ModelPriceHelper(c, info, 0, nil)
	if err != nil || info.TieredBillingSnapshot == nil {
		c.Status(http.StatusBadRequest)
		return
	}
	q, err := billingexpr.ComputeTieredQuota(info.TieredBillingSnapshot, state.reservation)
	if err != nil || q.Clamp != nil || q.ActualQuotaAfterGroup < 0 {
		c.Status(http.StatusBadRequest)
		return
	}
	if ae := service.PreConsumeBilling(c, q.ActualQuotaAfterGroup, info); ae != nil {
		c.Status(ae.StatusCode)
		return
	}
	var actual billingexpr.TokenParams
	var measured bool
	defer func() {
		if err := service.SettleVoiceDuration(c, info, actual, measured); err != nil {
			c.Status(http.StatusInternalServerError)
		}
	}()
	upstream, err := channel.DoWssRequest(&openai.Adaptor{}, c, info, nil)
	if err != nil {
		c.Status(http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	unregister := wsmanager.Register(info.ChannelId, wsmanager.KindRealtime, func(reason string) {
		deadline := time.Now().Add(time.Second)
		message := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason)
		_ = state.client.WriteControl(websocket.CloseMessage, message, deadline)
		_ = upstream.WriteControl(websocket.CloseMessage, message, deadline)
		_ = state.client.Close()
		_ = upstream.Close()
	})
	defer unregister()
	upstream.SetReadLimit(2 << 20)
	actual, measured = state.relay(state.client, upstream, state.model, state.first)
	if !measured {
		c.Status(http.StatusBadGateway)
	}
}

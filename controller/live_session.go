package controller

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

var errInvalidVoiceStart = errors.New("invalid Live session.start")

func LiveWebSocket(c *gin.Context) {
	if c.Request.URL.RawQuery != "" {
		c.Status(http.StatusBadRequest)
		return
	}
	// Reserve the active rate for a bounded session. Standby is cheaper. The
	// relay asks for a graceful close before the ceiling and never bills estimates.
	serveVoiceSocket(c, decodeLiveStart, billingexpr.TokenParams{ActiveSeconds: service.MaxVoiceDurationSeconds}, relayLiveSession)
}

func decodeLiveStart(b []byte) (string, []byte, error) {
	var event struct {
		Type    string                     `json:"type"`
		ID      string                     `json:"event_id,omitempty"`
		Session map[string]json.RawMessage `json:"session"`
	}
	if common.Unmarshal(b, &event) != nil || event.Type != "session.start" {
		return "", nil, errInvalidVoiceStart
	}
	var name string
	if common.Unmarshal(event.Session["model"], &name) != nil || (name != "gpt-live-1" && name != "gpt-live-1.1") {
		return "", nil, errInvalidVoiceStart
	}
	if d, ok := event.Session["delegation"]; ok {
		var mode struct {
			Type string `json:"type"`
		}
		if common.Unmarshal(d, &mode) != nil || mode.Type != "client" {
			return "", nil, errInvalidVoiceStart
		}
	}
	// Never open a separately billable Responses backend on the customer's behalf.
	event.Session["delegation"] = json.RawMessage(`{"type":"client"}`)
	first, err := common.Marshal(event)
	return name, first, err
}

type liveServerEvent struct {
	Type    string `json:"type"`
	Session struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	} `json:"session"`
	Usage *struct {
		Total   *float64 `json:"seconds"`
		Active  *float64 `json:"active_seconds"`
		Standby *float64 `json:"paused_seconds"`
	} `json:"usage"`
}

func (e liveServerEvent) finalUsage(sessionID, model string, paused bool) (billingexpr.TokenParams, bool) {
	var empty billingexpr.TokenParams
	if e.Type != "session.closed" || sessionID == "" || sessionID != e.Session.ID || model != e.Session.Model || e.Usage == nil || e.Usage.Total == nil {
		return empty, false
	}
	u := e.Usage
	t := *u.Total
	if !(t >= 0 && t <= service.MaxVoiceDurationSeconds) {
		return empty, false
	}
	if u.Active == nil && u.Standby == nil && !paused {
		// Primary WebSockets do not support standby; WebRTC/sideband must not use this inference.
		return billingexpr.TokenParams{ActiveSeconds: t}, true
	}
	if u.Active == nil || u.Standby == nil || !(*u.Active >= 0 && *u.Standby >= 0) || math.Abs(*u.Active+*u.Standby-t) > 1e-8 {
		return empty, false
	}
	return billingexpr.TokenParams{ActiveSeconds: *u.Active, StandbySeconds: *u.Standby}, true
}

// A single writer per socket, with no persistent state outside the call. A
// client disconnect requests upstream finalization but never manufactures usage.
func relayLiveSession(client, up *websocket.Conn, model string, first []byte) (billingexpr.TokenParams, bool) {
	var empty billingexpr.TokenParams
	send := func(ws *websocket.Conn, b []byte) error {
		_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return ws.WriteMessage(websocket.TextMessage, b)
	}
	if send(up, first) != nil {
		return empty, false
	}
	done := make(chan struct{})
	defer close(done)
	read := func(ws *websocket.Conn) <-chan []byte {
		ch := make(chan []byte)
		go func() {
			defer close(ch)
			for {
				typ, b, err := ws.ReadMessage()
				if err != nil || typ != websocket.TextMessage {
					return
				}
				select {
				case ch <- b:
				case <-done:
					return
				}
			}
		}()
		return ch
	}
	fromClient, fromUp := read(client), read(up)
	deadline := time.NewTimer((service.MaxVoiceDurationSeconds - 10) * time.Second)
	defer deadline.Stop()
	session := ""
	closing := false
	clientGone := false
	paused := false
	var latestSeconds float64
	closeUp := func() bool {
		fromClient = nil
		if closing {
			return true
		}
		closing = true
		deadline.Reset(10 * time.Second)
		return send(up, []byte(`{"type":"session.close"}`)) == nil
	}
	for {
		select {
		case <-deadline.C:
			if closing || !closeUp() {
				return empty, false
			}
		case b, open := <-fromClient:
			if !open {
				clientGone = true
				if !closeUp() {
					return empty, false
				}
				continue
			}
			var env map[string]json.RawMessage
			var typ string
			if common.Unmarshal(b, &env) != nil || common.Unmarshal(env["type"], &typ) != nil {
				if !closeUp() {
					return empty, false
				}
				continue
			}
			switch typ {
			case "session.close":
				if !closeUp() {
					return empty, false
				}
			case "session.input_audio.append", "session.input_audio.mute", "session.input_audio.unmute", "session.instructions.append", "session.thinking.append", "session.commentary.append":
				if session == "" || closing {
					if !closeUp() {
						return empty, false
					}
					continue
				}
				// Canonical JSON prevents an ambiguous duplicate type from reaching the upstream.
				buf, err := common.Marshal(env)
				if err != nil || send(up, buf) != nil {
					return empty, false
				}
			default:
				// No second start, nested Responses backend, or unmetered session reconfiguration.
				if !closeUp() {
					return empty, false
				}
			}
		case b, open := <-fromUp:
			if !open {
				return empty, false
			}
			var event liveServerEvent
			if common.Unmarshal(b, &event) != nil {
				return empty, false
			}
			switch event.Type {
			case "session.started":
				if session != "" || event.Session.ID == "" || event.Session.Model != model {
					return empty, false
				}
				session = event.Session.ID
			case "session.usage.updated":
				if event.Usage != nil && event.Usage.Total != nil {
					v := *event.Usage.Total
					if v < latestSeconds || v > service.MaxVoiceDurationSeconds {
						return empty, false
					}
					latestSeconds = v
				}
			case "session.paused":
				paused = true
			}
			if !clientGone && send(client, b) != nil {
				clientGone = true
				if event.Type != "session.closed" && !closeUp() {
					return empty, false
				}
			}
			if event.Type == "session.closed" {
				if event.Usage != nil && event.Usage.Total != nil && *event.Usage.Total < latestSeconds {
					return empty, false
				}
				return event.finalUsage(session, model, paused)
			}
		}
	}
}

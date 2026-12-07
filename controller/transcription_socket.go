package controller

import (
	"encoding/base64"
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// A bounded 24 kHz mono PCM input session. Locally counted bytes enforce the
// admission limit only. They must never become billable seconds.
const (
	transcriptionSessionSeconds = 3600
	transcriptionPCMRate        = 24000
	transcriptionEventLimit     = 4 << 20
	transcriptionSegmentLimit   = 16384
)

func TranscriptionWebSocket(c *gin.Context) {
	if q := c.Request.URL.Query(); len(q) != 1 || len(q["intent"]) != 1 || q.Get("intent") != "transcription" {
		c.AbortWithStatusJSON(400, gin.H{"error": gin.H{"message": "Expected only intent=transcription"}})
		return
	}
	serveVoiceSocket(c, transcriptionSocketStart, billingexpr.TokenParams{DurationSeconds: transcriptionSessionSeconds}, relayTranscriptionSocket)
}

func transcriptionSocketStart(data []byte) (string, []byte, error) {
	var e map[string]any
	invalid := errors.New("expected a transcription session.update with a supported model and 24 kHz mono PCM")
	if common.Unmarshal(data, &e) != nil || e["type"] != "session.update" {
		return "", nil, invalid
	}
	session, _ := e["session"].(map[string]any)
	audio, _ := session["audio"].(map[string]any)
	input, _ := audio["input"].(map[string]any)
	transcription, _ := input["transcription"].(map[string]any)
	model, _ := transcription["model"].(string)
	if session["type"] != "transcription" || len(session) != 2 || len(audio) != 1 || (model != "gpt-live-transcribe" && model != "gpt-realtime-whisper") {
		return "", nil, invalid
	}
	if f, exists := input["format"]; exists {
		format, ok := f.(map[string]any)
		if !ok || len(format) != 2 || format["type"] != "audio/pcm" || format["rate"] != float64(transcriptionPCMRate) {
			return "", nil, invalid
		}
	}
	for k := range input {
		switch k {
		case "format", "transcription", "turn_detection", "noise_reduction":
		default:
			return "", nil, invalid
		}
	}
	input["format"] = map[string]any{"type": "audio/pcm", "rate": transcriptionPCMRate}
	msg := map[string]any{"type": "session.update", "session": session}
	if id, ok := e["event_id"].(string); ok {
		msg["event_id"] = id
	}
	normalized, err := common.Marshal(msg)
	return model, normalized, err
}

type transcriptionSegment struct {
	id    string
	index int
}
type transcriptionSocketMeter struct {
	model    string
	ready    bool
	seconds  float64
	segments map[transcriptionSegment]float64
}

func (m *transcriptionSocketMeter) observe(data []byte) error {
	var e struct {
		Type    string `json:"type"`
		Session struct {
			Type  string `json:"type"`
			Audio struct {
				Input struct {
					Transcription struct {
						Model string `json:"model"`
					} `json:"transcription"`
				} `json:"input"`
			} `json:"audio"`
		} `json:"session"`
		ItemID       string `json:"item_id"`
		ContentIndex *int   `json:"content_index"`
		Usage        struct {
			Type    string   `json:"type"`
			Seconds *float64 `json:"seconds"`
		} `json:"usage"`
	}
	if err := common.Unmarshal(data, &e); err != nil {
		return err
	}
	switch e.Type {
	case "session.updated":
		if e.Session.Type != "transcription" || e.Session.Audio.Input.Transcription.Model != m.model {
			return errors.New("transcription model acknowledgement mismatch")
		}
		m.ready = true
	case "conversation.item.input_audio_transcription.completed":
		if !m.ready || e.ItemID == "" || len(e.ItemID) > 512 || e.ContentIndex == nil || *e.ContentIndex < 0 || e.Usage.Type != "duration" || e.Usage.Seconds == nil {
			return nil
		}
		seconds := *e.Usage.Seconds
		if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 || seconds > transcriptionSessionSeconds {
			return nil
		}
		key := transcriptionSegment{e.ItemID, *e.ContentIndex}
		if old, ok := m.segments[key]; ok {
			if old >= 0 && old != seconds {
				m.seconds = max(0, m.seconds-old)
				m.segments[key] = -1
			}
			return nil
		}
		if len(m.segments) >= transcriptionSegmentLimit || m.seconds+seconds > transcriptionSessionSeconds {
			return errors.New("transcription usage exceeds session limit")
		}
		if m.segments == nil {
			m.segments = make(map[transcriptionSegment]float64)
		}
		m.segments[key] = seconds
		m.seconds += seconds
	}
	return nil
}

func relayTranscriptionSocket(client, up *websocket.Conn, model string, first []byte) (billingexpr.TokenParams, bool) {
	meter := transcriptionSocketMeter{model: model}
	client.SetReadLimit(transcriptionEventLimit)
	up.SetReadLimit(transcriptionEventLimit)
	if err := up.WriteMessage(websocket.TextMessage, first); err != nil {
		return billingexpr.TokenParams{}, false
	}
	// Never forward client completion events or a session update selecting another model.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer up.Close()
		var forwarded int64
		for {
			kind, data, err := client.ReadMessage()
			if err != nil || kind != websocket.TextMessage {
				return
			}
			var e struct {
				Type    string `json:"type"`
				Audio   string `json:"audio,omitempty"`
				EventID string `json:"event_id,omitempty"`
			}
			if common.Unmarshal(data, &e) != nil {
				return
			}
			switch e.Type {
			case "session.update":
				modelNext, normalized, err := transcriptionSocketStart(data)
				if err != nil || modelNext != model {
					return
				}
				data = normalized
			case "input_audio_buffer.append":
				pcm, err := base64.StdEncoding.DecodeString(e.Audio)
				if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
					return
				}
				forwarded += int64(len(pcm))
				if forwarded > transcriptionPCMRate*2*transcriptionSessionSeconds {
					return
				}
				data, err = common.Marshal(e)
				if err != nil {
					return
				}
			case "input_audio_buffer.commit", "input_audio_buffer.clear":
				e.Audio = ""
				data, err = common.Marshal(e)
				if err != nil {
					return
				}
			default:
				return
			}
			_ = up.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if up.WriteMessage(websocket.TextMessage, data) != nil {
				return
			}
		}
	}()
	cutoff := time.Now().Add(time.Hour)
	for {
		_ = up.SetReadDeadline(cutoff)
		kind, data, err := up.ReadMessage()
		if err != nil || kind != websocket.TextMessage {
			break
		}
		if err = meter.observe(data); err != nil {
			break
		}
		_ = client.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err = client.WriteMessage(websocket.TextMessage, data); err != nil {
			break
		}
	}
	_ = client.Close()
	_ = up.Close()
	<-done
	return billingexpr.TokenParams{DurationSeconds: meter.seconds}, meter.seconds > 0
}

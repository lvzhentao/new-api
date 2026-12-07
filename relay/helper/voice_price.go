package helper

import (
	"errors"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// The same upstream model on a different API must not reach an estimator for ordinary text.
func voiceMeter(name string) string {
	switch name {
	case "gpt-live-1", "gpt-live-1.1":
		return "live"
	case "gpt-transcribe":
		return "file"
	case "gpt-live-transcribe", "gpt-realtime-whisper":
		return "transcription"
	case "gpt-realtime-translate":
		return "unsupported"
	}
	if service.IsMeteredRealtimeModel(name) {
		return "realtime"
	}
	return ""
}

func validateVoicePricing(c *gin.Context, info *relaycommon.RelayInfo, meter string, vars map[string]bool) error {
	if meter == "" {
		if vars["ai_cr"] || vars["duration_seconds"] || vars["active_seconds"] || vars["standby_seconds"] {
			return errors.New("voice usage requires a metered voice model")
		}
		return nil
	}
	if c.Request == nil || c.Request.URL == nil {
		return errors.New("missing voice endpoint")
	}
	if _, pinned := c.Get(jsplugin.ContextKeyRelayEndpoint); pinned {
		return errors.New("task plugins cannot supply native voice usage")
	}
	path := c.Request.URL.Path
	ws := info.RelayFormat == types.RelayFormatOpenAIRealtime
	ok := false
	switch meter {
	case "realtime":
		ok = ws && path == "/v1/realtime" && c.Query("intent") == "" && vars["ai_cr"] && vars["ai"] && vars["ao"] && vars["cr"] && vars["img_cr"] && vars["img"] && vars["p"] && vars["c"]
	case "live":
		ok = ws && path == "/v1/live/sessions" && vars["active_seconds"] && vars["standby_seconds"]
	case "file":
		ok = info.RelayFormat == types.RelayFormatOpenAIAudio && path == "/v1/audio/transcriptions" && vars["duration_seconds"]
	case "transcription":
		ok = ws && path == "/v1/realtime" && c.Query("intent") == "transcription" && vars["duration_seconds"]
	}
	if !ok {
		return errors.New("voice model requires its native metered endpoint and modality-specific pricing")
	}
	return nil
}

func voiceReservation(meter string, promptTokens int) billingexpr.TokenParams {
	// Reserve the bounded exposure. Settlement uses only the upstream units, never this ceiling.
	const reservationSeconds = service.MaxVoiceDurationSeconds
	params := billingexpr.TokenParams{P: float64(promptTokens), Len: float64(promptTokens)}
	switch meter {
	case "file", "transcription":
		params.DurationSeconds = reservationSeconds
	case "live":
		params.ActiveSeconds = reservationSeconds
	}
	return params
}

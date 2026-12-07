package openai

import (
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveStreamChoicesDedupesFunctionCallNames(t *testing.T) {
	info := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
	seen := make(map[string]struct{})
	var names []string

	chunks := []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"get_time","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]}}]}`,
	}
	for _, chunk := range chunks {
		observeStreamChoices(info, chunk, seen, &names)
	}

	require.Len(t, names, 2)
	assert.Equal(t, []string{"get_weather", "get_time"}, names)
	assert.Empty(t, info.StreamStatus.ResponseOutcome(), "tool call deltas carry no finish reason")

	observeStreamChoices(info, `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, seen, &names)
	assert.Equal(t, "completed", info.StreamStatus.ResponseOutcome())
	assert.False(t, info.PerformanceBusinessRejection)

	filtered := &relaycommon.RelayInfo{StreamStatus: relaycommon.NewStreamStatus()}
	observeStreamChoices(filtered, `{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`, map[string]struct{}{}, &names)
	assert.True(t, filtered.PerformanceBusinessRejection)
}

func TestGeminiChatChunksCountOnlyOutput(t *testing.T) {
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeGemini}
	var text strings.Builder
	var tools int
	for _, chunk := range []string{
		`{"choices":[{"delta":{"role":"assistant"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"think","content":"answer"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"lookup","arguments":"{}"}}]}}]}`,
	} {
		require.NoError(t, processTokenData(info, chunk, &text, &tools))
	}
	assert.Equal(t, "answerthinklookup{}", text.String())
	assert.Equal(t, 1, tools)
}

func TestRealtimeModelConfigurationStaysWithinFrozenPrice(t *testing.T) {
	const model = "gpt-realtime"
	for _, tc := range []struct {
		name, kind, frame string
		upstream, blocked bool
	}{
		{"GA input transcription", "session.update", `{"session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe"}}}}}`, false, true},
		{"legacy input transcription", "session.update", `{"session":{"input_audio_transcription":{"model":"whisper-1"}}}`, false, true},
		{"hosted prompt", "response.create", `{"response":{"prompt":{"id":"pmpt_x"}}}`, false, true},
		{"alternate session type", "session.update", `{"session":{"type":"transcription"}}`, false, true},
		{"nested model change", "response.create", `{"response":{"model":"gpt-realtime-2.1-mini"}}`, false, true},
		{"disable input transcription", "session.update", `{"session":{"type":"realtime","audio":{"input":{"transcription":null}}}}`, false, false},
		{"upstream returned different model", "response.done", `{"response":{"model":"gpt-realtime-2.1"}}`, true, true},
		{"upstream returned unknown snapshot", "session.created", `{"session":{"model":"gpt-realtime-2099-01-01"}}`, true, true},
		{"upstream returned verified snapshot", "session.updated", `{"session":{"type":"realtime","model":"gpt-realtime-2025-08-28"}}`, true, false},
		{"unannotated standard done", "response.done", `{"response":{"status":"completed"}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyRealtimeModelConfig(tc.kind, []byte(tc.frame), model, true, tc.upstream)
			if tc.blocked {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

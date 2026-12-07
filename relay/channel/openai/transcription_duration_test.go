package openai

import (
	"bytes"
	"github.com/QuantumNous/new-api/constant"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestTranscriptionDurationRequiresFinalUpstreamUsage(t *testing.T) {
	for _, tc := range []struct {
		name, kind, body, format string
		want                     float64
	}{
		{"duration", "application/json", `{"text":"hello","usage":{"type":"duration","seconds":1.25}}`, "json", 1.25},
		{"top level duration", "application/json", `{"text":"hello","duration":30}`, "json", -1},
		{"wrong usage kind", "application/json", `{"text":"hello","usage":{"type":"tokens","seconds":30}}`, "json", -1},
		{"ambiguous", "application/json", `{"text":"hello","usage":{"type":"duration","seconds":"30"}}`, "json", -1},
		{"negative", "application/json", `{"text":"hello","usage":{"type":"duration","seconds":-1}}`, "json", -1},
		{"too large", "application/json", `{"text":"hello","usage":{"type":"duration","seconds":8640000}}`, "json", -1},
		{"not json representation", "text/plain", `{"text":"hello","usage":{"type":"duration","seconds":30}}`, "text", -1},
		{"wrong format despite mime", "application/json", `{"text":"hello","usage":{"type":"duration","seconds":30}}`, "text", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			r := httptest.NewRecorder()
			r.Header().Set("Content-Type", tc.kind)
			r.WriteHeader(http.StatusOK)
			_, _ = r.WriteString(tc.body)
			info := &relaycommon.RelayInfo{OriginModelName: "gpt-transcribe"}
			info.SetEstimatePromptTokens(99)
			err, u := OpenaiSTTHandler(ctx, r.Result(), info, tc.format)
			require.Nil(t, err)
			require.Zero(t, u.TotalTokens)
			require.Equal(t, tc.body, rec.Body.String())
			if tc.want < 0 {
				require.Nil(t, info.UpstreamTranscriptionSeconds)
			} else {
				require.NotNil(t, info.UpstreamTranscriptionSeconds)
				require.Equal(t, tc.want, *info.UpstreamTranscriptionSeconds)
			}
		})
	}

}

func TestStrictTranscriptionDurationStream(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 3
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, tc := range []struct {
		name, events string
		want         bool
	}{
		{"final", "data: " + `{"type":"transcript.text.delta","delta":"he","usage":{"type":"duration","seconds":999}}` + "\n\n" + "data: " + `{"type":"transcript.text.done","text":"hello","usage":{"type":"duration","seconds":0.75}}` + "\n\n", true},
		{"disconnect without done", "data: " + `{"type":"transcript.text.delta","delta":"he","usage":{"type":"duration","seconds":999}}` + "\n\n", false},
		{"done without usage", "data: " + `{"type":"transcript.text.done","text":"hello"}` + "\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			r := httptest.NewRecorder()
			r.Header().Set("Content-Type", "text/event-stream")
			r.WriteHeader(200)
			_, _ = r.WriteString(tc.events)
			info := &relaycommon.RelayInfo{OriginModelName: "gpt-transcribe", ChannelMeta: &relaycommon.ChannelMeta{}, DisablePing: true}
			e, _ := OpenaiSTTHandler(c, r.Result(), info, "json")
			require.Nil(t, e)
			if tc.want {
				require.NotNil(t, info.UpstreamTranscriptionSeconds)
				require.Equal(t, .75, *info.UpstreamTranscriptionSeconds)
			} else {
				require.Nil(t, info.UpstreamTranscriptionSeconds)
			}
		})
	}
}

func TestStrictTranscriptionRefusesUnmeteredOutputFormats(t *testing.T) {
	for _, formats := range [][]string{nil, {"json"}, {"text"}, {"json", "text"}} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "test.wav")
		require.NoError(t, err)
		_, err = part.Write([]byte("sample"))
		require.NoError(t, err)
		for _, v := range formats {
			require.NoError(t, writer.WriteField("response_format", v))
		}
		require.NoError(t, writer.Close())
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", &body)
		c.Request.Header.Set("Content-Type", writer.FormDataContentType())
		info := &relaycommon.RelayInfo{OriginModelName: "gpt-transcribe", RelayMode: relayconstant.RelayModeAudioTranscription}
		_, err = (&Adaptor{}).ConvertAudioRequest(c, info, dto.AudioRequest{Model: "gpt-transcribe", ResponseFormat: "json"})
		if len(formats) == 0 || len(formats) == 1 && formats[0] == "json" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "requires JSON transcription output")
		}
	}
}

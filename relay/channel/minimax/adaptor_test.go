package minimax

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gin-gonic/gin"
)

func TestGetRequestURLForImageGeneration(t *testing.T) {
	t.Parallel()

	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl: "https://api.minimax.chat",
		},
	}

	got, err := GetRequestURL(info)
	if err != nil {
		t.Fatalf("GetRequestURL returned error: %v", err)
	}

	want := "https://api.minimax.chat/v1/image_generation"
	if got != want {
		t.Fatalf("GetRequestURL() = %q, want %q", got, want)
	}
}

func TestConvertImageRequest(t *testing.T) {
	t.Parallel()

	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeImagesGenerations,
		OriginModelName: "image-01",
	}
	request := dto.ImageRequest{
		Model:          "image-01",
		Prompt:         "a red fox in snowfall",
		Size:           "1536x1024",
		ResponseFormat: "url",
		N:              uintPtr(2),
	}

	got, err := adaptor.ConvertImageRequest(gin.CreateTestContextOnly(httptest.NewRecorder(), gin.New()), info, request)
	if err != nil {
		t.Fatalf("ConvertImageRequest returned error: %v", err)
	}

	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("json.Unmarshal returned error: %v", err)
	}

	if payload["model"] != "image-01" {
		t.Fatalf("model = %#v, want %q", payload["model"], "image-01")
	}
	if payload["prompt"] != request.Prompt {
		t.Fatalf("prompt = %#v, want %q", payload["prompt"], request.Prompt)
	}
	if payload["n"] != float64(2) {
		t.Fatalf("n = %#v, want 2", payload["n"])
	}
	if payload["aspect_ratio"] != "3:2" {
		t.Fatalf("aspect_ratio = %#v, want %q", payload["aspect_ratio"], "3:2")
	}
	if payload["response_format"] != "url" {
		t.Fatalf("response_format = %#v, want %q", payload["response_format"], "url")
	}
}

func TestDoResponseForImageGeneration(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		StartTime: time.Unix(1700000000, 0),
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       httptest.NewRecorder().Result().Body,
	}
	resp.Body = ioNopCloser(`{"data":{"image_urls":["https://example.com/minimax.png"]}}`)

	adaptor := &Adaptor{}
	usage, err := adaptor.DoResponse(c, resp, info)
	if err != nil {
		t.Fatalf("DoResponse returned error: %v", err)
	}
	if usage == nil {
		t.Fatalf("DoResponse returned nil usage")
	}

	body := recorder.Body.String()
	if !strings.Contains(body, `"url":"https://example.com/minimax.png"`) {
		t.Fatalf("response body = %s, want OpenAI image response with image URL", body)
	}
	if strings.Contains(body, `"image_urls"`) {
		t.Fatalf("response body = %s, should not expose raw MiniMax image_urls payload", body)
	}
}

type nopReadCloser struct {
	*strings.Reader
}

func (n nopReadCloser) Close() error {
	return nil
}

func ioNopCloser(body string) nopReadCloser {
	return nopReadCloser{Reader: strings.NewReader(body)}
}

func uintPtr(v uint) *uint {
	return &v
}

func TestMiniMaxChatResponse(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	var logs strings.Builder
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	t.Cleanup(func() { gin.DefaultErrorWriter = oldWriter })

	const failure = `{"base_resp":{"status_code":1004,"status_msg":"token is unusable: secret-from-upstream"}}`
	const stringError = `{"error":"secret-from-upstream","choices":[{"delta":{"content":"bad"}}]}`
	const usageOnly = `{"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	const role = `{"choices":[{"delta":{"role":"assistant"}}]}`
	const stop = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
	const filtered = `{"choices":[{"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":6,"total_tokens":6}}`
	const refusal = `{"choices":[{"delta":{"refusal":"cannot comply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	const text = `{"choices":[{"delta":{"content":"hello"}}]}`
	const reason = `{"choices":[{"delta":{"reasoning_content":"think"}}]}`
	const tool = `{"choices":[{"delta":{"tool_calls":[{"id":"call1","function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	const malformed = `{"private":"secret-from-upstream",`
	const total = `,"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	for _, tc := range []struct {
		name      string
		body      string
		frames    []string
		wantErr   string
		committed bool
		omitUsage bool
		want      []string
	}{
		{name: "HTTP 200 vendor failure", body: failure, wantErr: "1004"},
		{name: "string error with choices", body: stringError, wantErr: "upstream"},
		{name: "stream request with JSON failure", body: failure, frames: []string{}, wantErr: "1004"},
		{name: "HTTP 200 missing choices", body: usageOnly, wantErr: "choices"},
		{name: "HTTP 200 empty object choice", body: `{"choices":[{}]` + total, wantErr: "choices"},
		{name: "HTTP 200 empty stop", body: `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]` + total, wantErr: "choices"},
		{name: "HTTP 200 empty tool calls", body: `{"choices":[{"message":{"tool_calls":[{}]},"finish_reason":"tool_calls"}]` + total, wantErr: "choices"},
		{name: "HTTP 200 second choice with reasoning", body: `{"choices":[{},{"message":{"reasoning_content":"think"}}]` + total, want: []string{"think"}},
		{name: "HTTP 200 tool call", body: `{"choices":[{"message":{"tool_calls":[{"id":"call1","type":"function","function":{"name":"weather","arguments":"{}"}}]}}]` + total, want: []string{"weather"}},
		{name: "HTTP 200 filter", body: strings.Replace(filtered, "delta", "message", 1), want: []string{"content_filter"}},
		{name: "HTTP 200 refusal", body: strings.Replace(refusal, "delta", "message", 1), want: []string{"cannot comply"}},
		{name: "HTTP 200 success", body: `{"base_resp":{"status_code":0},"choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, want: []string{"hello"}},
		{name: "usage only then done", frames: []string{usageOnly, usageOnly}, wantErr: "choices"},
		{name: "done only", frames: []string{}, wantErr: "choices"},
		{name: "empty stop after role and before usage", frames: []string{role, stop, usageOnly}, wantErr: "choices"},
		{name: "filter is a valid terminal choice", frames: []string{filtered}, omitUsage: true, want: []string{"content_filter", "[DONE]"}},
		{name: "explicit refusal is a valid choice", frames: []string{refusal}, omitUsage: true, want: []string{"cannot comply", "[DONE]"}},
		{name: "role and usage are not output", frames: []string{role, role, usageOnly}, wantErr: "choices"},
		{name: "vendor failure before output", frames: []string{role, failure}, wantErr: "1004"},
		{name: "failure before buffered output was written", frames: []string{text, failure}, wantErr: "1004"},
		{name: "malformed frame before buffered output was written", frames: []string{text, malformed}, wantErr: "invalid"},
		{name: "malformed frame after output", frames: []string{text, text, malformed}, wantErr: "invalid", committed: true, want: []string{"hello"}},
		{name: "invalid typed frame after output", frames: []string{text, text, `{"created":"secret-from-upstream"}`}, wantErr: "invalid", committed: true, want: []string{"hello"}},
		{name: "stream string error with choices", frames: []string{role, stringError}, wantErr: "upstream"},
		{name: "vendor failure after output", frames: []string{text, text, failure}, wantErr: "1004", committed: true, want: []string{"hello"}},
		{name: "reasoning tools and final usage", frames: []string{role, reason, tool, usageOnly}, want: []string{role, reason, tool, usageOnly, "[DONE]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			stream := tc.frames != nil
			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "MiniMax-M4", Stream: &stream}, nil)
			require.NoError(t, err)
			info.ChannelMeta = &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeMiniMax, UpstreamModelName: "MiniMax-M4"}
			info.ShouldIncludeUsage = !tc.omitUsage
			body := tc.body
			contentType := "application/json"
			if stream && body == "" {
				contentType = "text/event-stream"
				for _, frame := range tc.frames {
					body += "data: " + frame + "\n\n"
				}
				body += "data: [DONE]\n\n"
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: ioNopCloser(body)}
			usage, apiErr := (&Adaptor{}).DoResponse(c, resp, info)
			if tc.wantErr != "" {
				require.NotNil(t, apiErr)
				assert.Nil(t, usage)
				assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				assert.Contains(t, apiErr.Error(), tc.wantErr)
				assert.NotContains(t, apiErr.Error(), "secret-from-upstream")
				assert.NotContains(t, recorder.Body.String(), "secret-from-upstream")
				assert.Equal(t, tc.committed, c.Writer.Written())
				assert.Equal(t, !tc.committed, service.ShouldRetryRelayError(c, apiErr, 1))
				assert.NotContains(t, recorder.Body.String(), "[DONE]")
			} else {
				require.Nil(t, apiErr)
				require.IsType(t, (*dto.Usage)(nil), usage)
				assert.Equal(t, 6, usage.(*dto.Usage).TotalTokens)
				if tc.omitUsage {
					assert.NotContains(t, recorder.Body.String(), `"usage"`)
				}
			}
			for _, part := range tc.want {
				assert.Contains(t, recorder.Body.String(), part)
			}
		})
	}
	assert.NotContains(t, logs.String(), "secret-from-upstream")
}

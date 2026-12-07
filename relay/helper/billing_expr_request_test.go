package helper

import (
	"bytes"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveIncomingBillingExprRequestInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"service_tier":"fast"}`)
	for _, tc := range []struct {
		name      string
		frozen    *billingexpr.RequestInput
		readsBody bool
		wantBody  []byte
	}{
		{name: "param expression reads the body", readsBody: true, wantBody: body},
		{name: "expression without param leaves the body unread"},
		{name: "later param expression reads a body the snapshot skipped", frozen: &billingexpr.RequestInput{}, readsBody: true, wantBody: body},
		{name: "frozen body is kept", frozen: &billingexpr.RequestInput{Body: []byte(`{"service_tier":"flex"}`)}, readsBody: true, wantBody: []byte(`{"service_tier":"flex"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(ctx) })
			info := &relaycommon.RelayInfo{
				RequestHeaders:      map[string]string{"Content-Type": "application/json"},
				BillingRequestInput: tc.frozen,
			}

			input, err := ResolveIncomingBillingExprRequestInput(ctx, info, tc.readsBody)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBody, input.Body)
			assert.Equal(t, "application/json", input.Headers["Content-Type"])
		})
	}
}

func TestBuildBillingExprRequestInputFromRequest(t *testing.T) {
	request := &dto.GeneralOpenAIRequest{
		Model:  "gemini-3.1-pro-preview",
		Stream: lo.ToPtr(true),
		Messages: []dto.Message{
			{
				Role:    "user",
				Content: "hi",
			},
		},
		MaxTokens: lo.ToPtr(uint(3000)),
	}

	input, err := BuildBillingExprRequestInputFromRequest(request, map[string]string{
		"Content-Type": "application/json",
		"X-Test":       "1",
	})
	require.NoError(t, err)
	require.Equal(t, "application/json", input.Headers["Content-Type"])
	require.Equal(t, "1", input.Headers["X-Test"])
	require.True(t, ojson.GetBytes(input.Body, "stream").Bool())
	require.Equal(t, "user", ojson.GetBytes(input.Body, "messages.0.role").String())
	require.Equal(t, float64(3000), ojson.GetBytes(input.Body, "max_tokens").Float())
}

func TestSpeechInputMeter(t *testing.T) {
	// Mono 16-bit PCM at 8 kHz; 10,000 frames are exactly 1.25 seconds.
	header, err := hex.DecodeString("52494646444e000057415645666d74201000000001000100401f0000803e00000200100064617461204e0000")
	require.NoError(t, err)
	wave := append(header, make([]byte, 20000)...)
	seconds, err := PCMAudioSeconds(bytes.NewReader(wave), int64(len(wave)))
	require.NoError(t, err)
	assert.Equal(t, 1.25, seconds)
	for _, bad := range [][]byte{wave[:20], wave[:len(wave)-2], append(append([]byte(nil), wave...), 1)} {
		_, err = PCMAudioSeconds(bytes.NewReader(bad), int64(len(bad)))
		require.Error(t, err)
	}
	for _, tc := range []struct {
		v    billingexpr.RequestInput
		expr string
		want float64
	}{
		{billingexpr.RequestInput{InputAudioSeconds: seconds}, "input_audio_seconds * 220", 275},
		{billingexpr.RequestInput{InputUTF8Bytes: len("中A🙂")}, "input_utf8_bytes * 50", 400},
	} {
		got, _, err := billingexpr.RunExprWithRequest(tc.expr, billingexpr.TokenParams{P: 999}, tc.v)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
		_, _, err = billingexpr.RunExpr(tc.expr, billingexpr.TokenParams{P: 999})
		require.Error(t, err)
	}
}

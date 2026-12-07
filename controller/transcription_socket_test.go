package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTranscriptionSocketModelPinned(t *testing.T) {
	data := []byte(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-live-transcribe"}}}}}`)
	model, first, err := transcriptionSocketStart(data)
	require.NoError(t, err)
	assert.Equal(t, "gpt-live-transcribe", model)
	assert.Contains(t, string(first), "24000")
	for _, bad := range []string{
		`{"type":"session.update","session":{"type":"realtime","audio":{"input":{"transcription":{"model":"gpt-live-transcribe"}}}}}`,
		`{"type":"session.update","session":{"type":"transcription","model":"gpt-live-1","audio":{"input":{"transcription":{"model":"gpt-live-transcribe"}}}}}`,
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcmu"},"transcription":{"model":"gpt-live-transcribe"}}}}}`,
	} {
		_, _, err = transcriptionSocketStart([]byte(bad))
		require.Error(t, err)
	}
}

func TestTranscriptionSocketSecondsFromUpstreamCompletedOnly(t *testing.T) {
	m := transcriptionSocketMeter{model: "gpt-live-transcribe"}
	done := []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"item","content_index":0,"usage":{"type":"duration","seconds":1.375}}`)
	require.NoError(t, m.observe(done))
	assert.Zero(t, m.seconds, "not yet confirmed by upstream")
	require.NoError(t, m.observe([]byte(`{"type":"session.updated","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-live-transcribe"}}}}}`)))
	for _, bad := range []string{
		`{"type":"conversation.item.input_audio_transcription.completed","item_id":"unused","content_index":2,"usage":{"type":"duration","seconds":-2}}`,
		`{"type":"conversation.item.input_audio_transcription.completed","item_id":"unused","usage":{"type":"duration","seconds":4}}`,
		`{"type":"conversation.item.input_audio_transcription.completed","item_id":"unused","content_index":0,"usage":{"type":"tokens","seconds":4}}`,
		`{"type":"conversation.item.input_audio_transcription.delta","item_id":"unused","content_index":0,"usage":{"type":"duration","seconds":4}}`,
	} {
		require.NoError(t, m.observe([]byte(bad)))
	}
	require.NoError(t, m.observe(done))
	require.NoError(t, m.observe(done))
	assert.Equal(t, 1.375, m.seconds)
	require.NoError(t, m.observe([]byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"item","content_index":0,"usage":{"type":"duration","seconds":9.1}}`)))
	assert.Zero(t, m.seconds, "contradictory upstream units are not charged")
	require.NoError(t, m.observe(done))
	assert.Zero(t, m.seconds, "poisoned unit must stay excluded")
}

func TestTranscriptionSocketGatewayBilling(t *testing.T) {
	for _, tc := range []struct {
		name, model, input string
		quota              int
	}{
		{"verified duplicates", "gpt-live-transcribe", `"usage":{"type":"duration","seconds":1.5}`, 213},
		{"verified whisper", "gpt-realtime-whisper", `"usage":{"type":"duration","seconds":6}`, 850},
		{"missing duration", "gpt-realtime-whisper", `"transcript":"hi"`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			require.NoError(t, i18n.Init())
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			previousBatch, previousLogs, previousQuota := common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit
			common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = false, true, 500000
			saved := map[string]string{}
			require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error {
				switch k {
				case "billing_setting.billing_expr", "billing_setting.billing_mode", "group_ratio_setting.group_ratio":
					saved[k] = v
				}
				return nil
			}))
			t.Cleanup(func() {
				common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = previousBatch, previousLogs, previousQuota
				require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
			})
			expr, _ := common.Marshal(map[string]string{tc.model: `tier("standard", duration_seconds * (17000.0 / 60))`})
			mode, _ := common.Marshal(map[string]string{tc.model: "tiered_expr"})
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_expr": string(expr), "billing_setting.billing_mode": string(mode), "group_ratio_setting.group_ratio": `{"default":1}`}))
			const initial = 1000000
			require.NoError(t, model.DB.Model(user).Updates(map[string]any{"quota": initial, "setting": `{"billing_preference":"wallet_only"}`}).Error)
			require.NoError(t, model.DB.Model(token).Updates(map[string]any{"remain_quota": initial, "model_limits_enabled": true, "model_limits": tc.model}).Error)
			start := fmt.Sprintf(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"%s"}}}}}`, tc.model)
			u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1/realtime?intent=transcription", r.URL.RequestURI())
				assert.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
				ws, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if !assert.NoError(t, e) {
					return
				}
				defer ws.Close()
				_, _, e = ws.ReadMessage()
				if !assert.NoError(t, e) {
					return
				}
				for _, msg := range []string{strings.Replace(start, "session.update", "session.updated", 1),
					`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","content_index":0,` + tc.input + "}",
					`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","content_index":0,` + tc.input + "}"} {
					if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(msg))) {
						return
					}
				}
			}))
			defer u.Close()
			ch := &model.Channel{Type: constant.ChannelTypeOpenAI, Name: "transcription-fixture", Key: "fixture", Status: common.ChannelStatusEnabled, Models: tc.model, Group: "default", BaseURL: &u.URL}
			require.NoError(t, model.DB.Create(ch).Error)
			require.NoError(t, model.DB.Create(&model.Ability{ChannelId: ch.Id, Model: tc.model, Group: "default", Enabled: true}).Error)
			g := gin.New()
			done := make(chan struct{})
			g.GET("/v1/realtime", middleware.TokenAuth(), func(c *gin.Context) { defer close(done); TranscriptionWebSocket(c) })
			gateway := httptest.NewServer(g)
			defer gateway.Close()
			ws, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime?intent=transcription", http.Header{"Authorization": []string{"Bearer sk-" + token.Key}})
			require.NoError(t, e)
			defer ws.Close()
			require.NoError(t, ws.SetReadDeadline(time.Now().Add(4*time.Second)))
			require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(start)))
			for range 3 {
				_, _, e = ws.ReadMessage()
				require.NoError(t, e)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("session settlement did not complete")
			}
			var log model.Log
			require.NoError(t, model.LOG_DB.Where("token_id=? AND type=?", token.Id, model.LogTypeConsume).Take(&log).Error)
			assert.Equal(t, tc.quota, log.Quota)
			assert.Equal(t, tc.model, log.ModelName)
			require.NoError(t, model.DB.First(user, user.Id).Error)
			assert.Equal(t, initial-tc.quota, user.Quota)
			require.NoError(t, model.DB.First(token, token.Id).Error)
			assert.Equal(t, initial-tc.quota, token.RemainQuota)
		})
	}
}

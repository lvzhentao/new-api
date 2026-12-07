package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLivePrimarySocketSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        int
	}{
		{"final cumulative is not added to interim usage", `{"seconds":90,"active_seconds":60,"paused_seconds":30}`, 3600},
		{"primary WS active-only final", `{"seconds":9.5}`, 475},
		{"partial breakdown is not priced", `{"seconds":10,"active_seconds":9}`, 0},
		{"missing final does not consume reservation", "", 0},
		{"regressing final does not consume", `{"seconds":0.5}`, 0},
		{"insufficient funds upfront", "", 0},
		{"invalid total releases reservation", `{"seconds":60,"active_seconds":60,"paused_seconds":30}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			previousBatch, previousLogs, previousQuota := common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit
			common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = false, true, 60000
			saved := map[string]string{}
			require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error {
				if k == "billing_setting.billing_mode" || k == "billing_setting.billing_expr" || k == "group_ratio_setting.group_ratio" {
					saved[k] = v
				}
				return nil
			}))
			t.Cleanup(func() {
				common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = previousBatch, previousLogs, previousQuota
				require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
			})
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"gpt-live-1":"tiered_expr"}`, "billing_setting.billing_expr": `{"gpt-live-1":"tier(\"standard\", active_seconds * 50000 / 60 + standby_seconds * 20000 / 60)"}`, "group_ratio_setting.group_ratio": `{"default":1}`}))
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			initial := 220000
			if tc.name == "insufficient funds upfront" {
				initial = 500
			}
			require.NoError(t, model.DB.Model(user).Updates(map[string]any{"quota": initial, "setting": `{"billing_preference":"wallet_only"}`}).Error)
			require.NoError(t, model.DB.Model(token).Update("remain_quota", initial).Error)
			var reserved atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1/live/sessions", r.URL.RequestURI())
				assert.Equal(t, "Bearer upstream-test-key", r.Header.Get("Authorization"))
				ws, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if !assert.NoError(t, e) {
					return
				}
				defer ws.Close()
				_, b, e := ws.ReadMessage()
				if !assert.NoError(t, e) {
					return
				}
				assert.Contains(t, string(b), `"delegation":{"type":"client"}`)
				var reread model.User
				if assert.NoError(t, model.DB.First(&reread, user.Id).Error) {
					reserved.Store(int64(initial - reread.Quota))
				}
				_ = ws.WriteMessage(1, []byte(`{"type":"session.started","session":{"id":"live_test","model":"gpt-live-1"}}`))
				_ = ws.WriteMessage(1, []byte(`{"type":"session.usage.updated","usage":{"seconds":1}}`))
				if tc.usage != "" {
					terminal := []byte(fmt.Sprintf(`{"type":"session.closed","session":{"id":"live_test","model":"gpt-live-1"},"usage":%s}`, tc.usage))
					_ = ws.WriteMessage(1, terminal)
					_ = ws.WriteMessage(1, terminal)
				}
			}))
			defer upstream.Close()
			channel := &model.Channel{Name: "live", Type: constant.ChannelTypeOpenAI, Key: "upstream-test-key", Status: common.ChannelStatusEnabled, Models: "gpt-live-1", Group: "default", BaseURL: &upstream.URL}
			require.NoError(t, channel.Insert())
			done := make(chan struct{})
			gatewayEngine := gin.New()
			gatewayEngine.GET("/v1/live/sessions", middleware.TokenAuth(), func(c *gin.Context) { defer close(done); c.Set(common.RequestIdKey, "live-test"); LiveWebSocket(c) })
			gateway := httptest.NewServer(gatewayEngine)
			defer gateway.Close()
			ws, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/live/sessions", http.Header{"Authorization": {"Bearer sk-" + token.Key}})
			require.NoError(t, e)
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
			require.NoError(t, ws.WriteMessage(1, []byte(`{"type":"session.start","session":{"model":"gpt-live-1"}}`)))
			for {
				if _, _, e := ws.ReadMessage(); e != nil {
					break
				}
			}
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("gateway did not finish")
			}
			if tc.name == "insufficient funds upfront" {
				assert.Zero(t, reserved.Load())
			} else {
				assert.Equal(t, int64(180000), reserved.Load())
			}
			var reuser model.User
			require.NoError(t, model.DB.First(&reuser, user.Id).Error)
			assert.Equal(t, initial-tc.want, reuser.Quota)
			var retoken model.Token
			require.NoError(t, model.DB.First(&retoken, token.Id).Error)
			assert.Equal(t, initial-tc.want, retoken.RemainQuota)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("token_id=? AND type=?", token.Id, model.LogTypeConsume).Find(&logs).Error)
			if tc.name == "insufficient funds upfront" {
				assert.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			assert.Equal(t, tc.want, logs[0].Quota)
		})
	}
}

func TestLiveFirstFrameHonorsModelLimitAndRequestLimit(t *testing.T) {
	require.NoError(t, i18n.Init())
	user, token := setupResponsesWSRequestTest(t)
	token.ModelLimitsEnabled, token.ModelLimits = true, "another-model"
	require.NoError(t, token.Update())
	setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes, setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = true, 1, 1, 100
	engine := gin.New()
	engine.GET("/v1/live/sessions", middleware.TokenAuth(), LiveWebSocket)
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	addr := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/v1/live/sessions"
	_, r, err := websocket.DefaultDialer.Dial(addr, nil)
	require.Error(t, err)
	require.NotNil(t, r)
	assert.Equal(t, http.StatusUnauthorized, r.StatusCode)
	r.Body.Close()
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		client, _, err := websocket.DefaultDialer.Dial(addr, http.Header{"Authorization": {"Bearer sk-" + token.Key}})
		require.NoError(t, err)
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
		require.NoError(t, client.WriteMessage(1, []byte(`{"type":"session.start","session":{"model":"gpt-live-1"}}`)))
		_, _, err = client.ReadMessage()
		client.Close()
		var ce *websocket.CloseError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, websocket.ClosePolicyViolation, ce.Code)
		assert.Equal(t, http.StatusText(status), ce.Text)
	}
	var reread model.User
	require.NoError(t, model.DB.First(&reread, user.Id).Error)
	assert.Equal(t, user.Quota, reread.Quota)
}

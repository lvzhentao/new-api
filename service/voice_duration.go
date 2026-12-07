package service

import (
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

// Cap any single request/session at the existing relay safety bound.
const MaxVoiceDurationSeconds = relaycommon.MaxTaskDurationSeconds

// SettleVoiceDuration refunds the reservation when duration evidence is absent,
// outside its bounds or cannot be evaluated under the frozen price.
func SettleVoiceDuration(c *gin.Context, info *relaycommon.RelayInfo, p billingexpr.TokenParams, measured bool) error {
	valid := measured && p.DurationSeconds >= 0 && p.DurationSeconds <= MaxVoiceDurationSeconds &&
		p.ActiveSeconds >= 0 && p.StandbySeconds >= 0 && p.ActiveSeconds+p.StandbySeconds <= MaxVoiceDurationSeconds
	quota := 0
	var result *billingexpr.TieredResult
	if valid && info.TieredBillingSnapshot != nil {
		_, candidate, r := TryTieredSettle(info, p)
		if r != nil && r.Clamp == nil {
			quota, result = candidate, r
		}
	}
	insufficient := false
	if quota > 0 {
		if info.Billing == nil || info.Billing.ReserveBeforeSubmit(quota) != nil {
			quota = 0
			insufficient = true
		}
	}

	if err := SettleBilling(c, info, quota); err != nil {
		return err
	}
	if quota > 0 {
		model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
		model.UpdateChannelUsedQuota(info.ChannelId, quota)
	}
	group := info.PriceData.GroupRatioInfo
	other := GenerateTextOtherInfo(c, info, 0, group.GroupRatio, 0, 0, 0, 0, group.GroupSpecialRatio)
	InjectTieredBillingInfo(other, info, result)
	other.SetPublic("billing_unit", "second")
	other.SetPublic("upstream_duration_verified", result != nil)
	if insufficient {
		other.SetAdmin("duration_funding_unavailable", true)
	}
	if result != nil {
		other.SetPublic("duration_seconds", p.DurationSeconds)
		other.SetPublic("active_seconds", p.ActiveSeconds)
		other.SetPublic("standby_seconds", p.StandbySeconds)
	}
	attachQuotaSaturation(c, info, other)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{ChannelId: info.ChannelId, ModelName: info.OriginModelName, TokenName: c.GetString("token_name"), Quota: quota, TokenId: info.TokenId, UseTimeSeconds: int(time.Since(info.StartTime).Seconds()), IsStream: info.IsStream, Group: info.UsingGroup, Other: other})
	return nil
}

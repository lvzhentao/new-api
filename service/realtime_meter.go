package service

import (
	"errors"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

// The strict path only applies to models priced from authoritative Realtime response usage.
func IsMeteredRealtimeModel(name string) bool {
	switch name {
	case "gpt-realtime", "gpt-realtime-2025-08-28", "gpt-realtime-1.5", "gpt-realtime-2",
		"gpt-realtime-2.1", "gpt-realtime-2.1-mini", "gpt-realtime-mini", "gpt-realtime-mini-2025-12-15":
		return true
	}
	return false
}

// RealtimeMeter is owned by the upstream reader until both WebSocket readers stop.
type RealtimeMeter struct {
	seen                                map[string]*realtimeTurn
	tokens                              billingexpr.TokenParams
	result                              *billingexpr.TieredResult
	output, quota, confirmed, unmetered int
	settled                             bool
}

type realtimeTurn struct{ in, hit, out [3]int64 }

type realtimeModalityCounts struct {
	Text  *int64 `json:"text_tokens"`
	Audio *int64 `json:"audio_tokens"`
	Image *int64 `json:"image_tokens"`
}

// An omitted modality is zero only when the reported parts exhaust the known total.
func (m realtimeModalityCounts) counts(total int64) ([3]int64, bool) {
	var counts [3]int64
	for i, part := range []*int64{m.Text, m.Audio, m.Image} {
		if part != nil {
			if *part < 0 || *part > math.MaxInt32 {
				return counts, false
			}
			counts[i] = *part
		}
	}
	return counts, counts[0]+counts[1]+counts[2] == total
}

// Observe only committed upstream turns. Reserves the cumulative charge but never
// consumes it a second time on top of the session settlement.
func (m *RealtimeMeter) Observe(info *relaycommon.RelayInfo, message []byte) (int, error) {
	var evt struct {
		Type     string `json:"type"`
		Response struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Usage  *struct {
				Input  *int64 `json:"input_tokens"`
				Output *int64 `json:"output_tokens"`
				Total  *int64 `json:"total_tokens"`
				In     *struct {
					realtimeModalityCounts
					Cached *int64                 `json:"cached_tokens"`
					Cache  realtimeModalityCounts `json:"cached_tokens_details"`
				} `json:"input_token_details"`
				Out *realtimeModalityCounts `json:"output_token_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if m.settled {
		return 0, errors.New("realtime session already settled")
	}
	if err := common.Unmarshal(message, &evt); err != nil {
		m.unmetered++
		return 0, nil
	}
	if evt.Type != "response.done" {
		return 0, nil
	}
	id := evt.Response.ID
	if strings.TrimSpace(id) == "" || len(id) > 512 {
		m.unmetered++
		return 0, nil
	}
	prev, seen := m.seen[id]
	if seen && prev == nil {
		return 0, nil
	} // permanently unverifiable ID
	if !seen {
		if len(m.seen) >= 16384 {
			return 0, errors.New("realtime session response limit reached")
		}
		if m.seen == nil {
			m.seen = make(map[string]*realtimeTurn)
		}
		m.seen[id] = nil
		m.unmetered++
	}
	u := evt.Response.Usage
	if evt.Response.Status != "completed" || u == nil || u.Input == nil || u.Output == nil || u.Total == nil || u.In == nil || u.In.Cached == nil || u.Out == nil {
		return 0, nil
	}
	input, output, total, cached := *u.Input, *u.Output, *u.Total, *u.In.Cached
	if input < 0 || output <= 0 || input > math.MaxInt32 || output > math.MaxInt32 || total != input+output || total > math.MaxInt32 || cached < 0 || cached > input {
		return 0, nil
	}
	in, validIn := u.In.counts(input)
	out, validOut := u.Out.counts(output)
	hit, validHit := u.In.Cache.counts(cached)
	if !validIn || !validOut || !validHit || out[2] != 0 || hit[0] > in[0] || hit[1] > in[1] || hit[2] > in[2] {
		return 0, nil
	}

	turn := realtimeTurn{in: in, hit: hit, out: out}
	sign := int64(1)
	oldQuota := m.quota
	if seen {
		if turn == *prev {
			return 0, nil
		}
		// Two independently valid totals disagree. Remove the first version;
		// neither the replacement nor later replays may re-add this response.
		in, hit, out = prev.in, prev.hit, prev.out
		input = in[0] + in[1] + in[2]
		output = out[0] + out[1]
		sign = -1
	} else if m.tokens.Len+float64(m.output)+float64(total) > math.MaxInt32 {
		return 0, errors.New("realtime session usage limit reached")
	}
	t := m.tokens
	t.P += float64(sign * (in[0] - hit[0]))
	t.AI += float64(sign * (in[1] - hit[1]))
	t.Img += float64(sign * (in[2] - hit[2]))
	t.CR += float64(sign * hit[0])
	t.AICR += float64(sign * hit[1])
	t.ImgCR += float64(sign * hit[2])
	t.C += float64(sign * out[0])
	t.AO += float64(sign * out[1])
	t.Len += float64(sign * input)
	if seen {
		m.seen[id] = nil
		m.tokens, m.quota, m.result = t, 0, nil // never retain a disputed charge on evaluation failure
		m.output -= int(output)
		m.confirmed--
		m.unmetered++
	}
	snap := info.TieredBillingSnapshot
	if snap == nil || snap.BillingMode != "tiered_expr" {
		return 0, errors.New("realtime billing snapshot missing")
	}
	r, err := billingexpr.ComputeTieredQuota(snap, t)
	if err != nil {
		return 0, err
	}
	if r.Clamp != nil {
		noteQuotaClamp(info, r.Clamp)
		return 0, r.Clamp
	}
	if r.BillingUnit != billingexpr.BillingUnitToken || (!seen && r.ActualQuotaAfterGroup < oldQuota) || (seen && r.ActualQuotaAfterGroup > oldQuota) {
		return 0, errors.New("invalid realtime session price")
	}
	if !seen && r.ActualQuotaAfterGroup > 0 {
		if info.Billing == nil {
			return 0, errors.New("missing realtime billing session")
		}
		if err := info.Billing.ReserveBeforeSubmit(r.ActualQuotaAfterGroup); err != nil {
			return 0, err
		}
	}
	m.tokens, m.quota, m.result = t, r.ActualQuotaAfterGroup, &r
	if seen {
		return 0, nil
	}
	m.seen[id] = &turn
	delta := m.quota - oldQuota
	m.output += int(output)
	m.confirmed++
	m.unmetered--
	return delta, nil
}

func (m *RealtimeMeter) Settle(c *gin.Context, info *relaycommon.RelayInfo) error {
	if m.settled {
		return nil
	}
	if err := SettleBilling(c, info, m.quota); err != nil {
		return err
	}
	m.settled = true
	if m.confirmed > 0 {
		model.UpdateUserUsedQuotaAndRequestCount(info.UserId, m.quota)
		model.UpdateChannelUsedQuota(info.ChannelId, m.quota)
	}
	other := model.NewLogOther()
	other.SetPublic("realtime", true)
	other.SetPublic("group_ratio", info.PriceData.GroupRatioInfo.GroupRatio)
	other.SetPublic("confirmed_responses", m.confirmed)
	other.SetPublic("unmetered_responses", m.unmetered)
	InjectTieredBillingInfo(other, info, m.result)
	t := m.tokens
	other.SetPublic("billing_tokens", map[string]float64{"p": t.P, "c": t.C, "len": t.Len, "ai": t.AI, "ao": t.AO, "img": t.Img, "cr": t.CR, "ai_cr": t.AICR, "img_cr": t.ImgCR})
	appendRequestPath(c, info, other)
	appendRequestPluginRecord(info, other)
	attachQuotaSaturation(c, info, other)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId, PromptTokens: int(t.Len), CompletionTokens: m.output, ModelName: info.GetOriginModelName(),
		TokenName: c.GetString("token_name"), TokenId: info.TokenId, Quota: m.quota, UseTimeSeconds: int(time.Since(info.StartTime).Seconds()), IsStream: true, Group: info.UsingGroup, Other: other,
	})
	return nil
}

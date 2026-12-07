package relay

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func WssHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)

	name := info.GetOriginModelName()
	strict := service.IsMeteredRealtimeModel(name) || service.IsMeteredRealtimeModel(info.UpstreamModelName)
	if strict || strings.Contains(c.GetString("model_mapping"), "gpt-realtime") {
		// A websocket dials the model in its query string; never silently bill a
		// different model because a mapping/override selects another target.
		candidate := relaycommon.RelayInfo{OriginModelName: name, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: info.UpstreamModelName}}
		if err := helper.ModelMappedHelper(c, &candidate, nil); err != nil {
			return types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithSkipRetry())
		}
		strict = strict || service.IsMeteredRealtimeModel(candidate.UpstreamModelName)
		if strict {
			outbound, err := url.ParseRequestURI(info.RequestURLPath)
			if err != nil || outbound.Path != "/v1/realtime" {
				return types.NewError(fmt.Errorf("invalid metered realtime endpoint"), types.ErrorCodeModelPriceError, types.ErrOptionWithSkipRetry())
			}
			query := outbound.Query()["model"]
			if info.ChannelType != constant.ChannelTypeOpenAI || info.ApiType != constant.APITypeOpenAI || len(info.ParamOverride) != 0 || candidate.UpstreamModelName != name ||
				info.UpstreamModelName != name || !service.IsMeteredRealtimeModel(name) || info.GetBillingModelName() != name || len(query) != 1 || query[0] != name ||
				info.TieredBillingSnapshot == nil || info.TieredBillingSnapshot.ModelName != name || info.TieredBillingSnapshot.BillingMode != "tiered_expr" {
				return types.NewError(fmt.Errorf("realtime upstream, billing model and price snapshot must match"), types.ErrorCodeModelPriceError, types.ErrOptionWithSkipRetry())
			}
		}
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	//var requestBody io.Reader
	//firstWssRequest, _ := c.Get("first_wss_request")
	//requestBody = bytes.NewBuffer(firstWssRequest.([]byte))

	statusCodeMappingStr := c.GetString("status_code_mapping")
	resp, err := adaptor.DoRequest(c, info, nil)
	if err != nil {
		return types.NewError(err, types.ErrorCodeDoRequestFailed)
	}

	if resp != nil {
		info.TargetWs = resp.(*websocket.Conn)
		defer info.TargetWs.Close()
		var closeOnce sync.Once
		unregister := wsmanager.Register(info.ChannelId, wsmanager.KindRealtime, func(reason string) {
			closeOnce.Do(func() {
				deadline := time.Now().Add(time.Second)
				closeMessage := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason)
				_ = info.ClientWs.WriteControl(websocket.CloseMessage, closeMessage, deadline)
				_ = info.TargetWs.WriteControl(websocket.CloseMessage, closeMessage, deadline)
				_ = info.ClientWs.Close()
				_ = info.TargetWs.Close()
			})
		})
		defer unregister()
	}

	usage, newAPIError := adaptor.DoResponse(c, nil, info)
	if newAPIError != nil {
		// reset status code 重置状态码
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return newAPIError
	}
	if strict {
		meter, ok := usage.(*service.RealtimeMeter)
		if !ok || meter == nil {
			// A different adapter did not supply any trustworthy response facts.
			meter = &service.RealtimeMeter{}
		}
		if err := meter.Settle(c, info); err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
	} else {
		service.PostWssConsumeQuota(c, info, info.UpstreamModelName, usage.(*dto.RealtimeUsage), nil)
	}
	return nil
}

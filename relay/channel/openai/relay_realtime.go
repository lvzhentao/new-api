package openai

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, any) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}

	info.IsStream = true
	clientConn := info.ClientWs
	targetConn := info.TargetWs

	clientClosed := make(chan struct{})
	targetClosed := make(chan struct{})
	sendChan := make(chan []byte, 100)
	receiveChan := make(chan []byte, 100)
	errChan := make(chan error, 2)
	notifyError := func(err error) {
		select {
		case errChan <- err:
		default:
		}
	}

	strict := service.IsMeteredRealtimeModel(info.GetOriginModelName()) || service.IsMeteredRealtimeModel(info.UpstreamModelName)
	var meter service.RealtimeMeter
	var readers sync.WaitGroup
	if strict {
		readers.Add(2)
	}

	var usage realtimeUsageTracker

	// The request plugins answer the client and cancel upstream responses
	// from either reader, so each socket takes one writer at a time.
	var clientWriteMu, targetWriteMu sync.Mutex
	writeClient := func(message []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return helper.WssString(c, clientConn, string(message))
	}
	writeTarget := func(message []byte) error {
		targetWriteMu.Lock()
		defer targetWriteMu.Unlock()
		return helper.WssString(c, targetConn, string(message))
	}
	plugins := requestplugin.NewRealtime(c, info, func(message []byte) {
		if err := writeClient(message); err != nil {
			select {
			case errChan <- fmt.Errorf("error writing to client: %v", err):
			default:
			}
		}
	}, func(message []byte) {
		if err := writeTarget(message); err != nil {
			select {
			case errChan <- fmt.Errorf("error writing to target: %v", err):
			default:
			}
		}
	})
	if plugins != nil {
		// The consume log reads what the plugins did once the session ends.
		defer plugins.Close(info)
	}

	gopool.Go(func() {
		if strict {
			defer readers.Done()
		}
		defer func() {
			if r := recover(); r != nil {
				notifyError(fmt.Errorf("panic in client reader: %v", r))
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := clientConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						notifyError(fmt.Errorf("error reading from client: %v", err))
					}
					close(clientClosed)
					return
				}

				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					notifyError(fmt.Errorf("error unmarshalling message: %v", err))
					return
				}
				if plugins != nil {
					patched, dropped := plugins.ClientEvent(realtimeEvent.Type, message)
					if dropped {
						continue
					}
					if patched != nil {
						message, realtimeEvent = patched, &dto.RealtimeEvent{}
						if err = common.Unmarshal(message, realtimeEvent); err != nil {
							notifyError(fmt.Errorf("error unmarshalling message: %v", err))
							return
						}
					}
				}

				// A response.done is never a client command; an echoing upstream
				// must not turn client-supplied usage into trusted accounting.
				if strict && realtimeEvent.Type == dto.RealtimeEventTypeResponseDone {
					continue
				}

				// Check the final (possibly plugin-rewritten) configuration.
				if err := verifyRealtimeModelConfig(realtimeEvent.Type, message, info.UpstreamModelName, strict, false); err != nil {
					notifyError(err)
					return
				}

				if !strict {
					if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdate {
						if realtimeEvent.Session != nil {
							if realtimeEvent.Session.Tools != nil {
								info.RealtimeTools = realtimeEvent.Session.Tools
							}
						}
					}

					textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
					if err != nil {
						notifyError(fmt.Errorf("error counting text token: %v", err))
						return
					}
					logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
					usage.record(textToken, audioToken, true)
				}

				err = writeTarget(message)
				if err != nil {
					notifyError(fmt.Errorf("error writing to target: %v", err))
					return
				}

				select {
				case sendChan <- message:
				default:
				}
			}
		}
	})

	gopool.Go(func() {
		if strict {
			defer readers.Done()
		}
		defer func() {
			if r := recover(); r != nil {
				notifyError(fmt.Errorf("panic in target reader: %v", r))
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := targetConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						notifyError(fmt.Errorf("error reading from target: %v", err))
					}
					close(targetClosed)
					return
				}
				info.SetFirstResponseTime()
				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					notifyError(fmt.Errorf("error unmarshalling message: %v", err))
					return
				}

				if strict {
					if err := verifyRealtimeModelConfig(realtimeEvent.Type, message, info.UpstreamModelName, true, true); err != nil {
						notifyError(err)
						return
					}
				}

				// quota is what a response.done was charged.
				quota := 0
				if strict {
					if realtimeEvent.Type == dto.RealtimeEventTypeResponseDone {
						quota, err = meter.Observe(info, message)
						if err != nil {
							notifyError(err)
							return
						}
					}
				} else if realtimeEvent.Type == dto.RealtimeEventTypeResponseDone {
					var realtimeUsage *dto.RealtimeUsage
					if realtimeEvent.Response != nil {
						realtimeUsage = realtimeEvent.Response.Usage
					}
					if realtimeUsage == nil {
						textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
						if err != nil {
							notifyError(fmt.Errorf("error counting text token: %v", err))
							return
						}
						info.IsFirstRequest = false
						usage.record(textToken, audioToken, true)
					}
					quota, err = usage.chargeResponse(c, info, realtimeUsage)
					if err != nil {
						notifyError(fmt.Errorf("error consume usage: %w", err))
						return
					}
				} else if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdated || realtimeEvent.Type == dto.RealtimeEventTypeSessionCreated {
					realtimeSession := realtimeEvent.Session
					if realtimeSession != nil {
						// update audio format
						info.InputAudioFormat = common.GetStringIfEmpty(realtimeSession.InputAudioFormat, info.InputAudioFormat)
						info.OutputAudioFormat = common.GetStringIfEmpty(realtimeSession.OutputAudioFormat, info.OutputAudioFormat)
					}
				} else {
					textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
					if err != nil {
						notifyError(fmt.Errorf("error counting text token: %v", err))
						return
					}
					logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
					usage.record(textToken, audioToken, false)
				}

				if plugins != nil {
					var responseUsage *dto.RealtimeUsage
					if realtimeEvent.Response != nil {
						responseUsage = realtimeEvent.Response.Usage
					}
					plugins.ServerEvent(realtimeEvent.Type, message, responseUsage, quota)
				} else if err = writeClient(message); err != nil {
					notifyError(fmt.Errorf("error writing to client: %v", err))
					return
				}

				select {
				case receiveChan <- message:
				default:
				}
			}
		}
	})

	select {
	case <-clientClosed:
	case <-targetClosed:
	case err := <-errChan:
		//return service.OpenAIErrorWrapper(err, "realtime_error", http.StatusInternalServerError), nil
		logger.LogError(c, common.LogText("realtime error: %s", err.Error()))
	case <-c.Done():
	}

	if strict {
		// No reader may add a turn after the session has been settled. Closing
		// both connections unblocks reads/writes before joining the readers.
		_ = clientConn.Close()
		_ = targetConn.Close()
		readers.Wait()
		return nil, &meter
	}

	return nil, usage.finish(c, info)
}

// The client can disconnect while response.done is charging on the upstream
// reader. Finish must observe the outcome before it decides whether to retry.
type realtimeUsageTracker struct {
	mu      sync.Mutex
	closed  bool
	local   dto.RealtimeUsage
	total   dto.RealtimeUsage
	pending *dto.RealtimeUsage
}

func (u *realtimeUsageTracker) record(text, audio int, input bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return
	}
	u.local.TotalTokens += text + audio
	if input {
		u.local.InputTokens += text + audio
		u.local.InputTokenDetails.TextTokens += text
		u.local.InputTokenDetails.AudioTokens += audio
	} else {
		u.local.OutputTokens += text + audio
		u.local.OutputTokenDetails.TextTokens += text
		u.local.OutputTokenDetails.AudioTokens += audio
	}
}

func (u *realtimeUsageTracker) chargeResponse(c *gin.Context, info *relaycommon.RelayInfo, reported *dto.RealtimeUsage) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return 0, nil
	}
	if reported == nil {
		local := u.local
		reported = &local
	}
	u.local = dto.RealtimeUsage{}
	quota, err := preConsumeUsage(c, info, reported, &u.total)
	if err != nil && !info.RealtimeCommitUnknown {
		u.pending = reported
	}
	return quota, err
}

func (u *realtimeUsageTracker) finish(c *gin.Context, info *relaycommon.RelayInfo) *dto.RealtimeUsage {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return &u.total
	}
	u.closed = true
	if info.RealtimeCommitUnknown {
		return &u.total
	}
	if u.pending != nil {
		// The response is already included in total. Retry only its charge.
		_, _ = service.PreWssConsumeQuota(c, info, u.pending)
	}
	if u.local.TotalTokens != 0 && !info.RealtimeCommitUnknown {
		_, _ = preConsumeUsage(c, info, &u.local, &u.total)
	}
	return &u.total
}

func preConsumeUsage(ctx *gin.Context, info *relaycommon.RelayInfo, usage *dto.RealtimeUsage, totalUsage *dto.RealtimeUsage) (int, error) {
	if usage == nil || totalUsage == nil {
		return 0, fmt.Errorf("invalid usage pointer")
	}

	totalUsage.TotalTokens += usage.TotalTokens
	totalUsage.InputTokens += usage.InputTokens
	totalUsage.OutputTokens += usage.OutputTokens
	totalUsage.InputTokenDetails.CachedTokens += usage.InputTokenDetails.CachedTokens
	totalUsage.InputTokenDetails.TextTokens += usage.InputTokenDetails.TextTokens
	totalUsage.InputTokenDetails.AudioTokens += usage.InputTokenDetails.AudioTokens
	totalUsage.OutputTokenDetails.TextTokens += usage.OutputTokenDetails.TextTokens
	totalUsage.OutputTokenDetails.AudioTokens += usage.OutputTokenDetails.AudioTokens
	// clear usage
	return service.PreWssConsumeQuota(ctx, info, usage)
}

// verifyRealtimeModelConfig prevents a second paid model or a hosted prompt from
// being attached to a session covered by a single fixed pricing snapshot.
func verifyRealtimeModelConfig(kind string, raw []byte, model string, strict, upstream bool) error {
	if strict && kind == "transcription_session.update" {
		return fmt.Errorf("separate transcription sessions are not metered by this model")
	}
	if upstream {
		if kind != dto.RealtimeEventTypeSessionCreated && kind != dto.RealtimeEventTypeSessionUpdated && kind != dto.RealtimeEventTypeResponseDone {
			return nil
		}
	} else if kind != dto.RealtimeEventTypeSessionUpdate && kind != dto.RealtimeEventTypeResponseCreate {
		return nil
	}

	type config struct {
		Model              string           `json:"model"`
		Type               string           `json:"type"`
		Prompt             *json.RawMessage `json:"prompt"`
		InputTranscription *json.RawMessage `json:"input_audio_transcription"`
		Audio              struct {
			Input struct {
				Transcription *json.RawMessage `json:"transcription"`
			} `json:"input"`
		} `json:"audio"`
	}
	var frame struct {
		Session  config `json:"session"`
		Response config `json:"response"`
	}
	if err := common.Unmarshal(raw, &frame); err != nil {
		return err
	}
	if strict && frame.Session.Type != "" && frame.Session.Type != "realtime" {
		return fmt.Errorf("unsupported metered realtime session type")
	}
	for _, c := range []config{frame.Session, frame.Response} {
		if strict && (c.Prompt != nil || c.InputTranscription != nil || c.Audio.Input.Transcription != nil) {
			return fmt.Errorf("input transcription or a hosted prompt requires separate realtime metering")
		}
		if c.Model == "" || c.Model == model || !(strict || service.IsMeteredRealtimeModel(c.Model)) {
			continue
		}
		// Known aliases may be echoed by the upstream as their official default snapshot.
		if upstream && ((model == "gpt-realtime" && c.Model == "gpt-realtime-2025-08-28") || (model == "gpt-realtime-mini" && c.Model == "gpt-realtime-mini-2025-12-15")) {
			continue
		}
		return fmt.Errorf("cannot change the model of a metered realtime session")
	}
	return nil
}

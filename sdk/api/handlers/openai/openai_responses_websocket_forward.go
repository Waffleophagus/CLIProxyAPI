package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type responsesWebsocketForwardOptions struct {
	preserveCompletionOutput func() bool
	duplexStream             func() bool
	toolCacheTurn            *responsesWebsocketToolCacheTurn
	suppressError            func(*interfaces.ErrorMessage) bool
	localInterrupt           *responsesLocalInterrupt
	// websocketOwned reports whether this turn runs on an upstream
	// websocket. While true, no interrupt may claim the local HTTP path.
	websocketOwned func() bool
}

func (h *OpenAIResponsesAPIHandler) forwardResponsesWebsocket(
	c *gin.Context,
	writer *responsesWebsocketWriter,
	cancel handlers.APIHandlerCancelFunc,
	data <-chan []byte,
	errs <-chan *interfaces.ErrorMessage,
	wsTimelineLog websocketTimelineAppender,
	sessionID string,
	options ...responsesWebsocketForwardOptions,
) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
	var opts responsesWebsocketForwardOptions
	if len(options) > 0 {
		opts = options[0]
	}
	toolCacheTurn := opts.toolCacheTurn
	completed := false
	// turnEnded tracks every terminal outcome (success or failure) for the
	// local-interrupt window; completed stays success-only for stream
	// completion bookkeeping.
	turnEnded := false
	responseStarted := false
	completedOutput := []byte("[]")
	completedResponseID := ""
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	pendingToolCallIDs := make(map[string]struct{})
	downstreamSessionKey := ""
	if c != nil && c.Request != nil {
		downstreamSessionKey = websocketDownstreamSessionKey(c.Request)
	}

	if opts.localInterrupt != nil {
		websocketOwned := opts.websocketOwned != nil && opts.websocketOwned()
		opts.localInterrupt.begin(websocketOwned)
		if websocketOwned {
			defer opts.localInterrupt.endWebsocketTurn()
		}
		defer func() {
			opts.localInterrupt.end()
			// The reader may have claimed a frame in the gap between the
			// last loop iteration and this return. It already logged the
			// frame as locally handled, so answer it here instead of
			// dropping it; otherwise the client waits for a reply that
			// never comes. Frames claimed while the socket or request is
			// already gone need no answer.
			if c.Request.Context().Err() == nil {
				if claimed := opts.localInterrupt.takeClaimed(); claimed != nil {
					_, _ = writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
						StatusCode: http.StatusBadRequest,
						Error:      errors.New("no active response to interrupt"),
					})
				}
			}
		}()
	}
	localFrames := opts.localInterrupt.framesChan()

	// handleErr ends the turn on a terminal stream error (non-nil errMsg).
	handleErr := func(errMsg *interfaces.ErrorMessage) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
		h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
		if opts.suppressError != nil && opts.suppressError(errMsg) {
			cancel(errMsg.Error)
			return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, nil
		}
		markAPIResponseTimestamp(c)
		if matched, errClose := writer.closeForUpstreamError(errMsg.Error); matched {
			cancel(errMsg.Error)
			if errClose != nil {
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errClose
			}
			return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, websocket.ErrCloseSent
		}

		errorPayload, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, wsTimelineLog, errMsg, nil)
		if wrote {
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				sessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
		}
		cancel(errMsg.Error)
		return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errTerminate
	}

	handleContextDone := func() ([]byte, string, []string, *interfaces.ErrorMessage, error) {
		cause := context.Cause(c.Request.Context())
		cancel(cause)
		return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, cause
	}

	for {
		select {
		case interruptPayload := <-localFrames:
			if turnEnded {
				// The frame was claimed before the terminal payload landed, so
				// the reader already told the client it was handled locally.
				// The response is over: reject instead of fabricating an
				// incomplete event, and keep waiting for the turn to drain.
				if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
					StatusCode: http.StatusBadRequest,
					Error:      errors.New("no active response to interrupt"),
				}); errWrite != nil {
					cancel(errWrite)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
				}
				continue
			}
			return completeResponsesWebsocketLocalInterrupt(writer, wsTimelineLog, cancel, interruptPayload, outputItemsByIndex, outputItemsFallback, pendingToolCallIDs)
		case <-c.Request.Context().Done():
			return handleContextDone()
		case errMsg, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errMsg == nil {
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}
			return handleErr(errMsg)
		case chunk, ok := <-data:
			if !ok {
				duplex := opts.duplexStream != nil && opts.duplexStream()
				if duplex || !completed {
					// The stream producers send a terminal error before they close errs and then
					// data, so it is already buffered here. The select picks between the closed
					// data channel and that error at random; take the error. Otherwise a pinned-auth
					// failure that needs a replay close (1012) ends as a plain disconnect (1006),
					// and a duplex stream loses the error its executor reported.
					if pendingErrMsg, hasPending := handlers.PendingStreamError(errs); hasPending {
						return handleErr(pendingErrMsg)
					}
				}
				if duplex {
					// A duplex stream ends with its socket, not an individual response.
					// The data channel may close before select observes its final error.
					_, errClose := writer.closeWithoutError()
					cancel(nil)
					if errClose != nil {
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errClose
					}
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, websocket.ErrCloseSent
				}
				if !completed {
					// The closed data channel can race the client disconnect; a canceled
					// request is a client cancel, not a 408 stream-closed failure.
					if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
						return handleContextDone()
					}
					errMsg := &interfaces.ErrorMessage{
						StatusCode: http.StatusRequestTimeout,
						Error:      fmt.Errorf("stream closed before response.completed"),
					}
					h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
					markAPIResponseTimestamp(c)
					_, errClose := writer.closeWithoutError()
					cancel(errMsg.Error)
					if errClose != nil {
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errClose
					}
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, websocket.ErrCloseSent
				}
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}

			// A queued local interrupt belongs to an in-flight HTTP turn:
			// consume it before forwarding more upstream payload. Once the
			// turn ended the frame can only be stale, so reject it.
			if opts.localInterrupt != nil {
				if interruptPayload := opts.localInterrupt.takeClaimed(); interruptPayload != nil {
					if !turnEnded {
						return completeResponsesWebsocketLocalInterrupt(writer, wsTimelineLog, cancel, interruptPayload, outputItemsByIndex, outputItemsFallback, pendingToolCallIDs)
					}
					// The response is over: reject instead of fabricating an
					// incomplete event, then keep forwarding this chunk.
					if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
						StatusCode: http.StatusBadRequest,
						Error:      errors.New("no active response to interrupt"),
					}); errWrite != nil {
						cancel(errWrite)
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
					}
				}
			}

			payloads := websocketJSONPayloadsFromChunk(chunk)
			for i := range payloads {
				eventType := gjson.GetBytes(payloads[i], "type").String()
				if eventType == "response.subscription_usage" ||
					(eventType == "response.metadata" && !isCodexResponsesClientRequest(c)) {
					continue
				}
				if eventType == "response.created" {
					responseStarted = true
					completed = false
					turnEnded = false
					if opts.localInterrupt != nil {
						opts.localInterrupt.reactivate()
					}
					outputItemsByIndex = make(map[int64][]byte)
					outputItemsFallback = nil
					pendingToolCallIDs = make(map[string]struct{})
				}
				collectResponsesWebsocketOutputItem(payloads[i], outputItemsByIndex, &outputItemsFallback)
				if isResponsesWebsocketCompletionEvent(eventType) && (opts.preserveCompletionOutput == nil || !opts.preserveCompletionOutput()) {
					payloads[i] = restoreResponsesWebsocketCompletionOutput(payloads[i], outputItemsByIndex, outputItemsFallback)
				}
				if toolCacheTurn != nil {
					toolCacheTurn.recordResponse(payloads[i])
				} else {
					recordResponsesWebsocketToolCallsFromPayload(downstreamSessionKey, payloads[i])
				}
				recordPendingToolCallIDsFromPayload(pendingToolCallIDs, payloads[i])
				var payloadErrMsg *interfaces.ErrorMessage
				// In Codex duplex mode the executor owns connection termination:
				// payload errors after response.created are recoverable events;
				// StreamChunk.Err still arrives through errs and closes the socket.
				// Known credential quota/cooldown errors are not recoverable on the
				// same socket and must still consult the replay guard.
				if eventType == wsEventTypeError {
					errMsg := responsesWebsocketErrorMessageFromPayload(payloads[i])
					preserveErrorEvent := responseStarted && opts.duplexStream != nil && opts.duplexStream() &&
						(errMsg == nil || !isResponsesWebsocketQuotaOrCooldownError(errMsg.Error))
					if preserveErrorEvent {
						turnEnded = true
						if errMsg != nil && h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
						}
					} else {
						payloadErrMsg = errMsg
						if h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), payloadErrMsg)
						}
						if opts.suppressError != nil && opts.suppressError(payloadErrMsg) {
							cancel(payloadErrMsg.Error)
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, nil
						}
					}
				} else if isResponsesWebsocketCompletionEvent(eventType) || eventType == "response.incomplete" {
					// response.incomplete ends the turn too. Codex uses it, with
					// reason "interrupted", to acknowledge response.interrupt. Closing
					// the client socket here would block the follow-up request.
					completed = true
					turnEnded = true
					completedOutput = responseCompletedOutputFromPayload(payloads[i], outputItemsByIndex, outputItemsFallback)
					completedResponseID = responseCompletedIDFromPayload(payloads[i])
				} else if eventType == "response.failed" {
					// A failed response ends the turn without a completion
					// identity; only its local-interrupt window closes.
					// Known credential quota/cooldown errors are not recoverable on
					// the same socket and must still consult the replay guard and
					// route through terminal error normalization.
					errMsg := responsesWebsocketErrorMessageFromPayload(payloads[i])
					if errMsg != nil && isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) {
						payloadErrMsg = errMsg
						if h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), payloadErrMsg)
						}
						if opts.suppressError != nil && opts.suppressError(payloadErrMsg) {
							cancel(payloadErrMsg.Error)
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, nil
						}
					} else {
						turnEnded = true
					}
				}
				markAPIResponseTimestamp(c)
				if payloadErrMsg != nil {
					if matched, errClose := writer.closeForUpstreamError(payloadErrMsg.Error); matched {
						cancel(payloadErrMsg.Error)
						if errClose != nil {
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, errClose
						}
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, websocket.ErrCloseSent
					}
					errorPayload, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, wsTimelineLog, payloadErrMsg, payloads[i])
					if wrote {
						log.Infof(
							"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
							sessionID,
							websocket.TextMessage,
							websocketPayloadEventType(errorPayload),
							websocketPayloadPreview(errorPayload),
						)
					}
					cancel(payloadErrMsg.Error)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, errTerminate
				}
				// log.Infof(
				// 	"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				// 	sessionID,
				// 	websocket.TextMessage,
				// 	websocketPayloadEventType(payloads[i]),
				// 	websocketPayloadPreview(payloads[i]),
				// )
				if turnEnded && opts.localInterrupt != nil && opts.localInterrupt.isActive() {
					// Stop claiming local interrupts before the client can see
					// the terminal event; a later frame is then rejected by
					// the reader instead of being answered or dropped here.
					// The isActive guard keeps multi-payload chunks from
					// toggling the state back off after response.created
					// reactivated it.
					opts.localInterrupt.deactivate()
				}
				if errWrite := writeResponsesWebsocketPayload(writer, wsTimelineLog, payloads[i], time.Now()); errWrite != nil {
					log.Warnf(
						"responses websocket: downstream_out write failed id=%s event=%s error=%v",
						sessionID,
						websocketPayloadEventType(payloads[i]),
						errWrite,
					)
					cancel(errWrite)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
				}
			}
		}
	}
}

func completeResponsesWebsocketLocalInterrupt(
	writer *responsesWebsocketWriter,
	wsTimelineLog websocketTimelineAppender,
	cancel handlers.APIHandlerCancelFunc,
	payload []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
	pendingToolCallIDs map[string]struct{},
) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
	responseID := strings.TrimSpace(gjson.GetBytes(payload, "response_id").String())
	output := responseCompletedOutputFromPayload([]byte(`{"response":{"output":[]}}`), outputItemsByIndex, outputItemsFallback)
	incomplete := []byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"interrupted"}}}`)
	var errSet error
	incomplete, errSet = sjson.SetBytes(incomplete, "response.id", responseID)
	if errSet != nil {
		cancel(errSet)
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errSet
	}
	incomplete, errSet = sjson.SetRawBytes(incomplete, "response.output", output)
	if errSet != nil {
		cancel(errSet)
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errSet
	}
	cancel(context.Canceled)
	if errWrite := writeResponsesWebsocketPayload(writer, wsTimelineLog, incomplete, time.Now()); errWrite != nil {
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
	}
	return output, responseID, sortedStringSet(pendingToolCallIDs), nil, nil
}

func responsesWebsocketErrorStatus(errMsg *interfaces.ErrorMessage) int {
	if errMsg == nil {
		return 0
	}
	if errMsg.StatusCode > 0 {
		return errMsg.StatusCode
	}
	return clienterror.HTTPStatusFromError(errMsg.Error)
}

// shouldExposeResponsesUpstreamError reports whether a terminal upstream error
// must reach the downstream client.
//
// Request-shape failures, permanent auth failures, terminal 429 quota or
// model-cooldown failures, and terminal upstream overload failures
// (service_unavailable_error / server_is_overloaded, where credential failover
// has already exhausted all eligible candidates) are exposed so the client can
// surface the final error and honour retry-after instead of reconnecting in a
// loop. Other transient credential and transport failures stay silent so the
// client reconnects with a full context resend.
func shouldExposeResponsesUpstreamError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	if coreauth.IsTerminalAuthError(errMsg.Error) {
		return true
	}
	status := responsesWebsocketErrorStatus(errMsg)
	if status == http.StatusTooManyRequests ||
		isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) ||
		isResponsesWebsocketOverloadError(errMsg) {
		return true
	}
	return clienterror.IsRequestFault(status, errMsg.Error)
}

func responsesWebsocketErrorBody(err error) string {
	if err == nil {
		return ""
	}
	body := strings.TrimSpace(err.Error())
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	return body
}

func isResponsesWebsocketOverloadJSONBody(body string) bool {
	if body == "" || !gjson.Valid(body) {
		return false
	}
	for _, path := range []string{"error.type", "type", "response.error.type", "body.error.type"} {
		if strings.EqualFold(strings.TrimSpace(gjson.Get(body, path).String()), "service_unavailable_error") {
			return true
		}
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		if strings.EqualFold(strings.TrimSpace(gjson.Get(body, path).String()), "server_is_overloaded") {
			return true
		}
	}
	return false
}

const responsesWebsocketCanonicalOverloadMessage = "Our servers are currently overloaded. Please try again later."

const responsesWebsocketCanonicalOverloadBody = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"}}`

func isResponsesWebsocketAllCoolingOverloadError(err error) bool {
	if err == nil || !coreauth.HasTrustedRetryDeadline(err) {
		return false
	}
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil ||
		!strings.EqualFold(strings.TrimSpace(authErr.Code), "auth_unavailable") {
		return false
	}
	for cur := errors.Unwrap(err); cur != nil; cur = errors.Unwrap(cur) {
		if candidate := responsesWebsocketErrorBody(cur); isResponsesWebsocketOverloadJSONBody(candidate) {
			return true
		}
		var innerAuthErr *coreauth.Error
		if errors.As(cur, &innerAuthErr) && innerAuthErr != nil {
			if msg := strings.TrimSpace(innerAuthErr.Message); isResponsesWebsocketOverloadJSONBody(msg) {
				return true
			}
		}
	}
	return false
}

func isResponsesWebsocketOverloadError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil || errMsg.Error == nil {
		return false
	}
	if isResponsesWebsocketOverloadJSONBody(responsesWebsocketErrorBody(errMsg.Error)) {
		return true
	}
	return isResponsesWebsocketAllCoolingOverloadError(errMsg.Error)
}

func responsesWebsocketOverloadCloseReason(errMsg *interfaces.ErrorMessage, payload []byte) string {
	if errMsg != nil && isResponsesWebsocketAllCoolingOverloadError(errMsg.Error) {
		return responsesWebsocketCanonicalOverloadMessage
	}
	if len(payload) > 0 && gjson.ValidBytes(payload) {
		if msg := strings.TrimSpace(gjson.GetBytes(payload, "error.message").String()); msg != "" {
			return msg
		}
	}
	if errMsg != nil && errMsg.Error != nil {
		body := responsesWebsocketErrorBody(errMsg.Error)
		if body != "" && gjson.Valid(body) {
			for _, path := range []string{"error.message", "response.error.message", "body.error.message", "message"} {
				if msg := strings.TrimSpace(gjson.Get(body, path).String()); msg != "" {
					return msg
				}
			}
		}
	}
	return "server is overloaded"
}

func isResponsesWebsocketQuotaOrCooldownError(err error) bool {
	if err == nil {
		return false
	}
	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mcm modelCooldownMarker
	if errors.As(err, &mcm) && mcm != nil && mcm.IsModelCooldown() {
		return true
	}
	var authErr *coreauth.Error
	if errors.As(err, &authErr) && authErr != nil && strings.EqualFold(strings.TrimSpace(authErr.Code), "model_cooldown") {
		return true
	}
	body := strings.TrimSpace(err.Error())
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	if body == "" || !gjson.Valid(body) {
		return false
	}
	for _, path := range []string{"error.type", "type", "error_type", "response.error.type", "response.error_type", "body.error.type", "body.error_type"} {
		switch strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String())) {
		case "usage_limit_reached", "model_cooldown":
			return true
		}
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		switch strings.ToLower(strings.TrimSpace(gjson.Get(body, path).String())) {
		case "usage_limit_reached", "model_cooldown", "subscription_sharing_usage_limit_exceeded":
			return true
		}
	}
	return false
}

func isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload []byte) bool {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return false
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(payload, path).String()), "subscription_sharing_usage_limit_exceeded") {
			return true
		}
	}
	return false
}

func writeResponsesWebsocketTerminalError(
	writer *responsesWebsocketWriter,
	wsTimelineLog websocketTimelineAppender,
	errMsg *interfaces.ErrorMessage,
	payload []byte,
) ([]byte, bool, error) {
	if !shouldExposeResponsesUpstreamError(errMsg) {
		// Keep the upstream reason in the request-log timeline even though the client
		// only observes a closed connection, otherwise silent failures are
		// undiagnosable after the fact.
		if wsTimelineLog != nil && errMsg != nil {
			appendWebsocketTimelineDisconnect(wsTimelineLog, errMsg.Error, time.Now())
		}
		_, errClose := writer.closeWithoutError()
		if errClose != nil {
			return nil, false, errClose
		}
		return nil, false, websocket.ErrCloseSent
	}

	isOverload := isResponsesWebsocketOverloadError(errMsg)
	if len(payload) == 0 {
		var errBuild error
		payload, errBuild = buildResponsesWebsocketErrorPayload(errMsg)
		if errBuild != nil {
			if isOverload {
				_, _ = writer.closeWithCloseFrame(websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, nil))
			} else {
				_, _ = writer.closeWithoutError()
			}
			return nil, false, errBuild
		}
	} else if normalizedPayload, errNorm := normalizeResponsesWebsocketErrorPayload(payload, errMsg); errNorm == nil {
		payload = normalizedPayload
	}

	var wrote bool
	var errClose error
	if isOverload {
		wrote, errClose = writer.closeWithPayloadAndCloseFrame(payload, websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, payload))
	} else {
		wrote, errClose = writer.closeWithPayload(payload)
	}
	if wrote && wsTimelineLog != nil {
		wsTimelineLog.Append("response", payload, time.Now())
	}
	if errClose != nil {
		return payload, wrote, errClose
	}
	return payload, wrote, websocket.ErrCloseSent
}

func shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg *interfaces.ErrorMessage) bool {
	switch responsesWebsocketErrorStatus(errMsg) {
	case http.StatusUnauthorized, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func shouldReleaseResponsesWebsocketPinnedAuth(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	switch responsesWebsocketErrorStatus(errMsg) {
	case http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusTooManyRequests,
		http.StatusRequestTimeout,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
	}
	if errMsg.Error != nil {
		msg := strings.ToLower(errMsg.Error.Error())
		switch {
		case strings.Contains(msg, "stream closed before response.completed"),
			strings.Contains(msg, "previous_response_not_found"),
			strings.Contains(msg, "ws_failed"),
			strings.Contains(msg, "upstream stream closed before first payload"),
			strings.Contains(msg, "empty_stream"):
			return true
		}
	}
	return false
}

func collectResponsesWebsocketOutputItem(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback *[][]byte) {
	if gjson.GetBytes(payload, "type").String() != "response.output_item.done" {
		return
	}
	item := gjson.GetBytes(payload, "item")
	if !item.Exists() || !item.IsObject() {
		return
	}
	outputIndex := gjson.GetBytes(payload, "output_index")
	if outputIndex.Exists() {
		outputItemsByIndex[outputIndex.Int()] = bytes.Clone([]byte(item.Raw))
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, bytes.Clone([]byte(item.Raw)))
}

func restoreResponsesWebsocketCompletionOutput(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	output := gjson.GetBytes(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		reconciledOutput, changed := reconcileResponsesWebsocketCompletionToolCalls(output, outputItemsByIndex, outputItemsFallback)
		if !changed {
			return payload
		}
		restored, errSet := sjson.SetRawBytes(payload, "response.output", reconciledOutput)
		if errSet != nil {
			return payload
		}
		return restored
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return payload
	}

	restored, errSet := sjson.SetRawBytes(payload, "response.output", responseCompletedOutputFromPayload(payload, outputItemsByIndex, outputItemsFallback))
	if errSet != nil {
		return payload
	}
	return restored
}

func reconcileResponsesWebsocketCompletionToolCalls(output gjson.Result, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) ([]byte, bool) {
	collectedToolCalls := make(map[string]json.RawMessage)
	recordCollectedToolCall := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		collectedToolCalls[callID] = append(json.RawMessage(nil), raw...)
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})
	for _, index := range indexes {
		recordCollectedToolCall(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		recordCollectedToolCall(item)
	}
	if len(collectedToolCalls) == 0 {
		return nil, false
	}

	items := output.Array()
	reconciled := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		raw := json.RawMessage(item.Raw)
		if isResponsesToolCallType(item.Get("type").String()) {
			callID := strings.TrimSpace(item.Get("call_id").String())
			if collected, ok := collectedToolCalls[callID]; ok && !bytes.Equal(raw, collected) {
				raw = collected
				changed = true
			}
		}
		reconciled = append(reconciled, raw)
	}
	if !changed {
		return nil, false
	}

	marshaledOutput, errMarshal := json.Marshal(reconciled)
	if errMarshal != nil {
		return nil, false
	}
	return marshaledOutput, true
}

func isCompleteResponsesWebsocketToolCall(item gjson.Result) bool {
	if !item.Exists() || !item.IsObject() {
		return false
	}
	callID := item.Get("call_id")
	name := item.Get("name")
	if callID.Type != gjson.String || strings.TrimSpace(callID.String()) == "" || name.Type != gjson.String || strings.TrimSpace(name.String()) == "" {
		return false
	}

	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call":
		arguments := item.Get("arguments")
		return arguments.Exists() && arguments.Type == gjson.String
	case "custom_tool_call":
		input := item.Get("input")
		return input.Exists() && input.Type == gjson.String
	default:
		return false
	}
}

func responseCompletedOutputFromPayload(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	output := gjson.GetBytes(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		return bytes.Clone([]byte(output.Raw))
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return []byte("[]")
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})

	items := make([]json.RawMessage, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	appendCollectedItem := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if isResponsesToolCallType(item.Get("type").String()) && !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		items = append(items, append(json.RawMessage(nil), raw...))
	}
	for _, index := range indexes {
		appendCollectedItem(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		appendCollectedItem(item)
	}

	marshaledOutput, errMarshal := json.Marshal(items)
	if errMarshal != nil {
		return []byte("[]")
	}
	return marshaledOutput
}

func responseCompletedIDFromPayload(payload []byte) string {
	return strings.TrimSpace(gjson.GetBytes(payload, "response.id").String())
}

func recordPendingToolCallIDsFromPayload(pending map[string]struct{}, payload []byte) {
	if pending == nil || len(payload) == 0 {
		return
	}
	updatePendingToolCallIDsFromItem(pending, gjson.GetBytes(payload, "item"))
	output := gjson.GetBytes(payload, "response.output")
	if output.IsArray() {
		for _, item := range output.Array() {
			updatePendingToolCallIDsFromItem(pending, item)
		}
	}
}

func updatePendingToolCallIDsFromItem(pending map[string]struct{}, item gjson.Result) {
	if pending == nil || !item.Exists() {
		return
	}
	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call", "custom_tool_call":
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		pending[callID] = struct{}{}
	case "function_call_output", "custom_tool_call_output":
		callID := strings.TrimSpace(item.Get("call_id").String())
		if callID != "" {
			delete(pending, callID)
		}
	}
}

func sortedStringSet(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func websocketJSONPayloadsFromChunk(chunk []byte) [][]byte {
	payloads := make([][]byte, 0, 2)
	lines := bytes.Split(chunk, []byte("\n"))
	for i := range lines {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || bytes.HasPrefix(line, []byte("event:")) {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(line[len("data:"):])
		}
		if len(line) == 0 || bytes.Equal(line, []byte(wsDoneMarker)) {
			continue
		}
		if json.Valid(line) {
			payloads = append(payloads, bytes.Clone(line))
		}
	}

	if len(payloads) > 0 {
		return payloads
	}

	trimmed := bytes.TrimSpace(chunk)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte(wsDoneMarker)) && json.Valid(trimmed) {
		payloads = append(payloads, bytes.Clone(trimmed))
	}
	return payloads
}

func buildResponsesWebsocketErrorPayload(errMsg *interfaces.ErrorMessage) ([]byte, error) {
	status := http.StatusInternalServerError
	errText := http.StatusText(status)
	if errMsg != nil {
		if code := responsesWebsocketErrorStatus(errMsg); code > 0 {
			status = code
			errText = http.StatusText(status)
		}
		if isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) && (status <= 0 || status >= http.StatusInternalServerError) {
			status = http.StatusTooManyRequests
			errText = http.StatusText(status)
		}
		if errMsg.Error != nil && strings.TrimSpace(errMsg.Error.Error()) != "" {
			errText = errMsg.Error.Error()
		}
	}

	var errCause error
	if errMsg != nil {
		errCause = errMsg.Error
	}
	body := handlers.BuildErrorResponseBodyWithError(status, errText, errCause)
	if isResponsesWebsocketAllCoolingOverloadError(errCause) {
		// Return a canonical sanitized overload error object rather than copying
		// a raw historical error payload captured from another caller's request.
		body = []byte(responsesWebsocketCanonicalOverloadBody)
	}
	payload := []byte(`{}`)
	var errSet error
	payload, errSet = sjson.SetBytes(payload, "type", wsEventTypeError)
	if errSet != nil {
		return nil, errSet
	}
	payload, errSet = sjson.SetBytes(payload, "status", status)
	if errSet != nil {
		return nil, errSet
	}

	trustedDeadline := false
	var safeHeaders http.Header
	if errMsg != nil {
		headers := []byte(`{}`)
		hasHeaders := false
		seenHeaders := make(map[string]struct{})
		trustedDeadline = coreauth.HasTrustedRetryDeadline(errMsg.Error)
		safeHeaders = coreauth.SafeResponseHeaders(errMsg.Error)
		addHeader := func(key, value string, skipTrustedRetryAfter bool) error {
			key = strings.TrimSpace(key)
			value = strings.TrimSpace(value)
			if key == "" || value == "" {
				return nil
			}
			canonical := http.CanonicalHeaderKey(key)
			if skipTrustedRetryAfter && trustedDeadline && isResponsesWebsocketRetryAfterHeader(canonical) {
				return nil
			}
			if _, exists := seenHeaders[canonical]; exists {
				return nil
			}
			headerPath := strings.ReplaceAll(strings.ReplaceAll(key, `\\`, `\\\\`), ".", `\\.`)
			var errSetHeader error
			headers, errSetHeader = sjson.SetBytes(headers, headerPath, value)
			if errSetHeader != nil {
				return errSetHeader
			}
			seenHeaders[canonical] = struct{}{}
			hasHeaders = true
			return nil
		}
		for key, values := range safeHeaders {
			if len(values) == 0 {
				continue
			}
			if errSet := addHeader(key, values[0], false); errSet != nil {
				return nil, errSet
			}
		}
		for key, values := range errMsg.Addon {
			if len(values) == 0 {
				continue
			}
			if errSet := addHeader(key, values[0], true); errSet != nil {
				return nil, errSet
			}
		}
		if len(body) > 0 && json.Valid(body) {
			var errHeader error
			for _, path := range []string{"headers", "error.headers", "response.error.headers"} {
				headersNode := gjson.GetBytes(body, path)
				if !headersNode.Exists() || !headersNode.IsObject() {
					continue
				}
				headersNode.ForEach(func(key, value gjson.Result) bool {
					name := strings.TrimSpace(key.String())
					if !isResponsesWebsocketRetryAfterHeader(http.CanonicalHeaderKey(name)) {
						return true
					}
					var val string
					switch value.Type {
					case gjson.String:
						val = value.String()
					case gjson.Number, gjson.True, gjson.False:
						val = value.Raw
					default:
						return true
					}
					if errSet := addHeader(name, val, true); errSet != nil {
						errHeader = errSet
						return false
					}
					return true
				})
				if errHeader != nil {
					return nil, errHeader
				}
			}
		}
		if hasHeaders {
			payload, errSet = sjson.SetRawBytes(payload, "headers", headers)
			if errSet != nil {
				return nil, errSet
			}
		}
	}

	if len(body) > 0 && json.Valid(body) {
		if errObjBytes, ok := extractResponsesWebsocketErrorObject(body); ok {
			payload, errSet = sjson.SetRawBytes(payload, "error", errObjBytes)
			if errSet != nil {
				return nil, errSet
			}
			if trustedDeadline {
				payload, errSet = reconcileResponsesWebsocketErrorRetryAfter(payload, errObjBytes, safeHeaders)
				if errSet != nil {
					return nil, errSet
				}
			}
			payload, errSet = normalizeResponsesWebsocketErrorCode(payload, errObjBytes)
			if errSet != nil {
				return nil, errSet
			}
		}
	}

	if !gjson.GetBytes(payload, "error").Exists() {
		payload, errSet = sjson.SetBytes(payload, "error.type", "server_error")
		if errSet != nil {
			return nil, errSet
		}
		payload, errSet = sjson.SetBytes(payload, "error.message", errText)
		if errSet != nil {
			return nil, errSet
		}
	}

	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if errMsg != nil && errors.As(errMsg.Error, &turnErr) && turnErr.EventID != "" {
		payload, errSet = sjson.SetBytes(payload, "error.event_id", turnErr.EventID)
		if errSet != nil {
			return nil, errSet
		}
	}
	return payload, nil
}

func isResponsesWebsocketRetryAfterHeader(canonical string) bool {
	return canonical == "Retry-After" || canonical == "Retry-After-Ms"
}

func responsesWebsocketTrustedHeaderValue(headers http.Header, canonicalTarget string) string {
	if len(headers) == 0 {
		return ""
	}
	if val := strings.TrimSpace(headers.Get(canonicalTarget)); val != "" {
		return val
	}
	for key, values := range headers {
		if len(values) == 0 || http.CanonicalHeaderKey(strings.TrimSpace(key)) != canonicalTarget {
			continue
		}
		if val := strings.TrimSpace(values[0]); val != "" {
			return val
		}
	}
	return ""
}

// reconcileResponsesWebsocketErrorRetryAfter reconciles nested Retry-After
// and Retry-After-Ms entries inside the copied error.headers object with the
// pool's trusted retry decision so downstream clients (such as Codex CLI) do
// not observe stale single-credential backoff hints after pool reconciliation.
func reconcileResponsesWebsocketErrorRetryAfter(payload []byte, errObjRaw []byte, trusted http.Header) ([]byte, error) {
	headersNode := gjson.GetBytes(errObjRaw, "headers")
	if !headersNode.Exists() || !headersNode.IsObject() {
		return payload, nil
	}
	var staleKeys []string
	remaining := 0
	headersNode.ForEach(func(key, _ gjson.Result) bool {
		name := key.String()
		if isResponsesWebsocketRetryAfterHeader(http.CanonicalHeaderKey(strings.TrimSpace(name))) {
			staleKeys = append(staleKeys, name)
		} else {
			remaining++
		}
		return true
	})
	if len(staleKeys) == 0 {
		return payload, nil
	}

	retryAfter := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After")
	retryAfterMs := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After-Ms")
	if remaining == 0 && retryAfter == "" && retryAfterMs == "" {
		return sjson.DeleteBytes(payload, "error.headers")
	}

	var errEdit error
	for _, name := range staleKeys {
		payload, errEdit = sjson.DeleteBytes(payload, "error.headers."+escapeResponsesWebsocketJSONPathKey(name))
		if errEdit != nil {
			return nil, errEdit
		}
	}
	if retryAfter != "" {
		payload, errEdit = sjson.SetBytes(payload, "error.headers.retry-after", retryAfter)
		if errEdit != nil {
			return nil, errEdit
		}
	}
	if retryAfterMs != "" {
		payload, errEdit = sjson.SetBytes(payload, "error.headers.retry-after-ms", retryAfterMs)
		if errEdit != nil {
			return nil, errEdit
		}
	}
	return payload, nil
}

// escapeResponsesWebsocketJSONPathKey escapes a literal object key for use as
// one sjson path component.
func escapeResponsesWebsocketJSONPathKey(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch r {
		case '\\', '.', '*', '?', '|', '#', '@', '!', '=', '<', '>', '%', ':':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// extractResponsesWebsocketErrorObject extracts an error JSON object from an
// upstream error body, unwrapping Google-style single-element arrays when needed.
func extractResponsesWebsocketErrorObject(body []byte) ([]byte, bool) {
	errorNode := gjson.GetBytes(body, "error")
	if errorNode.Exists() {
		if errorNode.IsObject() {
			return []byte(errorNode.Raw), true
		}
		return nil, false
	}
	root := gjson.ParseBytes(body)
	if root.IsObject() {
		return body, true
	}
	if root.IsArray() && len(root.Array()) == 1 {
		firstError := gjson.GetBytes(body, "0.error")
		if firstError.Exists() && firstError.IsObject() {
			return []byte(firstError.Raw), true
		}
	}
	return nil, false
}

// resolvedResponsesWebsocketErrorCode inspects an error object's code field and
// returns whether it must be rewritten to conform to the OpenAI Responses
// WebSocket schema (string or null), along with the replacement string (empty
// means the field should be deleted).
func resolvedResponsesWebsocketErrorCode(errObjRaw []byte) (string, bool) {
	codeNode := gjson.GetBytes(errObjRaw, "code")
	if !codeNode.Exists() || codeNode.Type == gjson.String || codeNode.Type == gjson.Null {
		return "", false
	}

	statusNode := gjson.GetBytes(errObjRaw, "status")
	if statusNode.Type == gjson.String {
		if statusStr := strings.TrimSpace(statusNode.String()); statusStr != "" {
			return statusStr, true
		}
	}
	if codeNode.Type == gjson.Number || codeNode.Type == gjson.True || codeNode.Type == gjson.False {
		return strings.TrimSpace(codeNode.Raw), true
	}
	return "", true
}

// normalizeResponsesWebsocketErrorCode rewrites error.code on the outer
// payload so it conforms to the string-or-null schema.
func normalizeResponsesWebsocketErrorCode(payload []byte, errObjRaw []byte) ([]byte, error) {
	normalizedCode, needsRewrite := resolvedResponsesWebsocketErrorCode(errObjRaw)
	if !needsRewrite {
		return payload, nil
	}
	if normalizedCode != "" {
		return sjson.SetBytes(payload, "error.code", normalizedCode)
	}
	return sjson.DeleteBytes(payload, "error.code")
}

// normalizeResponsesWebsocketErrorPayload normalizes a terminal error frame
// before it is written downstream: it promotes response.failed's
// response.error into a top-level error event, forces status 429 on
// subscription sharing usage limit frames, and rewrites error.code so it
// conforms to the string-or-null schema.
func normalizeResponsesWebsocketErrorPayload(payload []byte, errMsg *interfaces.ErrorMessage) ([]byte, error) {
	if len(payload) == 0 || !json.Valid(payload) {
		return payload, nil
	}
	errorNode := gjson.GetBytes(payload, "error")
	var rawErr []byte
	promotedFromResponse := false
	if errorNode.Exists() && errorNode.IsObject() {
		rawErr = []byte(errorNode.Raw)
	} else if respErrorNode := gjson.GetBytes(payload, "response.error"); respErrorNode.Exists() && respErrorNode.IsObject() {
		rawErr = []byte(respErrorNode.Raw)
		promotedFromResponse = true
	} else if isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload) {
		return buildResponsesWebsocketErrorPayload(errMsg)
	} else {
		return payload, nil
	}
	needsStatus429 := isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload) &&
		int(gjson.GetBytes(payload, "status").Int()) != http.StatusTooManyRequests
	_, needsCodeRewrite := resolvedResponsesWebsocketErrorCode(rawErr)
	if !needsCodeRewrite && !promotedFromResponse && !needsStatus429 {
		return payload, nil
	}
	var errSet error
	if promotedFromResponse {
		if payload, errSet = sjson.SetBytes(payload, "type", wsEventTypeError); errSet != nil {
			return nil, errSet
		}
		if payload, errSet = sjson.DeleteBytes(payload, "response"); errSet != nil {
			return nil, errSet
		}
		if payload, errSet = sjson.SetRawBytes(payload, "error", rawErr); errSet != nil {
			return nil, errSet
		}
	}
	if needsStatus429 {
		if payload, errSet = sjson.SetBytes(payload, "status", http.StatusTooManyRequests); errSet != nil {
			return nil, errSet
		}
	} else if promotedFromResponse && int(gjson.GetBytes(payload, "status").Int()) <= 0 && errMsg != nil && errMsg.StatusCode > 0 {
		if payload, errSet = sjson.SetBytes(payload, "status", errMsg.StatusCode); errSet != nil {
			return nil, errSet
		}
	}
	if needsCodeRewrite {
		return normalizeResponsesWebsocketErrorCode(payload, rawErr)
	}
	return payload, nil
}

func writeResponsesWebsocketError(writer *responsesWebsocketWriter, wsTimelineLog websocketTimelineAppender, errMsg *interfaces.ErrorMessage) ([]byte, error) {
	payload, errBuild := buildResponsesWebsocketErrorPayload(errMsg)
	if errBuild != nil {
		return nil, errBuild
	}
	return payload, writeResponsesWebsocketPayload(writer, wsTimelineLog, payload, time.Now())
}

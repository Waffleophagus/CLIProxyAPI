package handlers

import (
	"bytes"
	stdctx "context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/context"
)

// ExecuteStreamWithAuthManager executes a streaming request via the core auth manager.
// This path is the only supported execution route.
// The returned http.Header carries upstream response headers captured before streaming begins.
func (h *BaseAPIHandler) ExecuteStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManager(ctx, handlerType, modelName, rawJSON, alt, false)
}

// ExecutionPoolTarget holds the resolved execution route and candidate
// eligibility inputs so concurrent handlers can inspect pool availability
// against the exact execution target without re-reading gin.Context.
type ExecutionPoolTarget struct {
	Ctx       context.Context
	Providers []string
	Model     string
	Options   coreexecutor.Options
}

type executionPoolTargetCallbackContextKey struct{}

// WithExecutionPoolTargetCallback registers a callback invoked once stream
// execution has completed model routing and before-auth request interception,
// immediately before calling AuthManager.ExecuteStream.
func WithExecutionPoolTargetCallback(ctx context.Context, cb func(ExecutionPoolTarget)) context.Context {
	if ctx == nil || cb == nil {
		return ctx
	}
	return context.WithValue(ctx, executionPoolTargetCallbackContextKey{}, cb)
}

func notifyExecutionPoolTarget(ctx context.Context, target ExecutionPoolTarget) {
	if ctx == nil {
		return
	}
	if cb, _ := ctx.Value(executionPoolTargetCallbackContextKey{}).(func(ExecutionPoolTarget)); cb != nil {
		cb(target)
	}
}

func cloneExecutionPoolOptions(opts coreexecutor.Options) coreexecutor.Options {
	cloned := opts
	cloned.Headers = cloneHeader(opts.Headers)
	if opts.Query != nil {
		queryCopy := make(url.Values, len(opts.Query))
		for k, vals := range opts.Query {
			queryCopy[k] = append([]string(nil), vals...)
		}
		cloned.Query = queryCopy
	}
	if opts.Metadata != nil {
		metaCopy := maps.Clone(opts.Metadata)
		delete(metaCopy, coreexecutor.PinnedAuthMetadataKey)
		delete(metaCopy, coreauth.ExcludedAuthIDsMetadataKey)
		delete(metaCopy, coreexecutor.ExecutionSessionMetadataKey)
		delete(metaCopy, coreexecutor.SelectedAuthCallbackMetadataKey)
		delete(metaCopy, coreexecutor.FinalizedResponseFormatCallbackMetadataKey)
		cloned.Metadata = metaCopy
	}
	cloned.WebSocketResponseObserver = nil
	return cloned
}

// ResolveExecutionPoolTarget resolves the execution providers, normalized model,
// and candidate-eligibility options for modelName using the same route logic as
// stream execution.
func (h *BaseAPIHandler) ResolveExecutionPoolTarget(ctx context.Context, handlerType, modelName string, rawJSON []byte) (ExecutionPoolTarget, bool) {
	if h == nil || h.AuthManager == nil {
		return ExecutionPoolTarget{}, false
	}
	originalRequestedModel := modelName
	execOptions := modelExecutionOptions{
		AllowSpeechModel: isModelExecutionSpeechProtocol(handlerType),
	}
	providers, normalizedModel, errMsg := h.providersForExecution(modelName, originalRequestedModel, false, execOptions)
	if errMsg != nil {
		return ExecutionPoolTarget{}, false
	}
	reqMeta := requestExecutionMetadata(ctx)
	delete(reqMeta, coreexecutor.PinnedAuthMetadataKey)
	delete(reqMeta, coreexecutor.ExecutionSessionMetadataKey)
	delete(reqMeta, coreexecutor.SelectedAuthCallbackMetadataKey)
	delete(reqMeta, coreexecutor.FinalizedResponseFormatCallbackMetadataKey)
	reqMeta[coreexecutor.RequestedModelMetadataKey] = originalRequestedModel
	setReasoningEffortMetadata(reqMeta, handlerType, normalizedModel, rawJSON)
	setServiceTierMetadata(reqMeta, rawJSON)
	setGenerateMetadata(reqMeta, rawJSON)
	originalRequest := rawJSON
	if ctxOriginal := originalRequestFromContext(ctx); len(ctxOriginal) > 0 {
		originalRequest = ctxOriginal
	}
	responseProtocol := modelExecutionResponseProtocol(handlerType, handlerType)
	opts := coreexecutor.Options{
		Stream:          true,
		OriginalRequest: originalRequest,
		SourceFormat:    sdktranslator.FromString(handlerType),
		ResponseFormat:  sdktranslator.FromString(responseProtocol),
		Headers:         modelExecutionHeaders(ctx, nil),
		Query:           modelExecutionQuery(ctx, nil),
		Metadata:        reqMeta,
	}
	ctx = enrichContextWithSessionHierarchy(ctx, opts.Headers, rawJSON, opts.Metadata)
	return ExecutionPoolTarget{
		Ctx:       ctx,
		Providers: providers,
		Model:     normalizedModel,
		Options:   opts,
	}, true
}

// HasAlternativeExecutionTarget reports whether an alternative credential other
// than excludedAuthID can serve a replayed request for modelName.
func (h *BaseAPIHandler) HasAlternativeExecutionTarget(ctx context.Context, handlerType, modelName string, rawJSON []byte, excludedAuthID string) bool {
	target, ok := h.ResolveExecutionPoolTarget(ctx, handlerType, modelName, rawJSON)
	if !ok {
		return false
	}
	return h.AuthManager.HasAlternativeTargetForModel(target.Ctx, target.Providers, target.Model, target.Options, excludedAuthID)
}

// ExecuteImageStreamWithAuthManager executes a streaming OpenAI-compatible image endpoint request.
func (h *BaseAPIHandler) ExecuteImageStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManager(ctx, handlerType, modelName, rawJSON, alt, true)
}

func (h *BaseAPIHandler) executeStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string, allowImageModel bool) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManagerFormats(ctx, handlerType, handlerType, modelName, rawJSON, alt, allowImageModel, modelExecutionOptions{})
}

func streamErrorChannel(errMsg *interfaces.ErrorMessage) <-chan *interfaces.ErrorMessage {
	errChan := make(chan *interfaces.ErrorMessage, 1)
	errChan <- errMsg
	close(errChan)
	return errChan
}

func (h *BaseAPIHandler) executeStreamWithAuthManagerFormats(ctx context.Context, entryProtocol, exitProtocol, modelName string, rawJSON []byte, alt string, allowImageModel bool, execOptions modelExecutionOptions) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	originalRequestedModel := modelName
	// Speech-only models are reachable solely through the speech entry protocol.
	execOptions.AllowSpeechModel = isModelExecutionSpeechProtocol(entryProtocol)
	responseProtocol := modelExecutionResponseProtocol(entryProtocol, exitProtocol)
	providers, normalizedModel, errMsg := h.providersForExecution(modelName, originalRequestedModel, allowImageModel, execOptions)
	if errMsg != nil {
		return nil, nil, streamErrorChannel(errMsg)
	}
	reqMeta := requestExecutionMetadata(ctx)
	if execOptions.Path != "" {
		reqMeta[coreexecutor.RequestPathMetadataKey] = execOptions.Path
	}
	reqMeta[coreexecutor.RequestedModelMetadataKey] = originalRequestedModel
	addAuthSelectionModelMetadata(reqMeta, execOptions.AuthSelectionModel)
	setReasoningEffortMetadata(reqMeta, entryProtocol, normalizedModel, rawJSON)
	setServiceTierMetadata(reqMeta, rawJSON)
	setGenerateMetadata(reqMeta, rawJSON)
	payload := rawJSON
	if len(payload) == 0 {
		payload = nil
	}
	req := coreexecutor.Request{
		Model:   normalizedModel,
		Payload: payload,
	}
	originalRequest := rawJSON
	if ctxOriginal := originalRequestFromContext(ctx); len(ctxOriginal) > 0 {
		originalRequest = ctxOriginal
	}
	opts := coreexecutor.Options{
		Stream:          true,
		Alt:             alt,
		OriginalRequest: originalRequest,
		SourceFormat:    sdktranslator.FromString(entryProtocol),
		ResponseFormat:  sdktranslator.FromString(responseProtocol),
		Headers:         modelExecutionHeaders(ctx, execOptions.Headers),
		Query:           modelExecutionQuery(ctx, execOptions.Query),
	}
	opts.Metadata = reqMeta
	ctx = enrichContextWithSessionHierarchy(ctx, opts.Headers, req.Payload, opts.Metadata)
	notifyExecutionPoolTarget(ctx, ExecutionPoolTarget{
		Ctx:       stdctx.WithoutCancel(ctx),
		Providers: append([]string(nil), providers...),
		Model:     normalizedModel,
		Options:   cloneExecutionPoolOptions(opts),
	})
	streamResult, err := h.AuthManager.ExecuteStream(ctx, providers, req, opts)
	if err != nil {
		err = enrichAuthSelectionError(err, providers, normalizedModel)
		return nil, nil, streamErrorChannel(executionErrorMessage(err))
	}
	if streamResult == nil {
		return nil, nil, streamErrorChannel(&interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: fmt.Errorf("auth manager returned nil stream")})
	}
	passthroughHeadersEnabled := PassthroughHeadersEnabled(h.CurrentConfig())
	// Resolve bootstrap retries before returning so the returned header snapshot
	// is never modified by the stream goroutine.
	rawStreamHeaders := cloneHeader(streamResult.Headers)
	chunks := streamResult.Chunks
	if chunks == nil {
		closed := make(chan coreexecutor.StreamChunk)
		close(closed)
		chunks = closed
	}
	streamClosedBeforeRead := false
	streamCanceledBeforeRead := false

	var responseSSEValidator *sseJSONValidationState
	if responseProtocol == "openai-response" {
		responseSSEValidator = &sseJSONValidationState{}
	}

	transformStreamPayload := func(payload []byte) ([]byte, bool, *interfaces.ErrorMessage) {
		payload = cloneBytes(payload)
		if responseSSEValidator != nil {
			validatedPayload, errValidate := responseSSEValidator.AddChunk(payload)
			if errValidate != nil {
				return nil, false, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate}
			}
			payload = validatedPayload
			if len(payload) == 0 {
				return nil, false, nil
			}
		}
		return payload, true, nil
	}

	var bootstrapPayload []byte
	var bootstrapStreamErr error
	var bootstrapErr *interfaces.ErrorMessage
	readInitialStreamChunks := func() {
		for {
			chunk, ok, canceled := nextStreamChunk(ctx, nil, chunks)
			if canceled {
				streamCanceledBeforeRead = true
				return
			}
			if !ok {
				streamClosedBeforeRead = true
				return
			}
			if chunk.Err != nil {
				bootstrapStreamErr = chunk.Err
				return
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			payload, deliverable, errMsg := transformStreamPayload(chunk.Payload)
			if errMsg != nil {
				bootstrapErr = errMsg
				return
			}
			if !deliverable {
				continue
			}
			bootstrapPayload = payload
			return
		}
	}

	bootstrapEligible := func(err error) bool {
		// A terminal auth failure cannot recover by replaying, and a truncated
		// stream was already submitted upstream, so replaying would duplicate it.
		if coreauth.IsTerminalAuthError(err) || coreauth.IsStreamTruncatedError(err) {
			return false
		}
		status := statusFromError(err)
		if status == 0 {
			return true
		}
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired,
			http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		default:
			return status >= http.StatusInternalServerError
		}
	}

	maxBootstrapRetries := StreamingBootstrapRetries(h.CurrentConfig())
	for bootstrapRetries := 0; !streamCanceledBeforeRead; {
		readInitialStreamChunks()
		if streamCanceledBeforeRead || bootstrapErr != nil || bootstrapStreamErr == nil {
			break
		}
		if bootstrapRetries >= maxBootstrapRetries || !bootstrapEligible(bootstrapStreamErr) {
			bootstrapErr = executionErrorMessage(bootstrapStreamErr)
			break
		}
		bootstrapRetries++
		retryResult, retryErr := h.AuthManager.ExecuteStream(ctx, providers, req, opts)
		if retryErr != nil {
			originalBootstrapErr := executionErrorMessage(bootstrapStreamErr)
			if isAuthSelectionUnavailable(retryErr) && originalBootstrapErr.StatusCode >= http.StatusInternalServerError {
				bootstrapErr = originalBootstrapErr
			} else {
				bootstrapErr = executionErrorMessage(enrichAuthSelectionError(retryErr, providers, normalizedModel))
			}
			break
		}
		if retryResult == nil {
			bootstrapErr = executionErrorMessage(fmt.Errorf("auth manager returned nil stream"))
			break
		}
		rawStreamHeaders = cloneHeader(retryResult.Headers)
		streamClosedBeforeRead = false
		bootstrapStreamErr = nil
		bootstrapPayload = nil
		if responseSSEValidator != nil {
			responseSSEValidator = &sseJSONValidationState{}
		}
		chunks = retryResult.Chunks
		if chunks == nil {
			closed := make(chan coreexecutor.StreamChunk)
			close(closed)
			chunks = closed
		}
	}

	upstreamHeaders := downstreamHeadersFromExecutor(rawStreamHeaders, passthroughHeadersEnabled)
	if upstreamHeaders == nil && passthroughHeadersEnabled {
		upstreamHeaders = make(http.Header)
	}
	dataChan := make(chan []byte)
	errChan := make(chan *interfaces.ErrorMessage, 1)

	go func() {
		defer close(dataChan)
		defer close(errChan)
		if streamCanceledBeforeRead {
			return
		}

		sendErr := func(msg *interfaces.ErrorMessage) bool {
			if ctx == nil {
				errChan <- msg
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case errChan <- msg:
				return true
			}
		}

		sendData := func(chunk []byte) bool {
			if ctx == nil {
				dataChan <- chunk
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case dataChan <- chunk:
				return true
			}
		}

		if bootstrapErr != nil {
			_ = sendErr(bootstrapErr)
			return
		}

		if bootstrapPayload != nil {
			if okSendData := sendData(bootstrapPayload); !okSendData {
				return
			}
		}
		for {
			chunk, ok, canceled := nextStreamChunk(ctx, &streamClosedBeforeRead, chunks)
			if canceled {
				return
			}
			if !ok {
				if responseSSEValidator != nil {
					if errValidate := responseSSEValidator.Finish(); errValidate != nil {
						_ = sendErr(&interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate})
					}
				}
				return
			}
			if chunk.Err != nil {
				_ = sendErr(executionErrorMessage(chunk.Err))
				return
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			payload, deliverable, errMsg := transformStreamPayload(chunk.Payload)
			if errMsg != nil {
				_ = sendErr(errMsg)
				return
			}
			if !deliverable {
				continue
			}
			if okSendData := sendData(payload); !okSendData {
				return
			}
		}
	}()
	return dataChan, upstreamHeaders, errChan
}

type sseJSONValidationState struct {
	pending        []byte
	pendingErr     error
	prevEndsWithCR bool
}

func (s *sseJSONValidationState) AddChunk(chunk []byte) ([]byte, error) {
	if s.pendingErr != nil {
		errPending := s.pendingErr
		s.pendingErr = nil
		return nil, errPending
	}
	if len(chunk) == 0 {
		return nil, nil
	}
	if s.prevEndsWithCR {
		if chunk[0] == '\n' {
			chunk = chunk[1:]
		}
		s.prevEndsWithCR = false
	}
	if len(chunk) == 0 {
		return nil, nil
	}
	endsWithCR := chunk[len(chunk)-1] == '\r'
	chunk = bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
	chunk = bytes.ReplaceAll(chunk, []byte("\r"), []byte("\n"))
	s.prevEndsWithCR = endsWithCR
	if len(s.pending) > 0 && !bytes.HasSuffix(s.pending, []byte("\n")) && !bytes.HasPrefix(chunk, []byte("\n")) {
		first := bytes.TrimSpace(bytes.SplitN(chunk, []byte("\n"), 2)[0])
		if bytes.HasPrefix(first, []byte("data:")) || bytes.HasPrefix(first, []byte("event:")) {
			s.pending = append(s.pending, '\n')
		}
	}
	s.pending = append(s.pending, chunk...)

	var output []byte
	for {
		frameEnd := bytes.Index(s.pending, []byte("\n\n"))
		if frameEnd < 0 {
			break
		}
		frameEnd += 2
		frame := s.pending[:frameEnd]
		if errValidate := validateSSEFrameDataJSON(frame); errValidate != nil {
			if len(output) > 0 {
				s.pending = s.pending[:0]
				s.pendingErr = errValidate
				return output, nil
			}
			return nil, errValidate
		}
		output = append(output, frame...)
		copy(s.pending, s.pending[frameEnd:])
		s.pending = s.pending[:len(s.pending)-frameEnd]
	}

	if len(bytes.TrimSpace(s.pending)) == 0 {
		s.pending = s.pending[:0]
		return output, nil
	}
	payload, found := sseJSONValidationDataPayload(s.pending)
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || json.Valid(payload) {
		output = append(output, s.pending...)
		s.pending = s.pending[:0]
	}
	return output, nil
}

func (s *sseJSONValidationState) Finish() error {
	s.prevEndsWithCR = false
	if s.pendingErr != nil {
		errPending := s.pendingErr
		s.pendingErr = nil
		s.pending = nil
		return errPending
	}
	if len(bytes.TrimSpace(s.pending)) == 0 {
		s.pending = nil
		return nil
	}
	errValidate := validateSSEFrameDataJSON(s.pending)
	s.pending = nil
	return errValidate
}

func sseJSONValidationDataPayload(frame []byte) ([]byte, bool) {
	var payload []byte
	found := false
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		if found {
			payload = append(payload, '\n')
		}
		payload = append(payload, bytes.TrimSpace(line[len("data:"):])...)
		found = true
	}
	return payload, found
}

func validateSSEFrameDataJSON(frame []byte) error {
	payload, found := sseJSONValidationDataPayload(frame)
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || json.Valid(payload) {
		return nil
	}
	const max = 512
	preview := payload
	if len(preview) > max {
		preview = preview[:max]
	}
	return fmt.Errorf("invalid SSE data JSON (len=%d): %q", len(payload), preview)
}

func validateSSEDataJSON(chunk []byte) error {
	state := &sseJSONValidationState{}
	if _, errAdd := state.AddChunk(chunk); errAdd != nil {
		return errAdd
	}
	return state.Finish()
}

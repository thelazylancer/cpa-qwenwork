package qwenwork

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxStreamErrBytes = 64 * 1024
	maxSSELineBytes   = 4 * 1024 * 1024
)

type executorRPCRequest struct {
	pluginapi.ExecutorRequest
	Callback string `json:"host_callback_id"`
	StreamID string `json:"stream_id"`
}

type upstreamStream struct {
	Status  int         `json:"status_code"`
	Headers http.Header `json:"headers"`
	ID      string      `json:"stream_id"`
}

type streamChunk struct {
	Payload []byte `json:"payload"`
	Done    bool   `json:"done"`
	Error   string `json:"error"`
}

func isAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

func isQuotaOrRateLimit(status int, body []byte) bool {
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		return true
	}
	if status == http.StatusForbidden {
		low := strings.ToLower(string(body))
		return strings.Contains(low, "quota") ||
			strings.Contains(low, "credit") ||
			strings.Contains(low, "balance") ||
			strings.Contains(low, "insufficient") ||
			strings.Contains(low, "exceeded")
	}
	return false
}

func isQuotaExhausted(status int, body []byte) bool {
	if status == http.StatusPaymentRequired {
		return true
	}
	low := strings.ToLower(string(body))
	return strings.Contains(low, "insufficient") ||
		strings.Contains(low, "credit") ||
		strings.Contains(low, "balance") ||
		strings.Contains(low, "quota exceeded") ||
		strings.Contains(low, "quota_exceeded") ||
		strings.Contains(low, "out of credits") ||
		strings.Contains(low, "no credits") ||
		strings.Contains(low, "余额不足") ||
		strings.Contains(low, "积分不足") ||
		strings.Contains(low, "额度不足") ||
		strings.Contains(low, "额度已用完")
}

func (s *Service) openUpstreamStream(callbackID, target string, headers http.Header, body []byte) (upstreamStream, error) {
	var out upstreamStream
	if s.RPC == nil {
		return out, fault("transport_error", "cpa-qwenwork: host stream callback unavailable", http.StatusServiceUnavailable)
	}
	raw, err := s.RPC(pluginabi.MethodHostHTTPDoStream, map[string]any{
		"host_callback_id": callbackID,
		"request": pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     target,
			Headers: headers,
			Body:    body,
		},
	})
	if err != nil {
		return out, classifyTransportError(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fault("upstream_error", "cpa-qwenwork: invalid host stream open response", http.StatusBadGateway)
	}
	return out, nil
}

func (s *Service) readUpstreamStream(id string) (streamChunk, error) {
	var chunk streamChunk
	raw, err := s.RPC(pluginabi.MethodHostHTTPStreamRead, map[string]string{"stream_id": id})
	if err != nil {
		return chunk, err
	}
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return chunk, err
	}
	return chunk, nil
}

func (s *Service) closeUpstreamStream(id string) {
	if s.RPC == nil || id == "" {
		return
	}
	_, _ = s.RPC(pluginabi.MethodHostHTTPStreamClose, map[string]string{"stream_id": id})
}

func (s *Service) releaseUpstreamStream(id string) {
	s.closeUpstreamStream(id)
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

func (s *Service) readStreamErrorBody(id string) []byte {
	var buf []byte
	for len(buf) < maxStreamErrBytes {
		chunk, err := s.readUpstreamStream(id)
		if err != nil {
			break
		}
		if len(chunk.Payload) > 0 {
			remain := maxStreamErrBytes - len(buf)
			if len(chunk.Payload) > remain {
				buf = append(buf, chunk.Payload[:remain]...)
				break
			}
			buf = append(buf, chunk.Payload...)
		}
		if chunk.Error != "" || chunk.Done {
			break
		}
	}
	return buf
}

func (s *Service) emitStreamChunk(streamID string, payload []byte) error {
	if s.RPC == nil {
		return fault("transport_error", "cpa-qwenwork: host stream callback unavailable", http.StatusServiceUnavailable)
	}
	_, err := s.RPC(pluginabi.MethodHostStreamEmit, map[string]any{
		"stream_id": streamID,
		"payload":   payload,
	})
	return err
}

type preparedExecution struct {
	Cred         ResolvedCredential
	ClientProto  wireProtocol
	DisplayModel string
	Candidates   []string
	Effort       string
	ClientBody   map[string]any
	OpenAIBody   map[string]any
	SessionSeed  string
}

func (s *Service) prepareExecution(req executorRPCRequest, stream bool) (preparedExecution, error) {
	clientProto, err := parseWireProtocol(req.Format, req.SourceFormat)
	if err != nil {
		return preparedExecution{}, err
	}
	cfg := s.getConfig()
	displayModel, primaryUpstream, suffixEffort := parseModelAndEffort(req.Model, cfg.ModelPrefix, cfg.ModelAliases)
	if displayModel == "" || strings.ContainsAny(displayModel, "\r\n\t ") {
		return preparedExecution{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: invalid model name", http.StatusBadRequest)
	}

	payload := req.Payload
	if len(payload) == 0 {
		payload = req.OriginalRequest
	}
	if len(payload) == 0 {
		return preparedExecution{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: empty request payload", http.StatusBadRequest)
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return preparedExecution{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: payload must be a JSON object", http.StatusBadRequest)
	}

	cred, err := s.resolveCredential(req.StorageJSON, req.AuthProvider)
	if err != nil {
		return preparedExecution{}, err
	}

	effort := suffixEffort
	if effort == "" {
		effort = extractEffortFromBody(body, clientProto)
	}
	if effort == "" {
		if def, ok := cfg.ModelEfforts[primaryUpstream]; ok {
			effort = def
		} else if def, ok := cfg.ModelEfforts[displayModel]; ok {
			effort = def
		}
	}

	candidates := []string{primaryUpstream}
	if cfg.effectiveFallbackEnabled(cred.accountKey()) {
		for _, fb := range cfg.FallbackModels {
			if fb != "" && fb != primaryUpstream {
				candidates = append(candidates, fb)
			}
		}
	}

	var openAIBody map[string]any
	switch clientProto {
	case protoOpenAIChat:
		openAIBody = body
	case protoAnthropic:
		openAIBody = anthropicRequestToOpenAI(body)
	case protoOpenAIResponses:
		openAIBody = responsesRequestToOpenAI(body)
	}
	if err := validateOpenAIImageLimits(openAIBody); err != nil {
		return preparedExecution{}, err
	}

	seed := extractConversationSeedForProtocol(body, clientProto)
	body["stream"] = stream
	openAIBody["stream"] = stream

	return preparedExecution{
		Cred:         cred,
		ClientProto:  clientProto,
		DisplayModel: displayModel,
		Candidates:   candidates,
		Effort:       effort,
		ClientBody:   body,
		OpenAIBody:   openAIBody,
		SessionSeed:  seed,
	}, nil
}

func (s *Service) resolveExecutionBase(ticket *sessionTicket) (string, error) {
	cfg := s.getConfig()
	if cfg.BaseURL != "" {
		return s.policy.ValidateHTTPSBase(s.ctx, cfg.BaseURL)
	}
	return ticket.BaseURL, nil
}

func (s *Service) buildUpstreamRequest(prep preparedExecution, model ModelMeta, upstreamModel string, stream bool) (endpointPath string, bodyMap map[string]any, upProto wireProtocol) {
	upProto = protocolFromCatalogFormat(model.Format)
	endpointPath = endpointPathForProtocol(upProto)
	refKey := refModelKey(prep.Cred.Provider, upstreamModel)

	if prep.ClientProto == upProto {
		bodyMap = prepareNativeUpstreamBody(prep.ClientBody, model, upstreamModel, upProto, prep.Effort, stream)
		s.applyKnownToolRefFixes(bodyMap, refKey)
		return endpointPath, bodyMap, upProto
	}

	clonedOAI := deepCopyValue(prep.OpenAIBody).(map[string]any)
	sanitizeToolSchemas(clonedOAI, upstreamModel)
	switch upProto {
	case protoAnthropic:
		bodyMap = openAIToAnthropicRequest(clonedOAI, model, upstreamModel, stream, prep.Effort)
	case protoOpenAIResponses:
		bodyMap = openAIToResponsesRequest(clonedOAI, model, upstreamModel, stream, prep.Effort)
	default:
		bodyMap = prepareNativeUpstreamBody(clonedOAI, model, upstreamModel, protoOpenAIChat, prep.Effort, stream)
	}
	s.applyKnownToolRefFixes(bodyMap, refKey)
	return endpointPath, bodyMap, upProto
}

func buildMaaSHeaders(ticket *sessionTicket, sessionSeed string, stream bool, upProto wireProtocol) http.Header {
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}
	// Match real runtime fingerprint: ai-sdk User-Agent, x-session-id, no x-mm-* headers.
	h := http.Header{
		"Authorization":   {"Bearer " + ticket.AccessToken},
		"Content-Type":    {"application/json"},
		"Accept":          {accept},
		"Accept-Encoding": {"identity"},
		"User-Agent":      {MaasEngineUserAgent},
	}
	if upProto == protoAnthropic {
		h.Set("anthropic-version", AnthropicVersionHeader)
	}
	if sid := firstNonEmpty(normalizeDesktopSessionUUID(sessionSeed), ticket.SessionID); sid != "" {
		h.Set("x-session-id", sid)
	}
	return h
}

func (s *Service) classifyUpstreamError(status int, headers http.Header, body []byte) *pluginabi.Error {
	if isQuotaOrRateLimit(status, body) {
		retryAfter := parseRetryAfterSeconds(headers)
		return &pluginabi.Error{
			Code:              pluginabi.ErrorCodeTransientRateLimit,
			Message:           fmt.Sprintf("cpa-qwenwork: upstream quota or rate limit (HTTP %d)", status),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: retryAfter,
		}
	}
	if isAuthStatus(status) {
		return fault("invalid_auth", fmt.Sprintf("cpa-qwenwork: upstream authentication rejected (HTTP %d)", status), status)
	}
	if isModelUnavailableError(status, body) {
		return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: model unavailable (HTTP %d)", status), status)
	}
	if status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity {
		return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: upstream request rejected (HTTP %d)", status), status)
	}
	return &pluginabi.Error{
		Code:       "upstream_error",
		Message:    fmt.Sprintf("cpa-qwenwork: upstream error (HTTP %d)", status),
		HTTPStatus: status,
		Retryable:  status >= 500,
	}
}

func (s *Service) shouldFallbackAfterError(status int, body []byte, abiErr *pluginabi.Error) bool {
	if abiErr != nil && abiErr.Code == pluginabi.ErrorCodeCredentialQuota && abiErr.CredentialScoped {
		return false
	}
	if isQuotaOrRateLimit(status, body) || isModelUnavailableError(status, body) || status >= 500 {
		return true
	}
	return abiErr != nil && abiErr.Retryable
}

func (s *Service) handleUpstreamFailure(callbackID string, cred ResolvedCredential, model string, status int, headers http.Header, body []byte) *pluginabi.Error {
	acctKey := cred.accountKey()
	if isQuotaExhausted(status, body) {
		s.invalidateWalletCache(acctKey)
		var snapPtr *WalletSnapshot
		if callbackID != "" && s.RPC != nil {
			if snap, wErr := s.fetchWalletSnapshot(callbackID, cred, true); wErr == nil {
				snapPtr = &snap
			}
		}
		dur := quotaExhaustedCooldownDuration(snapPtr, s.now())
		s.recordAccountQuotaCooldown(acctKey, dur)
		retrySec := max(1, int(math.Ceil(dur.Seconds())))
		return &pluginabi.Error{
			Code:              pluginabi.ErrorCodeCredentialQuota,
			Message:           fmt.Sprintf("cpa-qwenwork: account quota exhausted for %s (HTTP %d; cooling %ds)", cred.Label, status, retrySec),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: retrySec,
			CredentialScoped:  true,
		}
	}
	if isQuotaOrRateLimit(status, body) {
		if callbackID != "" && s.RPC != nil {
			if snap, wErr := s.fetchWalletSnapshot(callbackID, cred, true); wErr == nil && walletSnapshotExhausted(snap) {
				dur := quotaExhaustedCooldownDuration(&snap, s.now())
				s.recordAccountQuotaCooldown(acctKey, dur)
				retrySec := max(1, int(math.Ceil(dur.Seconds())))
				return &pluginabi.Error{
					Code:              pluginabi.ErrorCodeCredentialQuota,
					Message:           fmt.Sprintf("cpa-qwenwork: account quota exhausted for %s (remaining %.2f; cooling %ds)", cred.Label, snap.RemainingTotal, retrySec),
					HTTPStatus:        http.StatusTooManyRequests,
					Retryable:         true,
					RetryAfterSeconds: retrySec,
					CredentialScoped:  true,
				}
			}
		}
		s.recordModelRateLimit(acctKey, model, parseRetryAfterSeconds(headers))
		return s.classifyUpstreamError(status, headers, body)
	}
	s.recordUpstreamOutcome(cred, model, status, headers, body)
	return s.classifyUpstreamError(status, headers, body)
}

func (s *Service) recordUpstreamOutcome(cred ResolvedCredential, model string, status int, headers http.Header, body []byte) {
	acctKey := cred.accountKey()
	if isQuotaExhausted(status, body) {
		s.invalidateWalletCache(acctKey)
		// 402 / quota exhausted is deterministic, not a transient 429 burst.
		s.recordModelRateLimitImmediate(acctKey, model, parseRetryAfterSeconds(headers))
		return
	}
	if isQuotaOrRateLimit(status, body) {
		s.recordModelRateLimit(acctKey, model, parseRetryAfterSeconds(headers))
		return
	}
	if isModelUnavailableError(status, body) {
		s.recordModelUnavailable(acctKey, model)
	}
}

func parseRetryAfterSeconds(headers http.Header) int {
	if headers == nil {
		return 0
	}
	if rawMs := strings.TrimSpace(headers.Get("guard-retry-after-ms")); rawMs != "" {
		if ms, err := strconv.ParseInt(rawMs, 10, 64); err == nil && ms > 0 {
			return int((ms + 999) / 1000)
		}
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if sec, err := strconv.Atoi(raw); err == nil && sec > 0 {
		return sec
	}
	if when, err := http.ParseTime(raw); err == nil {
		d := time.Until(when)
		if d > 0 {
			return int(math.Ceil(d.Seconds()))
		}
	}
	return 0
}

func (s *Service) convertNonStreamResponse(raw []byte, upProto, clientProto wireProtocol, displayModel string) ([]byte, error) {
	if upProto == clientProto {
		switch clientProto {
		case protoOpenAIChat:
			return normalizeOpenAICompletionJSON(raw, displayModel)
		default:
			return rewriteModelFieldJSON(raw, displayModel), nil
		}
	}

	var oaiBytes []byte
	var err error
	switch upProto {
	case protoAnthropic:
		oaiBytes, err = anthropicResponseToOpenAI(raw, displayModel)
	case protoOpenAIResponses:
		oaiBytes, err = responsesJSONToOpenAI(raw, displayModel)
	default:
		oaiBytes, err = normalizeOpenAICompletionJSON(raw, displayModel)
	}
	if err != nil {
		return nil, &pluginabi.Error{
			Code:       "upstream_error",
			Message:    "cpa-qwenwork: failed to translate upstream response",
			HTTPStatus: http.StatusBadGateway,
			Retryable:  true,
		}
	}
	if abiErr, ok := err.(*pluginabi.Error); ok && abiErr != nil {
		return nil, abiErr
	}

	switch clientProto {
	case protoAnthropic:
		return openAIJSONToAnthropic(oaiBytes, displayModel)
	case protoOpenAIResponses:
		return openAIJSONToResponses(oaiBytes, displayModel)
	default:
		return oaiBytes, nil
	}
}

func (s *Service) execute(req executorRPCRequest) (pluginapi.ExecutorResponse, error) {
	prep, err := s.prepareExecution(req, false)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	acctKey := prep.Cred.accountKey()

	if blocked, retrySec, reason := s.checkDailyCreditProtection(req.Callback, prep.Cred); blocked {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "daily_credit_protected")
		return pluginapi.ExecutorResponse{}, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeCredentialQuota,
			Message:           reason,
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: retrySec,
			CredentialScoped:  true,
		}
	}
	if cooling, rem := s.isAccountQuotaCooling(acctKey); cooling {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "account_quota_cooling (source=gateway)")
		return pluginapi.ExecutorResponse{}, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeCredentialQuota,
			Message:           fmt.Sprintf("cpa-qwenwork: account quota exhausted for %s (source=gateway; cooling %ds)", prep.Cred.Label, rem),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: rem,
			CredentialScoped:  true,
		}
	}

	candidates, minRetrySec, allCooling := s.filterCoolingCandidates(acctKey, prep.Candidates)
	if allCooling {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "all_models_cooling (source=gateway)")
		return pluginapi.ExecutorResponse{}, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeTransientRateLimit,
			Message:           fmt.Sprintf("cpa-qwenwork: all candidate models cooling for %s (source=gateway)", prep.Cred.Label),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: minRetrySec,
		}
	}

	var lastErr error
	for idx, candidate := range candidates {
		modelMeta := s.lookupModelMeta(prep.Cred.Provider, candidate)
		endpointPath, bodyMap, upProto := s.buildUpstreamRequest(prep, modelMeta, candidate, false)
		refKey := refModelKey(prep.Cred.Provider, candidate)

		authRetried := false
		rejectedCredID := ""
		mended := 0

		for {
			rawBody, err := json.Marshal(bodyMap)
			if err != nil {
				return pluginapi.ExecutorResponse{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: failed to encode payload", http.StatusBadRequest)
			}
			ticket, err := s.ensureSession(req.Callback, prep.Cred, prep.SessionSeed, rejectedCredID)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return pluginapi.ExecutorResponse{}, err
			}
			rejectedCredID = ""
			base, err := s.resolveExecutionBase(ticket)
			if err != nil {
				return pluginapi.ExecutorResponse{}, err
			}
			h := buildMaaSHeaders(ticket, normalizeAccountSessionUUID(prep.Cred.accountKey(), prep.SessionSeed), false, upProto)
			resp, err := s.doHTTP(req.Callback, http.MethodPost, base+endpointPath, h, rawBody)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return pluginapi.ExecutorResponse{}, err
			}
			if isAuthStatus(resp.StatusCode) && !isQuotaOrRateLimit(resp.StatusCode, resp.Body) && !authRetried {
				authRetried = true
				rejectedCredID = ticket.CredentialID
				s.invalidateSession(prep.Cred, prep.SessionSeed, ticket.CredentialID)
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if !isAuthStatus(resp.StatusCode) && mended < 2 && s.mendToolRefs(resp.Body, bodyMap, refKey) {
					mended++
					continue
				}
				abiErr := s.handleUpstreamFailure(req.Callback, prep.Cred, candidate, resp.StatusCode, resp.Headers, resp.Body)
				lastErr = abiErr
				if idx+1 < len(candidates) && s.shouldFallbackAfterError(resp.StatusCode, resp.Body, abiErr) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, fmt.Sprintf("HTTP %d", resp.StatusCode))
				return pluginapi.ExecutorResponse{}, abiErr
			}

			respBody := resp.Body
			if agg, ok := aggregateSSECompletionIfNeeded(respBody, resp.Headers.Get("Content-Type")); ok {
				respBody = agg
			}
			outPayload, convErr := s.convertNonStreamResponse(respBody, upProto, prep.ClientProto, prep.DisplayModel)
			if convErr != nil {
				abiErr := asABIError(convErr)
				lastErr = abiErr
				if idx+1 < len(candidates) && abiErr.Retryable {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, abiErr.Message)
				return pluginapi.ExecutorResponse{}, abiErr
			}

			s.recordModelSuccess(acctKey, candidate)
			s.recordEvent(prep.Cred, prep.DisplayModel, candidate, true, "ok")
			return pluginapi.ExecutorResponse{
				Payload: outPayload,
				Headers: http.Header{"Content-Type": {"application/json"}},
			}, nil
		}
	}
	return pluginapi.ExecutorResponse{}, lastErr
}

// ssePipeline converts upstream SSE (eventName, data) events into client-protocol SSE wire frames.
type ssePipeline struct {
	upProto     wireProtocol
	clientProto wireProtocol
	model       string

	oaiNorm   *openAIStreamNormalizer
	anthToOAI *anthropicSSETranslator
	respToOAI *responsesSSEToOpenAITranslator
	oaiToAnth *openAISSEToAnthropicTranslator
	oaiToResp *openAISSEToResponsesTranslator
	doneSent  bool
}

func newSSEPipeline(upProto, clientProto wireProtocol, displayModel string) *ssePipeline {
	p := &ssePipeline{
		upProto:     upProto,
		clientProto: clientProto,
		model:       displayModel,
	}
	if upProto == clientProto {
		if upProto == protoOpenAIChat {
			p.oaiNorm = newOpenAIStreamNormalizer(displayModel)
		}
		return p
	}
	switch upProto {
	case protoAnthropic:
		p.anthToOAI = newAnthropicSSETranslator(displayModel)
	case protoOpenAIResponses:
		p.respToOAI = newResponsesSSEToOpenAITranslator(displayModel)
	default:
		p.oaiNorm = newOpenAIStreamNormalizer(displayModel)
	}
	switch clientProto {
	case protoAnthropic:
		p.oaiToAnth = newOpenAISSEToAnthropicTranslator(displayModel)
	case protoOpenAIResponses:
		p.oaiToResp = newOpenAISSEToResponsesTranslator(displayModel)
	}
	return p
}

func (p *ssePipeline) feedEvent(eventName, data string) ([][]byte, error) {
	if strings.TrimSpace(data) == "" {
		return nil, nil
	}
	// Native passthrough for Anthropic & Responses
	if p.upProto == p.clientProto && p.clientProto != protoOpenAIChat {
		if data == "[DONE]" {
			return nil, nil
		}
		var rewritten []byte
		var err error
		if p.clientProto == protoAnthropic {
			rewritten, err = rewriteNativeAnthropicData(data, p.model)
		} else {
			rewritten, err = rewriteNativeResponsesData(eventName, data, p.model)
		}
		if err != nil {
			return nil, err
		}
		var frame bytes.Buffer
		if eventName != "" {
			frame.WriteString("event: " + eventName + "\n")
		}
		frame.WriteString("data: ")
		frame.Write(rewritten)
		frame.WriteString("\n\n")
		return [][]byte{frame.Bytes()}, nil
	}

	// Step 1: normalize or translate upstream into canonical OpenAI SSE JSON chunks
	var oaiChunks [][]byte
	var err error
	switch p.upProto {
	case protoAnthropic:
		oaiChunks, err = p.anthToOAI.translateData(data)
	case protoOpenAIResponses:
		oaiChunks, err = p.respToOAI.translateData(eventName, data)
	default:
		oaiChunks, err = p.oaiNorm.processData(data)
	}
	if err != nil {
		return nil, err
	}

	// Step 2: encode canonical OpenAI chunks into client wire protocol
	var out [][]byte
	for _, ch := range oaiChunks {
		isDone := string(ch) == "[DONE]"
		if isDone {
			p.doneSent = true
		}
		switch p.clientProto {
		case protoAnthropic:
			out = append(out, p.oaiToAnth.pushData(ch)...)
		case protoOpenAIResponses:
			out = append(out, p.oaiToResp.pushData(ch)...)
		default:
			if isDone {
				out = append(out, []byte("data: [DONE]\n\n"))
			} else {
				var frame bytes.Buffer
				frame.WriteString("data: ")
				frame.Write(ch)
				frame.WriteString("\n\n")
				out = append(out, frame.Bytes())
			}
		}
	}
	return out, nil
}

func (p *ssePipeline) finalize() [][]byte {
	var out [][]byte
	if p.upProto == protoOpenAIChat && p.oaiNorm != nil && !p.doneSent {
		if flushed := p.oaiNorm.thought.flushDoc(p.model); flushed != nil {
			if b, err := json.Marshal(flushed); err == nil {
				switch p.clientProto {
				case protoAnthropic:
					out = append(out, p.oaiToAnth.pushData(b)...)
				case protoOpenAIResponses:
					out = append(out, p.oaiToResp.pushData(b)...)
				default:
					var frame bytes.Buffer
					frame.WriteString("data: ")
					frame.Write(b)
					frame.WriteString("\n\n")
					out = append(out, frame.Bytes())
				}
			}
		}
	}
	if p.clientProto == protoAnthropic && p.oaiToAnth != nil {
		out = append(out, p.oaiToAnth.finalize()...)
	} else if p.clientProto == protoOpenAIResponses && p.oaiToResp != nil {
		out = append(out, p.oaiToResp.finalize()...)
	}
	return out
}

type sseLineDecoder struct {
	pending      []byte
	currentEvent string
	dataLines    []string
}

func (d *sseLineDecoder) push(chunk []byte, pipe *ssePipeline) ([][]byte, error) {
	if len(chunk) == 0 {
		return nil, nil
	}
	d.pending = append(d.pending, chunk...)
	if len(d.pending) > maxSSELineBytes {
		return nil, fault("upstream_error", "cpa-qwenwork: SSE line exceeded safety limit", http.StatusBadGateway)
	}
	var out [][]byte
	for {
		idx := bytes.IndexByte(d.pending, '\n')
		if idx < 0 {
			break
		}
		line := d.pending[:idx]
		d.pending = d.pending[idx+1:]
		frames, err := d.handleLine(line, pipe)
		if err != nil {
			return nil, err
		}
		out = append(out, frames...)
	}
	return out, nil
}

func (d *sseLineDecoder) flush(pipe *ssePipeline) ([][]byte, error) {
	var out [][]byte
	if len(d.pending) > 0 {
		frames, err := d.handleLine(d.pending, pipe)
		d.pending = nil
		if err != nil {
			return nil, err
		}
		out = append(out, frames...)
	}
	if len(d.dataLines) > 0 {
		data := strings.Join(d.dataLines, "\n")
		ev := d.currentEvent
		d.dataLines = nil
		d.currentEvent = ""
		frames, err := pipe.feedEvent(ev, data)
		if err != nil {
			return nil, err
		}
		out = append(out, frames...)
	}
	return out, nil
}

func (d *sseLineDecoder) handleLine(line []byte, pipe *ssePipeline) ([][]byte, error) {
	trimmed := bytes.TrimRight(line, "\r")
	if len(bytes.TrimSpace(trimmed)) == 0 {
		if len(d.dataLines) == 0 {
			d.currentEvent = ""
			return nil, nil
		}
		data := strings.Join(d.dataLines, "\n")
		ev := d.currentEvent
		d.dataLines = nil
		d.currentEvent = ""
		return pipe.feedEvent(ev, data)
	}
	if bytes.HasPrefix(trimmed, []byte(":")) {
		return nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("event:")) {
		d.currentEvent = strings.TrimSpace(string(bytes.TrimPrefix(trimmed, []byte("event:"))))
		return nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		val := strings.TrimPrefix(string(bytes.TrimPrefix(trimmed, []byte("data:"))), " ")
		d.dataLines = append(d.dataLines, val)
	}
	return nil, nil
}

func (s *Service) executeStream(req executorRPCRequest) (map[string]any, error) {
	streamID := strings.TrimSpace(req.StreamID)
	if streamID == "" {
		return nil, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: output stream_id is required", http.StatusBadRequest)
	}
	prep, err := s.prepareExecution(req, true)
	if err != nil {
		return nil, err
	}
	acctKey := prep.Cred.accountKey()

	if blocked, retrySec, reason := s.checkDailyCreditProtection(req.Callback, prep.Cred); blocked {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "daily_credit_protected")
		return nil, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeCredentialQuota,
			Message:           reason,
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: retrySec,
			CredentialScoped:  true,
		}
	}
	if cooling, rem := s.isAccountQuotaCooling(acctKey); cooling {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "account_quota_cooling (source=gateway)")
		return nil, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeCredentialQuota,
			Message:           fmt.Sprintf("cpa-qwenwork: account quota exhausted for %s (source=gateway; cooling %ds)", prep.Cred.Label, rem),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: rem,
			CredentialScoped:  true,
		}
	}

	candidates, minRetrySec, allCooling := s.filterCoolingCandidates(acctKey, prep.Candidates)
	if allCooling {
		s.recordEvent(prep.Cred, prep.DisplayModel, prep.Candidates[0], false, "all_models_cooling (source=gateway)")
		return nil, &pluginabi.Error{
			Code:              pluginabi.ErrorCodeTransientRateLimit,
			Message:           fmt.Sprintf("cpa-qwenwork: all candidate models cooling for %s (source=gateway)", prep.Cred.Label),
			HTTPStatus:        http.StatusTooManyRequests,
			Retryable:         true,
			RetryAfterSeconds: minRetrySec,
		}
	}

	var (
		up             upstreamStream
		selectedModel  string
		activePipe     *ssePipeline
		activeDec      *sseLineDecoder
		bufferedFrames [][]byte
		upstreamDone   bool
		lastErr        error
		opened         bool
	)

	for idx, candidate := range candidates {
		modelMeta := s.lookupModelMeta(prep.Cred.Provider, candidate)
		endpointPath, bodyMap, upProto := s.buildUpstreamRequest(prep, modelMeta, candidate, true)
		refKey := refModelKey(prep.Cred.Provider, candidate)

		authRetried := false
		rejectedCredID := ""
		mended := 0

		for {
			rawBody, err := json.Marshal(bodyMap)
			if err != nil {
				return nil, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: failed to encode stream payload", http.StatusBadRequest)
			}
			ticket, err := s.ensureSession(req.Callback, prep.Cred, prep.SessionSeed, rejectedCredID)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return nil, err
			}
			rejectedCredID = ""
			base, err := s.resolveExecutionBase(ticket)
			if err != nil {
				return nil, err
			}
			h := buildMaaSHeaders(ticket, normalizeAccountSessionUUID(prep.Cred.accountKey(), prep.SessionSeed), true, upProto)
			cand, err := s.openUpstreamStream(req.Callback, base+endpointPath, h, rawBody)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return nil, err
			}
			if cand.Status < 200 || cand.Status >= 300 {
				errBody := s.readStreamErrorBody(cand.ID)
				s.closeUpstreamStream(cand.ID)
				if isAuthStatus(cand.Status) && !isQuotaOrRateLimit(cand.Status, errBody) && !authRetried {
					authRetried = true
					rejectedCredID = ticket.CredentialID
					s.invalidateSession(prep.Cred, prep.SessionSeed, ticket.CredentialID)
					continue
				}
				if !isAuthStatus(cand.Status) && mended < 2 && s.mendToolRefs(errBody, bodyMap, refKey) {
					mended++
					continue
				}
				abiErr := s.handleUpstreamFailure(req.Callback, prep.Cred, candidate, cand.Status, cand.Headers, errBody)
				lastErr = abiErr
				if idx+1 < len(candidates) && s.shouldFallbackAfterError(cand.Status, errBody, abiErr) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, fmt.Sprintf("HTTP %d", cand.Status))
				return nil, abiErr
			}

			// Pre-commit buffering: decode upstream SSE until at least one valid downstream
			// frame is produced (or stream closes) so 200-then-SSE-error or contaminated </think>
			// can trigger fallback or CPA account failover before committing response headers.
			pipe := newSSEPipeline(upProto, prep.ClientProto, prep.DisplayModel)
			dec := &sseLineDecoder{}
			var preFrames [][]byte
			var preErr error
			eof := false
			for len(preFrames) == 0 {
				chunk, rErr := s.readUpstreamStream(cand.ID)
				if rErr != nil {
					preErr = classifyTransportError(rErr)
					break
				}
				if len(chunk.Payload) > 0 {
					frames, pErr := dec.push(chunk.Payload, pipe)
					if pErr != nil {
						preErr = pErr
						break
					}
					preFrames = append(preFrames, frames...)
				}
				if chunk.Error != "" {
					preErr = fault("upstream_error", "cpa-qwenwork: "+chunk.Error, http.StatusBadGateway)
					break
				}
				if chunk.Done {
					frames, fErr := dec.flush(pipe)
					if fErr != nil {
						preErr = fErr
						break
					}
					preFrames = append(preFrames, frames...)
					preFrames = append(preFrames, pipe.finalize()...)
					eof = true
					break
				}
			}

			if preErr != nil {
				s.closeUpstreamStream(cand.ID)
				abiErr := asABIError(preErr)
				if isQuotaOrRateLimit(abiErr.HTTPStatus, []byte(abiErr.Message)) {
					abiErr = s.handleUpstreamFailure(req.Callback, prep.Cred, candidate, abiErr.HTTPStatus, cand.Headers, []byte(abiErr.Message))
				} else {
					s.recordUpstreamOutcome(prep.Cred, candidate, abiErr.HTTPStatus, cand.Headers, []byte(abiErr.Message))
				}
				lastErr = abiErr
				if idx+1 < len(candidates) && s.shouldFallbackAfterError(abiErr.HTTPStatus, []byte(abiErr.Message), abiErr) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, abiErr.Message)
				return nil, abiErr
			}

			if len(preFrames) == 0 && eof {
				s.closeUpstreamStream(cand.ID)
				emptyErr := &pluginabi.Error{
					Code:       "upstream_empty_stream",
					Message:    "cpa-qwenwork: upstream closed stream before emitting any output",
					HTTPStatus: http.StatusBadGateway,
					Retryable:  true,
				}
				lastErr = emptyErr
				if idx+1 < len(candidates) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, emptyErr.Message)
				return nil, emptyErr
			}

			up = cand
			selectedModel = candidate
			activePipe = pipe
			activeDec = dec
			bufferedFrames = preFrames
			upstreamDone = eof
			opened = true
			break
		}
		if opened {
			break
		}
	}
	if !opened {
		return nil, lastErr
	}

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		s.closeUpstreamStream(up.ID)
		return nil, fault("upstream_error", "cpa-qwenwork: plugin is shutting down", http.StatusServiceUnavailable)
	}
	s.streams[up.ID] = true
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				panicErr := fault("upstream_error", fmt.Sprintf("cpa-qwenwork: stream panic: %v", r), http.StatusInternalServerError)
				s.recordEvent(prep.Cred, prep.DisplayModel, selectedModel, false, panicErr.Error())
				_, _ = s.RPC(pluginabi.MethodHostStreamClose, map[string]any{
					"stream_id":    streamID,
					"error":        panicErr.Error(),
					"error_detail": asABIError(panicErr),
				})
			}
		}()
		streamErr := s.pumpSSEBuffered(up.ID, streamID, activeDec, activePipe, bufferedFrames, upstreamDone)
		if streamErr == nil {
			s.recordModelSuccess(acctKey, selectedModel)
			s.recordEvent(prep.Cred, prep.DisplayModel, selectedModel, true, "ok")
		} else {
			s.recordEvent(prep.Cred, prep.DisplayModel, selectedModel, false, streamErr.Error())
		}
		closeReq := map[string]any{"stream_id": streamID}
		if streamErr != nil {
			closeReq["error"] = streamErr.Error()
			closeReq["error_detail"] = asABIError(streamErr)
		}
		_, _ = s.RPC(pluginabi.MethodHostStreamClose, closeReq)
	}()

	return map[string]any{
		"headers": http.Header{
			"Content-Type":  {"text/event-stream"},
			"Cache-Control": {"no-cache"},
			"Connection":    {"keep-alive"},
		},
	}, nil
}

func (s *Service) pumpSSEBuffered(upstreamID, downstreamID string, dec *sseLineDecoder, pipe *ssePipeline, initial [][]byte, done bool) error {
	defer s.releaseUpstreamStream(upstreamID)
	for _, f := range initial {
		if err := s.emitStreamChunk(downstreamID, f); err != nil {
			return err
		}
	}
	if done {
		return nil
	}
	for {
		chunk, err := s.readUpstreamStream(upstreamID)
		if err != nil {
			return classifyTransportError(err)
		}
		if len(chunk.Payload) > 0 {
			frames, pErr := dec.push(chunk.Payload, pipe)
			if pErr != nil {
				return pErr
			}
			for _, f := range frames {
				if err := s.emitStreamChunk(downstreamID, f); err != nil {
					return err
				}
			}
		}
		if chunk.Error != "" {
			return fault("upstream_error", "cpa-qwenwork: "+chunk.Error, http.StatusBadGateway)
		}
		if chunk.Done {
			frames, fErr := dec.flush(pipe)
			if fErr != nil {
				return fErr
			}
			frames = append(frames, pipe.finalize()...)
			for _, f := range frames {
				if err := s.emitStreamChunk(downstreamID, f); err != nil {
					return err
				}
			}
			return nil
		}
	}
}

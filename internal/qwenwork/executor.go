package qwenwork

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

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
	Cred          ResolvedCredential
	DisplayModel  string
	Candidates    []string // primary upstream model followed by optional fallback chain
	Effort        string
	OpenAIBody    map[string]any
	SessionSeed   string
}

func (s *Service) prepareExecution(req executorRPCRequest, stream bool) (preparedExecution, error) {
	if req.Format != "" && req.Format != "openai" && req.Format != "chat-completions" {
		return preparedExecution{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: only OpenAI Chat Completions input is supported", http.StatusBadRequest)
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

	// Resolve effective reasoning effort: @suffix > explicit body > config default
	effort := suffixEffort
	if effort == "" {
		if re, ok := body["reasoning_effort"].(string); ok && isValidEffort(strings.ToLower(strings.TrimSpace(re))) {
			effort = strings.ToLower(strings.TrimSpace(re))
		}
	}
	if effort == "" {
		if def, ok := cfg.ModelEfforts[primaryUpstream]; ok {
			effort = def
		} else if def, ok := cfg.ModelEfforts[displayModel]; ok {
			effort = def
		}
	}

	// Build candidate chain (primary + optional account-level fallback models)
	candidates := []string{primaryUpstream}
	if cfg.effectiveFallbackEnabled(cred.accountKey()) {
		for _, fb := range cfg.FallbackModels {
			if fb != "" && fb != primaryUpstream {
				candidates = append(candidates, fb)
			}
		}
	}

	// Extract deterministic prompt-cache seed from first system/user message if available
	seed := extractConversationSeed(body)

	body["stream"] = stream
	return preparedExecution{
		Cred:         cred,
		DisplayModel: displayModel,
		Candidates:   candidates,
		Effort:       effort,
		OpenAIBody:   body,
		SessionSeed:  seed,
	}, nil
}

func extractConversationSeed(body map[string]any) string {
	if u, ok := body["user"].(string); ok && strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return ""
	}
	if first, ok := msgs[0].(map[string]any); ok {
		txt := extractPlainText(first["content"])
		if len(txt) > 256 {
			txt = txt[:256]
		}
		return strings.TrimSpace(txt)
	}
	return ""
}

func (s *Service) resolveExecutionBase(ticket *sessionTicket) (string, error) {
	cfg := s.getConfig()
	if cfg.BaseURL != "" {
		return s.policy.ValidateHTTPSBase(s.ctx, cfg.BaseURL)
	}
	return ticket.BaseURL, nil
}

func buildUpstreamPayload(baseBody map[string]any, upstreamModel, format, effort string, stream bool) (endpointPath string, rawBody []byte, isAnthropic bool, err error) {
	cloned := deepCopyValue(baseBody).(map[string]any)
	sanitizeToolSchemas(cloned, upstreamModel)

	if format == formatAnthropic {
		anthBody := openAIToAnthropicRequest(cloned, upstreamModel, stream, effort)
		b, err := json.Marshal(anthBody)
		return "/v1/messages", b, true, err
	}

	cloned["model"] = upstreamModel
	cloned["stream"] = stream
	if effort != "" {
		if effort == "none" {
			delete(cloned, "reasoning_effort")
			cloned["enable_thinking"] = false
		} else {
			cloned["reasoning_effort"] = effort
		}
	}
	b, err := json.Marshal(cloned)
	return "/v1/chat/completions", b, false, err
}

func buildMaaSHeaders(ticket *sessionTicket, sessionSeed string, stream bool, isAnthropic bool) http.Header {
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}
	h := http.Header{
		"Authorization":   {"Bearer " + ticket.AccessToken},
		"Content-Type":    {"application/json"},
		"Accept":          {accept},
		"Accept-Encoding": {"identity"},
		"User-Agent":      {UserAgentApp},
	}
	if isAnthropic {
		h.Set("anthropic-version", "2023-06-01")
	}
	if sid := firstNonEmpty(deterministicSessionUUID(sessionSeed), ticket.SessionID); sid != "" {
		h.Set("X-Session-Id", sid)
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
	if status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity {
		return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: upstream request rejected (HTTP %d)", status), status)
	}
	return &pluginabi.Error{
		Code:       "upstream_error",
		Message:    fmt.Sprintf("cpa-qwenwork: upstream error (HTTP %d)", status),
		HTTPStatus: status,
		Retryable:  status >= 500,
	}
}

func parseRetryAfterSeconds(headers http.Header) int {
	if headers == nil {
		return 0
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if sec, err := strconv.Atoi(raw); err == nil && sec > 0 {
		return sec
	}
	return 0
}

func normalizeOpenAIResponseModel(raw []byte, displayModel string) []byte {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	m["model"] = displayModel
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func (s *Service) execute(req executorRPCRequest) (pluginapi.ExecutorResponse, error) {
	prep, err := s.prepareExecution(req, false)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}

	// Enforce Daily Credit Protection before touching upstream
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

	var lastErr error
	for idx, candidate := range prep.Candidates {
		format := s.lookupUpstreamFormat(prep.Cred.Provider, candidate)
		endpointPath, rawBody, isAnthropic, err := buildUpstreamPayload(prep.OpenAIBody, candidate, format, prep.Effort, false)
		if err != nil {
			return pluginapi.ExecutorResponse{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: failed to encode payload", http.StatusBadRequest)
		}

		authRetried := false
		for {
			ticket, err := s.ensureSession(req.Callback, prep.Cred)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return pluginapi.ExecutorResponse{}, err
			}
			base, err := s.resolveExecutionBase(ticket)
			if err != nil {
				return pluginapi.ExecutorResponse{}, err
			}
			h := buildMaaSHeaders(ticket, prep.SessionSeed, false, isAnthropic)
			resp, err := s.doHTTP(req.Callback, http.MethodPost, base+endpointPath, h, rawBody)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return pluginapi.ExecutorResponse{}, err
			}
			if isAuthStatus(resp.StatusCode) && !isQuotaOrRateLimit(resp.StatusCode, resp.Body) && !authRetried {
				authRetried = true
				s.invalidateSession(prep.Cred)
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				lastErr = s.classifyUpstreamError(resp.StatusCode, resp.Headers, resp.Body)
				// Try next fallback model if rate-limited or model unavailable
				if idx+1 < len(prep.Candidates) && (isQuotaOrRateLimit(resp.StatusCode, resp.Body) || resp.StatusCode == http.StatusNotFound) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, fmt.Sprintf("HTTP %d", resp.StatusCode))
				return pluginapi.ExecutorResponse{}, lastErr
			}

			var outPayload []byte
			if isAnthropic {
				converted, convErr := anthropicResponseToOpenAI(resp.Body, prep.DisplayModel)
				if convErr != nil {
					return pluginapi.ExecutorResponse{}, fault("upstream_error", "cpa-qwenwork: failed to translate anthropic response", http.StatusBadGateway)
				}
				outPayload = converted
			} else {
				outPayload = normalizeOpenAIResponseModel(resp.Body, prep.DisplayModel)
			}

			s.recordEvent(prep.Cred, prep.DisplayModel, candidate, true, "ok")
			return pluginapi.ExecutorResponse{
				Payload: outPayload,
				Headers: http.Header{"Content-Type": {"application/json"}},
			}, nil
		}
	}
	return pluginapi.ExecutorResponse{}, lastErr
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

	var (
		up             upstreamStream
		selectedModel  string
		isAnthropicUp  bool
		lastErr        error
		opened         bool
	)

	for idx, candidate := range prep.Candidates {
		format := s.lookupUpstreamFormat(prep.Cred.Provider, candidate)
		endpointPath, rawBody, isAnthropic, err := buildUpstreamPayload(prep.OpenAIBody, candidate, format, prep.Effort, true)
		if err != nil {
			return nil, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: failed to encode stream payload", http.StatusBadRequest)
		}

		authRetried := false
		for {
			ticket, err := s.ensureSession(req.Callback, prep.Cred)
			if err != nil {
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, err.Error())
				return nil, err
			}
			base, err := s.resolveExecutionBase(ticket)
			if err != nil {
				return nil, err
			}
			h := buildMaaSHeaders(ticket, prep.SessionSeed, true, isAnthropic)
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
					s.invalidateSession(prep.Cred)
					continue
				}
				lastErr = s.classifyUpstreamError(cand.Status, cand.Headers, errBody)
				if idx+1 < len(prep.Candidates) && (isQuotaOrRateLimit(cand.Status, errBody) || cand.Status == http.StatusNotFound) {
					break
				}
				s.recordEvent(prep.Cred, prep.DisplayModel, candidate, false, fmt.Sprintf("HTTP %d", cand.Status))
				return nil, lastErr
			}
			up = cand
			selectedModel = candidate
			isAnthropicUp = isAnthropic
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
		streamErr := s.pumpSSE(up.ID, streamID, prep.DisplayModel, isAnthropicUp)
		if streamErr == nil {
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

func (s *Service) pumpSSE(upstreamID, downstreamID, displayModel string, isAnthropic bool) error {
	defer s.releaseUpstreamStream(upstreamID)
	var pending []byte
	var anth *anthropicSSETranslator
	if isAnthropic {
		anth = newAnthropicSSETranslator(displayModel)
	}

	flushLine := func(line []byte) error {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte(":")) {
			return nil
		}
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			return nil
		}
		data := strings.TrimSpace(string(bytes.TrimPrefix(trimmed, []byte("data:"))))
		if data == "" {
			return nil
		}
		if isAnthropic {
			for _, frame := range anth.translateData(data) {
				if err := s.emitStreamChunk(downstreamID, frame); err != nil {
					return err
				}
			}
			return nil
		}
		if data == "[DONE]" {
			return s.emitStreamChunk(downstreamID, []byte("data: [DONE]\n\n"))
		}
		norm := normalizeOpenAIResponseModel([]byte(data), displayModel)
		return s.emitStreamChunk(downstreamID, append(append([]byte("data: "), norm...), '\n', '\n'))
	}

	for {
		chunk, err := s.readUpstreamStream(upstreamID)
		if err != nil {
			return classifyTransportError(err)
		}
		if len(chunk.Payload) > 0 {
			pending = append(pending, chunk.Payload...)
			if len(pending) > maxSSELineBytes {
				return fault("upstream_error", "cpa-qwenwork: SSE line exceeded safety limit", http.StatusBadGateway)
			}
			for {
				idx := bytes.IndexByte(pending, '\n')
				if idx < 0 {
					break
				}
				line := pending[:idx]
				pending = pending[idx+1:]
				if err := flushLine(line); err != nil {
					return err
				}
			}
		}
		if chunk.Error != "" {
			return fault("upstream_error", "cpa-qwenwork: "+chunk.Error, http.StatusBadGateway)
		}
		if chunk.Done {
			if len(pending) > 0 {
				if err := flushLine(pending); err != nil {
					return err
				}
			}
			return nil
		}
	}
}

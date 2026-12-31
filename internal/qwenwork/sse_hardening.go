package qwenwork

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

type toolSlotState struct {
	id        string
	slotIndex int
}

// openAIStreamNormalizer sanitizes real-world QwenWork OpenAI SSE chunks:
//   - splits reused tool_call index when a new non-empty id arrives
//   - accepts delta-less terminal choices & provider accounting metadata
//   - normalizes validated integer token counts in usage
//   - detects 200-then-SSE error payloads as retryable/classified ABI errors
//   - routes leading <think>...</think> into reasoning_content and rejects unmatched </think>
//   - rewrites top-level model to displayModel
type openAIStreamNormalizer struct {
	displayModel string
	thought      *thoughtFilter
	toolSlots    map[int]map[int]*toolSlotState
	nextSlot     map[int]int
}

func newOpenAIStreamNormalizer(displayModel string) *openAIStreamNormalizer {
	return &openAIStreamNormalizer{
		displayModel: displayModel,
		thought:      newThoughtFilter(),
		toolSlots:    map[int]map[int]*toolSlotState{},
		nextSlot:     map[int]int{},
	}
}

func (n *openAIStreamNormalizer) processData(data string) ([][]byte, error) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return nil, nil
	}
	if trimmed == "[DONE]" {
		var out [][]byte
		if flushed := n.thought.flushDoc(n.displayModel); flushed != nil {
			if b, err := json.Marshal(flushed); err == nil {
				out = append(out, b)
			}
		}
		out = append(out, []byte("[DONE]"))
		return out, nil
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil || doc == nil {
		return nil, nil
	}

	// Detect HTTP 200 + inline SSE error payload (e.g. {"error":{"message":"...","code":429}})
	if rawErr, hasErr := doc["error"]; hasErr && rawErr != nil {
		if _, hasChoices := doc["choices"]; !hasChoices {
			return nil, classifySSEErrorPayload(trimmed, rawErr)
		}
	}

	if n.displayModel != "" {
		doc["model"] = n.displayModel
	}

	normalizeUsageIntegers(doc)

	if choices, ok := doc["choices"].([]any); ok {
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			if choice == nil {
				continue
			}
			choiceIdx := 0
			if f, ok := choice["index"].(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
				choiceIdx = int(f)
			}
			// Accept delta-less terminal choices (minimax-m3.1-flash / minimax-m4 / qwen4-max)
			if choice["delta"] == nil {
				if finish, ok := choice["finish_reason"].(string); ok && finish != "" {
					choice["delta"] = map[string]any{}
				}
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				n.normalizeToolCallSlots(choiceIdx, delta)
			}
		}
	}

	if _, err := n.thought.filterDoc(doc); err != nil {
		return nil, &pluginabi.Error{
			Code:       "upstream_invalid_output",
			Message:    "cpa-qwenwork: " + err.Error(),
			HTTPStatus: http.StatusBadGateway,
			Retryable:  true,
		}
	}

	encoded, err := json.Marshal(doc)
	if err != nil {
		return nil, nil
	}
	return [][]byte{encoded}, nil
}

func (n *openAIStreamNormalizer) normalizeToolCallSlots(choiceIdx int, delta map[string]any) {
	tcs, ok := delta["tool_calls"].([]any)
	if !ok || len(tcs) == 0 {
		return
	}
	slots := n.toolSlots[choiceIdx]
	if slots == nil {
		slots = map[int]*toolSlotState{}
		n.toolSlots[choiceIdx] = slots
	}
	for _, rawTC := range tcs {
		tc, ok := rawTC.(map[string]any)
		if !ok || tc == nil {
			continue
		}
		upstreamIdx := 0
		if f, ok := tc["index"].(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			upstreamIdx = int(f)
		}
		id, _ := tc["id"].(string)
		id = strings.TrimSpace(id)

		slot := slots[upstreamIdx]
		reused := slot != nil && id != "" && slot.id != "" && id != slot.id
		if slot == nil || reused {
			nextIdx := n.nextSlot[choiceIdx]
			if upstreamIdx > nextIdx && slot == nil {
				// Preserve sparse upstream indices when no collision has occurred yet
				nextIdx = upstreamIdx
			}
			n.nextSlot[choiceIdx] = nextIdx + 1
			slot = &toolSlotState{id: id, slotIndex: nextIdx}
			slots[upstreamIdx] = slot
		} else if id != "" && slot.id == "" {
			slot.id = id
		}
		tc["index"] = slot.slotIndex
	}
}

func normalizeUsageIntegers(doc map[string]any) {
	u, ok := doc["usage"].(map[string]any)
	if !ok || u == nil {
		return
	}
	for _, key := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "output_tokens"} {
		if v, exists := u[key]; exists {
			if n, okInt := coerceNonNegInt64(v); okInt {
				u[key] = n
			}
		}
	}
	if details, ok := u["prompt_tokens_details"].(map[string]any); ok && details != nil {
		if v, exists := details["cached_tokens"]; exists {
			if n, okInt := coerceNonNegInt64(v); okInt {
				details["cached_tokens"] = n
			}
		}
	}
}

func coerceNonNegInt64(v any) (int64, bool) {
	switch tv := v.(type) {
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || tv < 0 {
			return 0, false
		}
		return int64(math.Round(tv)), true
	case int64:
		if tv < 0 {
			return 0, false
		}
		return tv, true
	case int:
		if tv < 0 {
			return 0, false
		}
		return int64(tv), true
	default:
		return 0, false
	}
}

func classifySSEErrorPayload(raw string, errVal any) *pluginabi.Error {
	msg := raw
	status := http.StatusBadGateway
	if em, ok := errVal.(map[string]any); ok {
		if m := firstNonEmpty(asString(em["message"]), asString(em["msg"]), asString(em["error"])); m != "" {
			msg = m
		}
		if code, okNum := em["status"].(float64); okNum && int(code) >= 400 && int(code) < 600 {
			status = int(code)
		} else if code, okNum := em["status_code"].(float64); okNum && int(code) >= 400 && int(code) < 600 {
			status = int(code)
		} else if code, okNum := em["code"].(float64); okNum && int(code) >= 400 && int(code) < 600 {
			status = int(code)
		}
	} else if s, ok := errVal.(string); ok && strings.TrimSpace(s) != "" {
		msg = strings.TrimSpace(s)
	}
	low := strings.ToLower(msg)
	switch {
	case status == http.StatusTooManyRequests || status == http.StatusPaymentRequired ||
		strings.Contains(low, "rate limit") || strings.Contains(low, "quota") ||
		strings.Contains(low, "insufficient") || strings.Contains(low, "credit") ||
		strings.Contains(low, "overloaded"):
		return &pluginabi.Error{
			Code:       pluginabi.ErrorCodeTransientRateLimit,
			Message:    "cpa-qwenwork: upstream stream error: " + truncateMsg(msg, 300),
			HTTPStatus: http.StatusTooManyRequests,
			Retryable:  true,
		}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fault("invalid_auth", "cpa-qwenwork: upstream stream auth error: "+truncateMsg(msg, 300), status)
	case isModelUnavailableError(status, []byte(msg)):
		return fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: "+truncateMsg(msg, 300), http.StatusNotFound)
	default:
		return &pluginabi.Error{
			Code:       "upstream_error",
			Message:    "cpa-qwenwork: upstream stream error: " + truncateMsg(msg, 300),
			HTTPStatus: status,
			Retryable:  status >= 500,
		}
	}
}

func truncateMsg(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

// aggregateSSECompletionIfNeeded converts an unexpected SSE response returned
// for a non-streaming OpenAI chat request into a single chat.completion JSON object.
func aggregateSSECompletionIfNeeded(raw []byte, contentType string) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw, false
	}
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")
	if !isSSE {
		if trimmed[0] == '{' {
			return raw, false
		}
		if !bytes.HasPrefix(trimmed, []byte("data:")) && !bytes.HasPrefix(trimmed, []byte("event:")) {
			return raw, false
		}
	}
	lines := strings.Split(string(trimmed), "\n")
	var (
		id           string
		model        string
		created      any
		finishReason any
		usage        any
		role         = "assistant"
		contentBuf   strings.Builder
		reasonBuf    strings.Builder
		toolByIndex  = map[int]map[string]any{}
		seenData     bool
	)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(payload), &chunk) != nil || chunk == nil {
			continue
		}
		seenData = true
		if id == "" {
			if s, ok := chunk["id"].(string); ok {
				id = s
			}
		}
		if model == "" {
			if s, ok := chunk["model"].(string); ok {
				model = s
			}
		}
		if created == nil && chunk["created"] != nil {
			created = chunk["created"]
		}
		if chunk["usage"] != nil {
			usage = chunk["usage"]
		}
		choices, _ := chunk["choices"].([]any)
		for _, ch := range choices {
			cm, ok := ch.(map[string]any)
			if !ok {
				continue
			}
			if cm["finish_reason"] != nil {
				finishReason = cm["finish_reason"]
			}
			delta, _ := cm["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			if r, ok := delta["role"].(string); ok && r != "" {
				role = r
			}
			if s, ok := delta["content"].(string); ok {
				contentBuf.WriteString(s)
			}
			if s, ok := delta["reasoning_content"].(string); ok {
				reasonBuf.WriteString(s)
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					tm, ok := tc.(map[string]any)
					if !ok {
						continue
					}
					idx := int(positiveInt64(tm["index"]))
					cur := toolByIndex[idx]
					if cur == nil {
						cur = map[string]any{
							"id":       "",
							"type":     "function",
							"function": map[string]any{"name": "", "arguments": ""},
						}
						toolByIndex[idx] = cur
					}
					if s, ok := tm["id"].(string); ok && s != "" {
						cur["id"] = s
					}
					if s, ok := tm["type"].(string); ok && s != "" {
						cur["type"] = s
					}
					if fn, ok := tm["function"].(map[string]any); ok {
						cfn := cur["function"].(map[string]any)
						if n, ok := fn["name"].(string); ok && n != "" {
							cfn["name"] = cfn["name"].(string) + n
						}
						if a, ok := fn["arguments"].(string); ok && a != "" {
							cfn["arguments"] = cfn["arguments"].(string) + a
						}
					}
				}
			}
		}
	}
	if !seenData {
		return raw, false
	}
	msg := map[string]any{"role": role, "content": contentBuf.String()}
	if reasonBuf.Len() > 0 {
		msg["reasoning_content"] = reasonBuf.String()
	}
	if len(toolByIndex) > 0 {
		tools := make([]map[string]any, 0, len(toolByIndex))
		for i := 0; i < len(toolByIndex); i++ {
			if t, ok := toolByIndex[i]; ok {
				tools = append(tools, t)
			}
		}
		msg["tool_calls"] = tools
		if contentBuf.Len() == 0 {
			msg["content"] = nil
		}
	}
	if finishReason == nil {
		finishReason = "stop"
	}
	out := map[string]any{
		"object":  "chat.completion",
		"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": finishReason}},
	}
	if id != "" {
		out["id"] = id
	}
	if model != "" {
		out["model"] = model
	}
	if created != nil {
		out["created"] = created
	}
	if usage != nil {
		out["usage"] = usage
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return raw, false
	}
	return encoded, true
}

// normalizeOpenAICompletionJSON cleans usage integers, routes leading <think>...</think>
// into reasoning_content, and rewrites the response model name on non-streaming responses.
func normalizeOpenAICompletionJSON(raw []byte, displayModel string) ([]byte, error) {
	filtered, err := filterCompletionThoughts(raw)
	if err != nil {
		return nil, &pluginabi.Error{
			Code:       "upstream_invalid_output",
			Message:    "cpa-qwenwork: " + err.Error(),
			HTTPStatus: http.StatusBadGateway,
			Retryable:  true,
		}
	}
	var doc map[string]any
	if json.Unmarshal(filtered, &doc) != nil || doc == nil {
		return filtered, nil
	}
	normalizeUsageIntegers(doc)
	if displayModel != "" {
		doc["model"] = displayModel
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return filtered, nil
	}
	return out, nil
}

package qwenwork

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

type wireProtocol string

const (
	protoOpenAIChat      wireProtocol = "openai"
	protoAnthropic       wireProtocol = "claude"
	protoOpenAIResponses wireProtocol = "openai-response"
)

func parseWireProtocol(format, sourceFormat string) (wireProtocol, error) {
	cand := strings.ToLower(strings.TrimSpace(format))
	if cand == "" {
		cand = strings.ToLower(strings.TrimSpace(sourceFormat))
	}
	switch cand {
	case "", "openai", "chat-completions", "openai/chat-completions", "openai-chat":
		return protoOpenAIChat, nil
	case "claude", "anthropic", "anthropic-messages", "anthropic/messages", "messages":
		return protoAnthropic, nil
	case "openai-response", "openai-responses", "openai/responses", "responses", "codex":
		return protoOpenAIResponses, nil
	default:
		return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: unsupported protocol format: "+cand, http.StatusBadRequest)
	}
}

func protocolFromCatalogFormat(fmtStr string) wireProtocol {
	switch strings.ToLower(strings.TrimSpace(fmtStr)) {
	case formatAnthropic, "anthropic", "claude":
		return protoAnthropic
	case formatOpenAIResponses, "openai-responses", "openai-response", "responses":
		return protoOpenAIResponses
	default:
		return protoOpenAIChat
	}
}

func endpointPathForProtocol(p wireProtocol) string {
	switch p {
	case protoAnthropic:
		return "/v1/messages"
	case protoOpenAIResponses:
		return "/v1/responses"
	default:
		return "/v1/chat/completions"
	}
}

// extractConversationSeed extracts a stable conversation key across OpenAI Chat,
// Anthropic Messages, and OpenAI Responses request bodies for MaaS prompt-cache affinity.
func extractConversationSeedForProtocol(body map[string]any, proto wireProtocol) string {
	if u, ok := body["user"].(string); ok && strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	if meta, ok := body["metadata"].(map[string]any); ok {
		if u, ok := meta["user_id"].(string); ok && strings.TrimSpace(u) != "" {
			return strings.TrimSpace(u)
		}
	}
	switch proto {
	case protoOpenAIResponses:
		if inst, ok := body["instructions"].(string); ok && strings.TrimSpace(inst) != "" {
			txt := strings.TrimSpace(inst)
			if len(txt) > 256 {
				txt = txt[:256]
			}
			return txt
		}
		if s, ok := body["input"].(string); ok && strings.TrimSpace(s) != "" {
			txt := strings.TrimSpace(s)
			if len(txt) > 256 {
				txt = txt[:256]
			}
			return txt
		}
		if arr, ok := body["input"].([]any); ok && len(arr) > 0 {
			if first, ok := arr[0].(map[string]any); ok {
				txt := extractPlainText(first["content"])
				if len(txt) > 256 {
					txt = txt[:256]
				}
				return strings.TrimSpace(txt)
			}
		}
	default:
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if first, ok := msgs[0].(map[string]any); ok {
				txt := extractPlainText(first["content"])
				if len(txt) > 256 {
					txt = txt[:256]
				}
				return strings.TrimSpace(txt)
			}
		}
	}
	return ""
}

// extractEffortFromBody reads caller-specified reasoning effort across all 3 protocols.
func extractEffortFromBody(body map[string]any, proto wireProtocol) string {
	if re, ok := body["reasoning_effort"].(string); ok && isValidEffort(strings.ToLower(strings.TrimSpace(re))) {
		return strings.ToLower(strings.TrimSpace(re))
	}
	switch proto {
	case protoAnthropic:
		if oc, ok := body["output_config"].(map[string]any); ok {
			if eff, ok := oc["effort"].(string); ok && isValidEffort(strings.ToLower(strings.TrimSpace(eff))) {
				return strings.ToLower(strings.TrimSpace(eff))
			}
		}
	case protoOpenAIResponses:
		if rObj, ok := body["reasoning"].(map[string]any); ok {
			if eff, ok := rObj["effort"].(string); ok && isValidEffort(strings.ToLower(strings.TrimSpace(eff))) {
				return strings.ToLower(strings.TrimSpace(eff))
			}
		}
	}
	return ""
}

func applyResponsesReasoningEffort(body map[string]any, effort string) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "none" {
		delete(body, "reasoning")
		return
	}
	if effort == "" {
		return
	}
	rObj, ok := body["reasoning"].(map[string]any)
	if !ok || rObj == nil {
		rObj = map[string]any{}
	}
	rObj["effort"] = effort
	if asString(rObj["summary"]) == "" {
		rObj["summary"] = "auto"
	}
	body["reasoning"] = rObj
}

// prepareNativeUpstreamBody preserves native features (cache_control, thinking, input items)
// when client protocol matches the model's native upstream protocol.
// stripClientTrackingFields removes third-party client session/user tracking fields
// on same-protocol passthrough so multi-account pools are not correlated upstream.
func stripClientTrackingFields(body map[string]any) {
	if body == nil {
		return
	}
	for _, key := range []string{
		"user",
		"prompt_cache_key",
		"session_id",
		"conversation_id",
		"previous_response_id",
	} {
		delete(body, key)
	}
	if meta, ok := body["metadata"].(map[string]any); ok && meta != nil {
		delete(meta, "user_id")
		delete(meta, "session_id")
		if len(meta) == 0 {
			delete(body, "metadata")
		}
	}
}

func prepareNativeUpstreamBody(raw map[string]any, model ModelMeta, upstreamModel string, proto wireProtocol, effort string, stream bool) map[string]any {
	body := deepCopyValue(raw).(map[string]any)
	protected := map[string]bool{
		"model": true, "messages": true, "system": true, "tools": true,
		"stream": true, "stream_options": true, "max_tokens": true,
		"max_completion_tokens": true,
		"instructions": true, "input": true, "max_output_tokens": true,
		"thinking": true, "output_config": true, "reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			if _, exists := body[k]; !exists {
				body[k] = deepCopyValue(v)
			}
		}
	}
	stripClientTrackingFields(body)
	body["model"] = upstreamModel
	body["stream"] = stream

	switch proto {
	case protoOpenAIChat:
		normalizeOpenAIChatDeveloperRoles(body)
		repairOpenAIChatToolHistory(body)
		if maxOut := modelOutputTokenLimit(model); maxOut > 0 {
			if reqMax := positiveInt64(body["max_tokens"]); reqMax > maxOut {
				body["max_tokens"] = maxOut
			}
			if reqMaxComp := positiveInt64(body["max_completion_tokens"]); reqMaxComp > maxOut {
				body["max_completion_tokens"] = maxOut
			}
		}
		if stream {
			if opts, ok := body["stream_options"].(map[string]any); ok && opts != nil {
				if _, has := opts["include_usage"]; !has {
					opts["include_usage"] = true
				}
			} else {
				body["stream_options"] = map[string]any{"include_usage": true}
			}
		}
		if effort != "" {
			if effort == "none" {
				delete(body, "reasoning_effort")
				body["enable_thinking"] = false
			} else {
				body["reasoning_effort"] = effort
			}
		}
		normalizeOpenAIChatToolImages(body)
		normalizeOpenAIChatEmptyContent(body)
	case protoAnthropic:
		if _, ok := body["max_tokens"]; !ok {
			maxOut := int64(8192)
			if model.MaxOutputTokens > 0 && model.MaxOutputTokens < 131072 {
				maxOut = model.MaxOutputTokens
			}
			body["max_tokens"] = maxOut
		}
		applyAnthropicThinkingAndEffort(body, effort, true)
	case protoOpenAIResponses:
		applyResponsesReasoningEffort(body, effort)
	}
	sanitizeToolSchemas(body, upstreamModel)
	return body
}

const (
	maxRequestImages      = 32
	maxRequestImageBytes  = 1 << 20 // 1 MiB decoded per data URL image
	maxRequestImagesTotal = 6 << 20 // 6 MiB decoded total
)

// normalizeOpenAIChatDeveloperRoles rewrites OpenAI role:"developer" messages
// to "system" for same-protocol QwenWork MaaS passthrough (avoids HTTP 400
// unknown role developer).
func normalizeOpenAIChatDeveloperRoles(body map[string]any) {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return
	}
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, ok := m["role"].(string); ok && strings.EqualFold(strings.TrimSpace(role), "developer") {
			m["role"] = "system"
		}
	}
}

const emptyContentPlaceholder = "(empty)"

func normalizeOpenAIChatToolResultID(m map[string]any) string {
	if !strings.EqualFold(strings.TrimSpace(asString(m["role"])), "tool") {
		return ""
	}
	return firstNonEmpty(strings.TrimSpace(asString(m["tool_call_id"])), strings.TrimSpace(asString(m["toolCallId"])))
}

func isNonEmptyTurnValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	case bool:
		return t
	default:
		return true
	}
}

// repairOpenAIChatToolHistory normalizes camelCase tool keys (toolCalls /
// toolCallId) and trims unanswered tool_calls within each assistant turn,
// keeping matched tool results adjacent to their assistant message while
// preserving all extra fields (reasoning_content, multimodal content, etc.).
func repairOpenAIChatToolHistory(body map[string]any) {
	rawMsgs, ok := body["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return
	}
	// First normalize camelCase keys across all message entries.
	normalized := make([]any, len(rawMsgs))
	for i, item := range rawMsgs {
		m, ok := item.(map[string]any)
		if !ok {
			normalized[i] = item
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		if role == "assistant" {
			if rawCalls, hasCamel := m["toolCalls"]; hasCamel {
				delete(m, "toolCalls")
				existing, hasSnake := m["tool_calls"].([]any)
				if !hasSnake || len(existing) == 0 {
					if calls, isSlice := rawCalls.([]any); isSlice {
						m["tool_calls"] = calls
					}
				}
			}
		} else if role == "tool" {
			if rawID, hasCamel := m["toolCallId"]; hasCamel {
				delete(m, "toolCallId")
				if strings.TrimSpace(asString(m["tool_call_id"])) == "" {
					if cid := strings.TrimSpace(asString(rawID)); cid != "" {
						m["tool_call_id"] = cid
					}
				}
			}
		}
		normalized[i] = m
	}

	out := make([]any, 0, len(normalized))
	changed := false
	for i := 0; i < len(normalized); {
		m, ok := normalized[i].(map[string]any)
		if !ok {
			out = append(out, normalized[i])
			i++
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		calls, hasCalls := m["tool_calls"].([]any)
		if role != "assistant" || !hasCalls || len(calls) == 0 {
			out = append(out, m)
			i++
			continue
		}
		i++
		end := i
		for end < len(normalized) {
			next, ok := normalized[end].(map[string]any)
			if ok && strings.EqualFold(strings.TrimSpace(asString(next["role"])), "assistant") {
				break
			}
			end++
		}
		turn := normalized[i:end]
		i = end

		answered := make(map[string]bool)
		for _, tm := range turn {
			if tmMap, ok := tm.(map[string]any); ok {
				if id := normalizeOpenAIChatToolResultID(tmMap); id != "" {
					answered[id] = true
				}
			}
		}
		surviving := make([]any, 0, len(calls))
		survivingIDs := make(map[string]bool)
		for _, c := range calls {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			cid := strings.TrimSpace(asString(cm["id"]))
			if cid != "" && answered[cid] {
				surviving = append(surviving, c)
				survivingIDs[cid] = true
			}
		}
		if len(surviving) == len(calls) {
			out = append(out, m)
			out = append(out, turn...)
			continue
		}
		changed = true
		delete(m, "tool_calls")
		if len(surviving) > 0 {
			m["tool_calls"] = surviving
		}
		out = append(out, m)
		for _, tm := range turn {
			if tmMap, ok := tm.(map[string]any); ok && survivingIDs[normalizeOpenAIChatToolResultID(tmMap)] {
				out = append(out, tm)
			}
		}
		for _, tm := range turn {
			tmMap, ok := tm.(map[string]any)
			if !ok || !survivingIDs[normalizeOpenAIChatToolResultID(tmMap)] {
				out = append(out, tm)
			}
		}
	}
	if changed {
		body["messages"] = out
	}
}

// normalizeOpenAIChatEmptyContent fills missing, nil, empty, or whitespace-only
// message content for user/tool/assistant turns to avoid QwenWork upstream 400
// ("Error in upstream response"). Non-prose assistant turns carrying tool_calls,
// function_call, reasoning_content, reasoning, refusal, or audio use a single
// space wire sentinel instead of "(empty)".
func normalizeOpenAIChatEmptyContent(body map[string]any) {
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return
	}
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
		if role != "user" && role != "tool" && role != "assistant" {
			continue
		}
		placeholder := emptyContentPlaceholder
		if role == "assistant" {
			for _, key := range []string{"tool_calls", "function_call", "reasoning_content", "reasoning", "refusal", "audio"} {
				if isNonEmptyTurnValue(m[key]) {
					placeholder = " "
					break
				}
			}
		}
		val, exists := m["content"]
		if !exists || val == nil {
			m["content"] = placeholder
			continue
		}
		switch c := val.(type) {
		case string:
			if strings.TrimSpace(c) == "" {
				m["content"] = placeholder
			}
		case []any:
			hasMeaningful := false
			for _, elem := range c {
				pm, ok := elem.(map[string]any)
				if !ok {
					if elem != nil {
						hasMeaningful = true
						break
					}
					continue
				}
				ptype := strings.ToLower(strings.TrimSpace(asString(pm["type"])))
				if ptype != "" && ptype != "text" {
					hasMeaningful = true
					break
				}
				if strings.TrimSpace(asString(pm["text"])) != "" {
					hasMeaningful = true
					break
				}
			}
			if !hasMeaningful {
				m["content"] = placeholder
			}
		}
	}
}

func decodedDataURLBytes(rawURL string) (int, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return 0, false
	}
	comma := strings.IndexByte(trimmed, ',')
	if comma < 0 {
		return 0, false
	}
	meta := strings.ToLower(trimmed[:comma])
	if !strings.Contains(meta, ";base64") {
		return len(trimmed) - comma - 1, true
	}
	payload := strings.TrimSpace(trimmed[comma+1:])
	// Strip ASCII whitespace inside base64 payloads before decoding length estimate.
	cleaned := strings.NewReplacer("\n", "", "\r", "", " ", "", "\t", "").Replace(payload)
	enc := base64.StdEncoding
	if !strings.Contains(cleaned, "=") && len(cleaned)%4 != 0 {
		enc = base64.RawStdEncoding
	}
	decoded, err := enc.DecodeString(cleaned)
	if err != nil {
		return (len(cleaned) * 3) / 4, true
	}
	return len(decoded), true
}

// validateOpenAIImageLimits enforces client-side preflight image count and
// decoded base64 byte limits matching upstream QwenWork MaaS constraints.
// External http(s) URLs count toward the image total only.
func validateOpenAIImageLimits(openAIBody map[string]any) error {
	msgs, ok := openAIBody["messages"].([]any)
	if !ok {
		return nil
	}
	var count, totalBytes int
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			ptype, _ := pm["type"].(string)
			if ptype != "image_url" && ptype != "input_image" {
				continue
			}
			var rawURL string
			switch v := pm["image_url"].(type) {
			case string:
				rawURL = v
			case map[string]any:
				rawURL, _ = v["url"].(string)
			}
			count++
			if count > maxRequestImages {
				return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: image_limit_exceeded: too many images (%d > %d)", count, maxRequestImages), http.StatusBadRequest)
			}
			if sz, isData := decodedDataURLBytes(rawURL); isData {
				if sz > maxRequestImageBytes {
					return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: image_limit_exceeded: image exceeds 1 MiB decoded limit (%d bytes)", sz), http.StatusBadRequest)
				}
				totalBytes += sz
				if totalBytes > maxRequestImagesTotal {
					return fault(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("cpa-qwenwork: image_limit_exceeded: total images exceed 6 MiB decoded limit (%d bytes)", totalBytes), http.StatusBadRequest)
				}
			}
		}
	}
	return nil
}

func positiveInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		if n > 0 {
			return int64(n)
		}
	case int64:
		if n > 0 {
			return n
		}
	case float64:
		if n > 0 && n < 1e15 {
			return int64(n)
		}
	case json.Number:
		if p, err := n.Int64(); err == nil && p > 0 {
			return p
		}
	}
	return 0
}

func modelOutputTokenLimit(model ModelMeta) int64 {
	if model.ModelParams != nil {
		if v := positiveInt64(model.ModelParams["max_output_tokens"]); v > 0 {
			return v
		}
	}
	if model.MaxOutputTokens > 0 {
		return model.MaxOutputTokens
	}
	return 0
}

// normalizeOpenAIChatToolImages surfaces any image_url parts embedded inside role="tool"
// messages into a trailing role="user" message so OpenAI-compatible upstreams don't drop them.
func normalizeOpenAIChatToolImages(body map[string]any) {
	rawMsgs, ok := body["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return
	}
	out := make([]any, 0, len(rawMsgs))
	changed := false
	for i := 0; i < len(rawMsgs); {
		m, ok := rawMsgs[i].(map[string]any)
		if !ok || asString(m["role"]) != "tool" {
			out = append(out, rawMsgs[i])
			i++
			continue
		}
		var trailingImages []any
		for i < len(rawMsgs) {
			tm, ok := rawMsgs[i].(map[string]any)
			if !ok || asString(tm["role"]) != "tool" {
				break
			}
			if parts, ok := tm["content"].([]any); ok {
				var texts []string
				hasImg := false
				for _, p := range parts {
					pm, _ := p.(map[string]any)
					if pm == nil {
						continue
					}
					switch asString(pm["type"]) {
					case "image_url":
						hasImg = true
						trailingImages = append(trailingImages, deepCopyValue(pm))
					case "text":
						if txt := asString(pm["text"]); txt != "" {
							texts = append(texts, txt)
						}
					}
				}
				if hasImg {
					changed = true
					tm["content"] = strings.Join(texts, "\n")
				}
			}
			out = append(out, tm)
			i++
		}
		if len(trailingImages) > 0 {
			content := append([]any{map[string]any{"type": "text", "text": "[tool result images]"}}, trailingImages...)
			out = append(out, map[string]any{
				"role":    "user",
				"content": content,
			})
		}
	}
	if changed {
		body["messages"] = out
	}
}

// ---------- Inbound → OpenAI Chat canonical converters ----------

func anthropicRequestToOpenAI(req map[string]any) map[string]any {
	msgs := make([]any, 0, 8)
	if sysRaw := req["system"]; sysRaw != nil {
		if txt := extractPlainText(sysRaw); txt != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": txt})
		}
	}
	if rawMsgs, ok := req["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
			if role == "" {
				role = "user"
			}
			converted := convertAnthropicMsgToOpenAI(role, m["content"])
			for _, cm := range converted {
				msgs = append(msgs, cm)
			}
		}
	}
	out := map[string]any{
		"messages": msgs,
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p", "thinking"} {
		if v, ok := req[k]; ok && v != nil {
			out[k] = deepCopyValue(v)
		}
	}
	if v, ok := req["stop_sequences"]; ok && v != nil {
		out["stop"] = deepCopyValue(v)
	}
	if meta, ok := req["metadata"].(map[string]any); ok {
		if uid := asString(meta["user_id"]); uid != "" {
			out["user"] = uid
		}
	}
	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		oaiTools := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := strings.TrimSpace(asString(t["name"]))
			if name == "" {
				continue
			}
			fn := map[string]any{"name": name}
			if desc := asString(t["description"]); desc != "" {
				fn["description"] = desc
			}
			if schema, ok := t["input_schema"]; ok && schema != nil {
				fn["parameters"] = deepCopyValue(schema)
			} else {
				fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			oaiTools = append(oaiTools, map[string]any{"type": "function", "function": fn})
		}
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
		}
	}
	if tc, ok := req["tool_choice"].(map[string]any); ok {
		switch strings.ToLower(strings.TrimSpace(asString(tc["type"]))) {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			if name := strings.TrimSpace(asString(tc["name"])); name != "" {
				out["tool_choice"] = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
	}
	return out
}

func convertAnthropicMsgToOpenAI(role string, content any) []map[string]any {
	switch c := content.(type) {
	case string:
		return []map[string]any{{"role": role, "content": c}}
	case []any:
		var out []map[string]any
		var parts []any
		var toolCalls []any
		var thinkBuf strings.Builder
		hasImg := false

		flushParts := func() {
			if len(parts) == 0 && len(toolCalls) == 0 && thinkBuf.Len() == 0 {
				return
			}
			msg := map[string]any{"role": role}
			if hasImg {
				msg["content"] = parts
			} else {
				var texts []string
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok {
						if txt := asString(pm["text"]); txt != "" {
							texts = append(texts, txt)
						}
					}
				}
				msg["content"] = strings.Join(texts, "\n")
			}
			if thinkBuf.Len() > 0 && role == "assistant" {
				msg["reasoning_content"] = thinkBuf.String()
			}
			if len(toolCalls) > 0 && role == "assistant" {
				msg["tool_calls"] = toolCalls
			}
			out = append(out, msg)
			parts = nil
			toolCalls = nil
			thinkBuf.Reset()
			hasImg = false
		}

		for _, rawBlk := range c {
			b, ok := rawBlk.(map[string]any)
			if !ok {
				continue
			}
			switch asString(b["type"]) {
			case "text":
				if txt := asString(b["text"]); txt != "" {
					parts = append(parts, map[string]any{"type": "text", "text": txt})
				}
			case "thinking":
				thinkBuf.WriteString(asString(b["thinking"]))
			case "image":
				if src, ok := b["source"].(map[string]any); ok {
					hasImg = true
					switch asString(src["type"]) {
					case "base64":
						mt := firstNonEmpty(asString(src["media_type"]), "image/png")
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": "data:" + mt + ";base64," + asString(src["data"])},
						})
					case "url":
						if u := asString(src["url"]); u != "" {
							parts = append(parts, map[string]any{
								"type":      "image_url",
								"image_url": map[string]any{"url": u},
							})
						}
					}
				}
			case "tool_use":
				argsBytes, _ := json.Marshal(b["input"])
				if len(argsBytes) == 0 || string(argsBytes) == "null" {
					argsBytes = []byte("{}")
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   firstNonEmpty(asString(b["id"]), "call_"+randomUUID()[:8]),
					"type": "function",
					"function": map[string]any{
						"name":      asString(b["name"]),
						"arguments": string(argsBytes),
					},
				})
			case "tool_result":
				flushParts()
				trContent := convertAnthropicToolResultContent(b["content"])
				out = append(out, map[string]any{
					"role":         "tool",
					"tool_call_id": asString(b["tool_use_id"]),
					"content":      trContent,
				})
			}
		}
		flushParts()
		return out
	default:
		return nil
	}
}

func convertAnthropicToolResultContent(content any) any {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var out []any
		hasImg := false
		var texts []string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch asString(m["type"]) {
			case "text":
				if txt := asString(m["text"]); txt != "" {
					texts = append(texts, txt)
					out = append(out, map[string]any{"type": "text", "text": txt})
				}
			case "image":
				if src, ok := m["source"].(map[string]any); ok {
					hasImg = true
					if asString(src["type"]) == "base64" {
						mt := firstNonEmpty(asString(src["media_type"]), "image/png")
						out = append(out, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": "data:" + mt + ";base64," + asString(src["data"])},
						})
					} else if u := asString(src["url"]); u != "" {
						out = append(out, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": u},
						})
					}
				}
			}
		}
		if hasImg {
			return out
		}
		return strings.Join(texts, "\n")
	default:
		return ""
	}
}

func responsesRequestToOpenAI(req map[string]any) map[string]any {
	msgs := make([]any, 0, 8)
	if inst := strings.TrimSpace(asString(req["instructions"])); inst != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": inst})
	}
	switch inp := req["input"].(type) {
	case string:
		if inp != "" {
			msgs = append(msgs, map[string]any{"role": "user", "content": inp})
		}
	case []any:
		for _, item := range inp {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch asString(m["type"]) {
			case "function_call":
				args := firstNonEmpty(asString(m["arguments"]), "{}")
				msgs = append(msgs, map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []any{
						map[string]any{
							"id":   firstNonEmpty(asString(m["call_id"]), asString(m["id"]), "call_"+randomUUID()[:8]),
							"type": "function",
							"function": map[string]any{
								"name":      asString(m["name"]),
								"arguments": args,
							},
						},
					},
				})
			case "function_call_output":
				outVal := convertResponsesContentToOpenAI(m["output"])
				msgs = append(msgs, map[string]any{
					"role":         "tool",
					"tool_call_id": firstNonEmpty(asString(m["call_id"]), asString(m["id"])),
					"content":      outVal,
				})
			case "message", "":
				role := firstNonEmpty(strings.ToLower(asString(m["role"])), "user")
				if role == "developer" {
					role = "system"
				}
				msgs = append(msgs, map[string]any{
					"role":    role,
					"content": convertResponsesContentToOpenAI(m["content"]),
				})
			}
		}
	}

	out := map[string]any{"messages": msgs}
	if v, ok := req["max_output_tokens"]; ok && v != nil {
		out["max_tokens"] = v
	} else if v, ok := req["max_tokens"]; ok && v != nil {
		out["max_tokens"] = v
	}
	for _, k := range []string{"temperature", "top_p", "reasoning_effort", "user"} {
		if v, ok := req[k]; ok && v != nil {
			out[k] = deepCopyValue(v)
		}
	}
	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		oaiTools := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fn, ok := t["function"].(map[string]any); ok {
				oaiTools = append(oaiTools, map[string]any{"type": "function", "function": deepCopyValue(fn)})
				continue
			}
			typ := asString(t["type"])
			if typ != "" && typ != "function" {
				continue
			}
			name := strings.TrimSpace(asString(t["name"]))
			if name == "" {
				continue
			}
			fn := map[string]any{"name": name}
			if desc := asString(t["description"]); desc != "" {
				fn["description"] = desc
			}
			if params := t["parameters"]; params != nil {
				fn["parameters"] = deepCopyValue(params)
			} else {
				fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			oaiTools = append(oaiTools, map[string]any{"type": "function", "function": fn})
		}
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
		}
	}
	if tc := req["tool_choice"]; tc != nil {
		out["tool_choice"] = deepCopyValue(tc)
	}
	return out
}

func convertResponsesContentToOpenAI(raw any) any {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var out []any
		var texts []string
		hasImg := false
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch asString(m["type"]) {
			case "input_text", "output_text", "text":
				if txt := asString(m["text"]); txt != "" {
					texts = append(texts, txt)
					out = append(out, map[string]any{"type": "text", "text": txt})
				}
			case "input_image":
				u := asString(m["image_url"])
				if u == "" {
					if iu, ok := m["image_url"].(map[string]any); ok {
						u = asString(iu["url"])
					}
				}
				if u != "" {
					hasImg = true
					out = append(out, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": u},
					})
				}
			}
		}
		if hasImg {
			return out
		}
		return strings.Join(texts, "\n")
	default:
		return ""
	}
}

// ---------- OpenAI Chat → Upstream Responses ----------

func openAIToResponsesRequest(req map[string]any, model ModelMeta, upstreamModel string, stream bool, effort string) map[string]any {
	out := map[string]any{}
	protected := map[string]bool{
		"model": true, "instructions": true, "input": true,
		"tools": true, "stream": true, "max_output_tokens": true,
		"reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			out[k] = deepCopyValue(v)
		}
	}
	var sysParts []string
	var inputItems []map[string]any
	if rawMsgs, ok := req["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(asString(m["role"])))
			switch role {
			case "system", "developer":
				if txt := extractPlainText(m["content"]); txt != "" {
					sysParts = append(sysParts, txt)
				}
			case "user":
				if parts := openAIContentToResponsesParts(m["content"]); len(parts) > 0 {
					inputItems = append(inputItems, map[string]any{
						"type": "message", "role": "user", "content": parts,
					})
				}
			case "assistant":
				if txt := extractPlainText(m["content"]); txt != "" {
					inputItems = append(inputItems, map[string]any{
						"type": "message", "role": "assistant",
						"content": []map[string]any{{"type": "output_text", "text": txt}},
					})
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, rawTC := range tcs {
						tc, ok := rawTC.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]any)
						inputItems = append(inputItems, map[string]any{
							"type":      "function_call",
							"call_id":   firstNonEmpty(asString(tc["id"]), "call_"+randomUUID()[:8]),
							"name":      asString(fn["name"]),
							"arguments": firstNonEmpty(asString(fn["arguments"]), "{}"),
						})
					}
				}
			case "tool":
				parts := openAIContentToResponsesParts(m["content"])
				var outputVal any = extractPlainText(m["content"])
				for _, p := range parts {
					if p["type"] == "input_image" {
						outputVal = parts
						break
					}
				}
				inputItems = append(inputItems, map[string]any{
					"type":    "function_call_output",
					"call_id": asString(m["tool_call_id"]),
					"output":  outputVal,
				})
			}
		}
	}
	out["model"] = upstreamModel
	out["input"] = inputItems
	out["stream"] = stream
	if len(sysParts) > 0 {
		out["instructions"] = strings.Join(sysParts, "\n\n")
	}
	if v, ok := req["max_completion_tokens"].(float64); ok && int(v) > 0 {
		out["max_output_tokens"] = int(v)
	} else if v, ok := req["max_tokens"].(float64); ok && int(v) > 0 {
		out["max_output_tokens"] = int(v)
	}
	if v, ok := req["temperature"]; ok && v != nil {
		out["temperature"] = v
	}
	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		rTools := make([]map[string]any, 0, len(rawTools))
		for _, item := range rawTools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := t["function"].(map[string]any)
			name := strings.TrimSpace(asString(fn["name"]))
			if name == "" {
				continue
			}
			params := fn["parameters"]
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			rTools = append(rTools, map[string]any{
				"type": "function", "name": name,
				"description": asString(fn["description"]),
				"parameters":  deepCopyValue(params),
			})
		}
		if len(rTools) > 0 {
			out["tools"] = rTools
		}
	}
	applyResponsesReasoningEffort(out, effort)
	return out
}

func openAIContentToResponsesParts(raw any) []map[string]any {
	switch c := raw.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []map[string]any{{"type": "input_text", "text": c}}
	case []any:
		out := make([]map[string]any, 0, len(c))
		for _, item := range c {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch asString(p["type"]) {
			case "text":
				if txt := asString(p["text"]); txt != "" {
					out = append(out, map[string]any{"type": "input_text", "text": txt})
				}
			case "image_url":
				var imgURL string
				switch iv := p["image_url"].(type) {
				case string:
					imgURL = strings.TrimSpace(iv)
				case map[string]any:
					imgURL = asString(iv["url"])
				}
				if imgURL != "" {
					out = append(out, map[string]any{"type": "input_image", "image_url": imgURL})
				}
			}
		}
		return out
	default:
		return nil
	}
}

// ---------- Upstream Responses → OpenAI Chat ----------

func responsesJSONToOpenAI(raw []byte, displayModel string) ([]byte, error) {
	var r map[string]any
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	var textBuf, thinkBuf strings.Builder
	var toolCalls []map[string]any
	if items, ok := r["output"].([]any); ok {
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch asString(m["type"]) {
			case "message":
				if content, ok := m["content"].([]any); ok {
					for _, c := range content {
						if cm, ok := c.(map[string]any); ok {
							textBuf.WriteString(asString(cm["text"]))
						}
					}
				}
			case "reasoning":
				if summary, ok := m["summary"].([]any); ok {
					for _, s := range summary {
						if sm, ok := s.(map[string]any); ok {
							thinkBuf.WriteString(asString(sm["text"]))
						}
					}
				}
			case "function_call":
				toolCalls = append(toolCalls, map[string]any{
					"id":   firstNonEmpty(asString(m["call_id"]), asString(m["id"])),
					"type": "function",
					"function": map[string]any{
						"name":      asString(m["name"]),
						"arguments": firstNonEmpty(asString(m["arguments"]), "{}"),
					},
				})
			}
		}
	}
	msg := map[string]any{"role": "assistant", "content": textBuf.String()}
	if thinkBuf.Len() > 0 {
		msg["reasoning_content"] = thinkBuf.String()
	}
	fr := "stop"
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
		fr = "tool_calls"
	}
	usage := map[string]any{"prompt_tokens": int64(0), "completion_tokens": int64(0), "total_tokens": int64(0)}
	if u, ok := r["usage"].(map[string]any); ok {
		inTok, _ := coerceNonNegInt64(u["input_tokens"])
		outTok, _ := coerceNonNegInt64(u["output_tokens"])
		usage["prompt_tokens"] = inTok
		usage["completion_tokens"] = outTok
		usage["total_tokens"] = inTok + outTok
		if details, ok := u["input_tokens_details"].(map[string]any); ok {
			if cached, ok := coerceNonNegInt64(details["cached_tokens"]); ok && cached > 0 {
				usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
			}
		}
	}
	out := map[string]any{
		"id":      firstNonEmpty(asString(r["id"]), "chatcmpl-"+randomUUID()[:12]),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   displayModel,
		"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": fr}},
		"usage":   usage,
	}
	return json.Marshal(out)
}

type responsesSSEToOpenAITranslator struct {
	id         string
	model      string
	created    int64
	sentRole   bool
	slotByOut  map[int]int
	slotByItem map[string]int
	nextSlot   int
	sawTools   bool
}

func newResponsesSSEToOpenAITranslator(model string) *responsesSSEToOpenAITranslator {
	return &responsesSSEToOpenAITranslator{
		id:         "chatcmpl-" + randomUUID()[:12],
		model:      model,
		created:    time.Now().Unix(),
		slotByOut:  map[int]int{},
		slotByItem: map[string]int{},
	}
}

func (t *responsesSSEToOpenAITranslator) translateData(eventName, data string) ([][]byte, error) {
	var parsed map[string]any
	if json.Unmarshal([]byte(data), &parsed) != nil {
		return nil, nil
	}
	typ := firstNonEmpty(asString(parsed["type"]), eventName)
	var out [][]byte
	emit := func(delta map[string]any, finish any, usage map[string]any) {
		if !t.sentRole {
			t.sentRole = true
			if delta == nil {
				delta = map[string]any{}
			}
			delta["role"] = "assistant"
		}
		if delta == nil {
			delta = map[string]any{}
		}
		frame := map[string]any{
			"id":      t.id,
			"object":  "chat.completion.chunk",
			"created": t.created,
			"model":   t.model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if usage != nil {
			frame["usage"] = usage
		}
		if b, err := json.Marshal(frame); err == nil {
			out = append(out, b)
		}
	}

	switch typ {
	case "error", "response.failed":
		return nil, classifySSEErrorPayload(data, parsed["error"])
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if d := asString(parsed["delta"]); d != "" {
			emit(map[string]any{"reasoning_content": d}, nil, nil)
		}
	case "response.output_text.delta":
		if d := asString(parsed["delta"]); d != "" {
			emit(map[string]any{"content": d}, nil, nil)
		}
	case "response.output_item.added":
		if item, ok := parsed["item"].(map[string]any); ok && asString(item["type"]) == "function_call" {
			t.sawTools = true
			slot := t.nextSlot
			t.nextSlot++
			t.slotByOut[int(asFloat(parsed["output_index"]))] = slot
			if itemID := asString(item["id"]); itemID != "" {
				t.slotByItem[itemID] = slot
			}
			emit(map[string]any{
				"tool_calls": []map[string]any{
					{
						"index": slot,
						"id":    firstNonEmpty(asString(item["call_id"]), asString(item["id"]), "call_"+randomUUID()[:8]),
						"type":  "function",
						"function": map[string]any{
							"name":      asString(item["name"]),
							"arguments": "",
						},
					},
				},
			}, nil, nil)
		}
	case "response.function_call_arguments.delta":
		if d := asString(parsed["delta"]); d != "" {
			slot, ok := t.slotByItem[asString(parsed["item_id"])]
			if !ok {
				slot, ok = t.slotByOut[int(asFloat(parsed["output_index"]))]
			}
			if ok {
				emit(map[string]any{
					"tool_calls": []map[string]any{{"index": slot, "function": map[string]any{"arguments": d}}},
				}, nil, nil)
			}
		}
	case "response.completed", "response.incomplete":
		fr := "stop"
		if typ == "response.incomplete" {
			fr = "length"
		} else if t.sawTools {
			fr = "tool_calls"
		}
		var usage map[string]any
		if resp, ok := parsed["response"].(map[string]any); ok {
			if u, ok := resp["usage"].(map[string]any); ok {
				inTok, _ := coerceNonNegInt64(u["input_tokens"])
				outTok, _ := coerceNonNegInt64(u["output_tokens"])
				usage = map[string]any{
					"prompt_tokens":     inTok,
					"completion_tokens": outTok,
					"total_tokens":      inTok + outTok,
				}
				if details, ok := u["input_tokens_details"].(map[string]any); ok {
					if cached, ok := coerceNonNegInt64(details["cached_tokens"]); ok && cached > 0 {
						usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
					}
				}
			}
		}
		emit(nil, fr, usage)
		out = append(out, []byte("[DONE]"))
	}
	return out, nil
}

// ---------- OpenAI Chat → Client Anthropic ----------

func extractOpenAIUsageWithCache(u map[string]any) (uncachedInput, outputTok, cachedRead int64) {
	if u == nil {
		return 0, 0, 0
	}
	promptTotal, _ := coerceNonNegInt64(u["prompt_tokens"])
	outputTok, _ = coerceNonNegInt64(u["completion_tokens"])
	if details, ok := u["prompt_tokens_details"].(map[string]any); ok && details != nil {
		cachedRead, _ = coerceNonNegInt64(details["cached_tokens"])
	}
	if cachedRead > promptTotal {
		cachedRead = promptTotal
	}
	uncachedInput = promptTotal - cachedRead
	return uncachedInput, outputTok, cachedRead
}

func openAIJSONToAnthropic(raw []byte, displayModel string) ([]byte, error) {
	var o map[string]any
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	var blocks []map[string]any
	stopReason := "end_turn"
	if choices, ok := o["choices"].([]any); ok && len(choices) > 0 {
		ch, _ := choices[0].(map[string]any)
		switch asString(ch["finish_reason"]) {
		case "tool_calls":
			stopReason = "tool_use"
		case "length":
			stopReason = "max_tokens"
		}
		if msg, ok := ch["message"].(map[string]any); ok {
			if rc := asString(msg["reasoning_content"]); rc != "" {
				blocks = append(blocks, map[string]any{"type": "thinking", "thinking": rc})
			}
			if txt := asString(msg["content"]); txt != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": txt})
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					tc, ok := rawTC.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := tc["function"].(map[string]any)
					var inputObj any = map[string]any{}
					if args := asString(fn["arguments"]); strings.TrimSpace(args) != "" {
						var parsed any
						if json.Unmarshal([]byte(args), &parsed) == nil {
							inputObj = parsed
						}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    firstNonEmpty(asString(tc["id"]), "toolu_"+randomUUID()[:8]),
						"name":  asString(fn["name"]),
						"input": inputObj,
					})
				}
			}
		}
	}
	inTok, outTok, cachedRead := extractOpenAIUsageWithCache(asMap(o["usage"]))
	usage := map[string]any{"input_tokens": inTok, "output_tokens": outTok}
	if cachedRead > 0 {
		usage["cache_read_input_tokens"] = cachedRead
	}
	out := map[string]any{
		"id":          firstNonEmpty(asString(o["id"]), "msg_"+randomUUID()[:12]),
		"type":        "message",
		"role":        "assistant",
		"model":       displayModel,
		"content":     blocks,
		"stop_reason": stopReason,
		"usage":       usage,
	}
	return json.Marshal(out)
}

type openAISSEToAnthropicTranslator struct {
	id         string
	model      string
	started    bool
	nextBlock  int
	activeKind string // "", "text", "thinking", "tool"
	activeIdx  int
	toolBlocks map[int]int
	finish     string
	sawTool    bool
	inTok      int64
	outTok     int64
	cachedRead int64
	finished   bool
}

func newOpenAISSEToAnthropicTranslator(model string) *openAISSEToAnthropicTranslator {
	return &openAISSEToAnthropicTranslator{
		id:         "msg_" + randomUUID()[:12],
		model:      model,
		toolBlocks: map[int]int{},
	}
}

func formatSSEEvent(event string, obj any) []byte {
	b, _ := json.Marshal(obj)
	return []byte("event: " + event + "\ndata: " + string(b) + "\n\n")
}

func (t *openAISSEToAnthropicTranslator) pushData(data []byte) [][]byte {
	if string(data) == "[DONE]" {
		return t.finalize()
	}
	var chunk map[string]any
	if json.Unmarshal(data, &chunk) != nil {
		return nil
	}
	if id := asString(chunk["id"]); id != "" && !t.started {
		t.id = id
	}
	var out [][]byte
	ensureStart := func() {
		if t.started {
			return
		}
		t.started = true
		out = append(out, formatSSEEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":          t.id,
				"type":        "message",
				"role":        "assistant",
				"model":       t.model,
				"content":     []any{},
				"stop_reason": nil,
				"usage":       map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		}))
	}
	closeActive := func() {
		if t.activeKind == "" {
			return
		}
		out = append(out, formatSSEEvent("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": t.activeIdx,
		}))
		t.activeKind = ""
	}

	if u, ok := chunk["usage"].(map[string]any); ok {
		t.inTok, t.outTok, t.cachedRead = extractOpenAIUsageWithCache(u)
	}

	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return out
	}
	ch, _ := choices[0].(map[string]any)
	delta, _ := ch["delta"].(map[string]any)
	if delta != nil {
		if rc := asString(delta["reasoning_content"]); rc != "" {
			ensureStart()
			if t.activeKind != "thinking" {
				closeActive()
				t.activeIdx = t.nextBlock
				t.nextBlock++
				t.activeKind = "thinking"
				out = append(out, formatSSEEvent("content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         t.activeIdx,
					"content_block": map[string]any{"type": "thinking", "thinking": ""},
				}))
			}
			out = append(out, formatSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": t.activeIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": rc},
			}))
		}
		if txt := asString(delta["content"]); txt != "" {
			ensureStart()
			if t.activeKind != "text" {
				closeActive()
				t.activeIdx = t.nextBlock
				t.nextBlock++
				t.activeKind = "text"
				out = append(out, formatSSEEvent("content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         t.activeIdx,
					"content_block": map[string]any{"type": "text", "text": ""},
				}))
			}
			out = append(out, formatSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": t.activeIdx,
				"delta": map[string]any{"type": "text_delta", "text": txt},
			}))
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc, _ := rawTC.(map[string]any)
				if tc == nil {
					continue
				}
				ensureStart()
				t.sawTool = true
				tcIdx := int(asFloat(tc["index"]))
				fn, _ := tc["function"].(map[string]any)
				blkIdx, exists := t.toolBlocks[tcIdx]
				if !exists {
					closeActive()
					blkIdx = t.nextBlock
					t.nextBlock++
					t.toolBlocks[tcIdx] = blkIdx
					t.activeIdx = blkIdx
					t.activeKind = "tool"
					out = append(out, formatSSEEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": blkIdx,
						"content_block": map[string]any{
							"type":  "tool_use",
							"id":    firstNonEmpty(asString(tc["id"]), "toolu_"+randomUUID()[:8]),
							"name":  asString(fn["name"]),
							"input": map[string]any{},
						},
					}))
				}
				if args := asString(fn["arguments"]); args != "" {
					out = append(out, formatSSEEvent("content_block_delta", map[string]any{
						"type":  "content_block_delta",
						"index": blkIdx,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
					}))
				}
			}
		}
	}
	if fr := asString(ch["finish_reason"]); fr != "" {
		switch fr {
		case "tool_calls":
			t.finish = "tool_use"
		case "length":
			t.finish = "max_tokens"
		default:
			t.finish = "end_turn"
		}
	}
	return out
}

func (t *openAISSEToAnthropicTranslator) finalize() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true
	var out [][]byte
	if !t.started {
		t.started = true
		out = append(out, formatSSEEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":          t.id,
				"type":        "message",
				"role":        "assistant",
				"model":       t.model,
				"content":     []any{},
				"stop_reason": nil,
				"usage":       map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		}))
	}
	if t.activeKind != "" {
		out = append(out, formatSSEEvent("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": t.activeIdx,
		}))
		t.activeKind = ""
	}
	sr := t.finish
	if sr == "" {
		if t.sawTool {
			sr = "tool_use"
		} else {
			sr = "end_turn"
		}
	}
	usage := map[string]any{"input_tokens": t.inTok, "output_tokens": t.outTok}
	if t.cachedRead > 0 {
		usage["cache_read_input_tokens"] = t.cachedRead
	}
	out = append(out, formatSSEEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": sr, "stop_sequence": nil},
		"usage": usage,
	}))
	out = append(out, formatSSEEvent("message_stop", map[string]any{"type": "message_stop"}))
	return out
}

// ---------- OpenAI Chat → Client Responses ----------

func openAIJSONToResponses(raw []byte, displayModel string) ([]byte, error) {
	var o map[string]any
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	output := []map[string]any{}
	if choices, ok := o["choices"].([]any); ok && len(choices) > 0 {
		ch, _ := choices[0].(map[string]any)
		if msg, ok := ch["message"].(map[string]any); ok {
			if rc := asString(msg["reasoning_content"]); rc != "" {
				output = append(output, map[string]any{
					"id":      "rs_" + randomUUID()[:12],
					"type":    "reasoning",
					"summary": []map[string]any{{"type": "summary_text", "text": rc}},
				})
			}
			if txt := asString(msg["content"]); txt != "" {
				output = append(output, map[string]any{
					"id":      "msg_" + randomUUID()[:12],
					"type":    "message",
					"role":    "assistant",
					"status":  "completed",
					"content": []map[string]any{{"type": "output_text", "text": txt, "annotations": []any{}}},
				})
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					tc, ok := rawTC.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := tc["function"].(map[string]any)
					cid := firstNonEmpty(asString(tc["id"]), "call_"+randomUUID()[:8])
					output = append(output, map[string]any{
						"id":        "fc_" + randomUUID()[:12],
						"type":      "function_call",
						"call_id":   cid,
						"name":      asString(fn["name"]),
						"arguments": firstNonEmpty(asString(fn["arguments"]), "{}"),
						"status":    "completed",
					})
				}
			}
		}
	}
	inTok, outTok, cached := extractOpenAIUsageWithCache(asMap(o["usage"]))
	totalIn := inTok + cached
	usage := map[string]any{
		"input_tokens":  totalIn,
		"output_tokens": outTok,
		"total_tokens":  totalIn + outTok,
	}
	if cached > 0 {
		usage["input_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	out := map[string]any{
		"id":         firstNonEmpty(asString(o["id"]), "resp_"+randomUUID()[:12]),
		"object":     "response",
		"created_at": time.Now().Unix(),
		"status":     "completed",
		"model":      displayModel,
		"output":     output,
		"usage":      usage,
	}
	return json.Marshal(out)
}

type openAISSEToResponsesTranslator struct {
	id         string
	model      string
	created    int64
	started    bool
	msgItemID  string
	textOutIdx int
	nextOutIdx int
	textBuf    strings.Builder
	toolState  map[int]*respToolState
	inTok      int64
	outTok     int64
	cached     int64
	finished   bool
}

type respToolState struct {
	itemID string
	callID string
	name   string
	outIdx int
	args   strings.Builder
}

func newOpenAISSEToResponsesTranslator(model string) *openAISSEToResponsesTranslator {
	return &openAISSEToResponsesTranslator{
		id:         "resp_" + randomUUID()[:12],
		model:      model,
		created:    time.Now().Unix(),
		textOutIdx: -1,
		toolState:  map[int]*respToolState{},
	}
}

func (t *openAISSEToResponsesTranslator) pushData(data []byte) [][]byte {
	if string(data) == "[DONE]" {
		return t.finalize()
	}
	var chunk map[string]any
	if json.Unmarshal(data, &chunk) != nil {
		return nil
	}
	var out [][]byte
	ensureStart := func() {
		if t.started {
			return
		}
		t.started = true
		out = append(out, formatSSEEvent("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": t.id, "object": "response", "created_at": t.created,
				"status": "in_progress", "model": t.model, "output": []any{},
			},
		}))
	}
	if u, ok := chunk["usage"].(map[string]any); ok {
		t.inTok, t.outTok, t.cached = extractOpenAIUsageWithCache(u)
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return out
	}
	ch, _ := choices[0].(map[string]any)
	delta, _ := ch["delta"].(map[string]any)
	if delta != nil {
		if rc := asString(delta["reasoning_content"]); rc != "" {
			ensureStart()
			out = append(out, formatSSEEvent("response.reasoning_summary_text.delta", map[string]any{
				"type":  "response.reasoning_summary_text.delta",
				"delta": rc,
			}))
		}
		if txt := asString(delta["content"]); txt != "" {
			ensureStart()
			if t.textOutIdx < 0 {
				t.textOutIdx = t.nextOutIdx
				t.nextOutIdx++
				t.msgItemID = "msg_" + randomUUID()[:12]
				out = append(out, formatSSEEvent("response.output_item.added", map[string]any{
					"type":         "response.output_item.added",
					"output_index": t.textOutIdx,
					"item": map[string]any{
						"id": t.msgItemID, "type": "message", "role": "assistant",
						"status": "in_progress", "content": []any{},
					},
				}))
			}
			t.textBuf.WriteString(txt)
			out = append(out, formatSSEEvent("response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       t.msgItemID,
				"output_index":  t.textOutIdx,
				"content_index": 0,
				"delta":         txt,
			}))
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc, _ := rawTC.(map[string]any)
				if tc == nil {
					continue
				}
				ensureStart()
				tcIdx := int(asFloat(tc["index"]))
				fn, _ := tc["function"].(map[string]any)
				st, exists := t.toolState[tcIdx]
				if !exists {
					st = &respToolState{
						itemID: "fc_" + randomUUID()[:12],
						callID: firstNonEmpty(asString(tc["id"]), "call_"+randomUUID()[:8]),
						name:   asString(fn["name"]),
						outIdx: t.nextOutIdx,
					}
					t.nextOutIdx++
					t.toolState[tcIdx] = st
					out = append(out, formatSSEEvent("response.output_item.added", map[string]any{
						"type":         "response.output_item.added",
						"output_index": st.outIdx,
						"item": map[string]any{
							"id": st.itemID, "type": "function_call", "call_id": st.callID,
							"name": st.name, "arguments": "", "status": "in_progress",
						},
					}))
				}
				if args := asString(fn["arguments"]); args != "" {
					st.args.WriteString(args)
					out = append(out, formatSSEEvent("response.function_call_arguments.delta", map[string]any{
						"type":         "response.function_call_arguments.delta",
						"item_id":      st.itemID,
						"output_index": st.outIdx,
						"delta":        args,
					}))
				}
			}
		}
	}
	return out
}

func (t *openAISSEToResponsesTranslator) finalize() [][]byte {
	if t.finished {
		return nil
	}
	t.finished = true
	var out [][]byte
	if !t.started {
		t.started = true
		out = append(out, formatSSEEvent("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": t.id, "object": "response", "created_at": t.created,
				"status": "in_progress", "model": t.model, "output": []any{},
			},
		}))
	}
	items := []map[string]any{}
	if t.textOutIdx >= 0 {
		msgItem := map[string]any{
			"id": t.msgItemID, "type": "message", "role": "assistant", "status": "completed",
			"content": []map[string]any{{"type": "output_text", "text": t.textBuf.String(), "annotations": []any{}}},
		}
		items = append(items, msgItem)
		out = append(out, formatSSEEvent("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "item_id": t.msgItemID,
			"output_index": t.textOutIdx, "content_index": 0, "text": t.textBuf.String(),
		}))
		out = append(out, formatSSEEvent("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": t.textOutIdx, "item": msgItem,
		}))
	}
	keys := make([]int, 0, len(t.toolState))
	for k := range t.toolState {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		st := t.toolState[k]
		fcItem := map[string]any{
			"id": st.itemID, "type": "function_call", "call_id": st.callID,
			"name": st.name, "arguments": st.args.String(), "status": "completed",
		}
		items = append(items, fcItem)
		out = append(out, formatSSEEvent("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": st.outIdx, "item": fcItem,
		}))
	}
	totalIn := t.inTok + t.cached
	usage := map[string]any{
		"input_tokens": totalIn, "output_tokens": t.outTok, "total_tokens": totalIn + t.outTok,
	}
	if t.cached > 0 {
		usage["input_tokens_details"] = map[string]any{"cached_tokens": t.cached}
	}
	out = append(out, formatSSEEvent("response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": t.id, "object": "response", "created_at": t.created,
			"status": "completed", "model": t.model, "output": items, "usage": usage,
		},
	}))
	return out
}

// ---------- Native passthrough model rewrite helpers ----------

func rewriteModelFieldJSON(raw []byte, displayModel string) []byte {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	if displayModel != "" {
		m["model"] = displayModel
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func rewriteNativeAnthropicData(data, displayModel string) ([]byte, error) {
	var ev map[string]any
	if json.Unmarshal([]byte(data), &ev) != nil || ev == nil {
		return []byte(data), nil
	}
	if asString(ev["type"]) == "error" {
		return nil, classifySSEErrorPayload(data, ev["error"])
	}
	if msg, ok := ev["message"].(map[string]any); ok && displayModel != "" {
		msg["model"] = displayModel
	}
	if displayModel != "" {
		if _, has := ev["model"]; has {
			ev["model"] = displayModel
		}
	}
	return json.Marshal(ev)
}

func rewriteNativeResponsesData(eventName, data, displayModel string) ([]byte, error) {
	var ev map[string]any
	if json.Unmarshal([]byte(data), &ev) != nil || ev == nil {
		return []byte(data), nil
	}
	typ := firstNonEmpty(asString(ev["type"]), eventName)
	if typ == "error" || typ == "response.failed" {
		return nil, classifySSEErrorPayload(data, ev["error"])
	}
	if resp, ok := ev["response"].(map[string]any); ok && displayModel != "" {
		resp["model"] = displayModel
	}
	return json.Marshal(ev)
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

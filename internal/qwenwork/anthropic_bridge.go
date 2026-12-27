package qwenwork

import (
	"encoding/json"
	"strings"
	"time"
)

// openAIToAnthropicRequest converts an OpenAI Chat Completions payload into an
// Anthropic Messages payload for QwenWork models declared with format="anthropic/messages"
// (such as qwen4-max, minimax-m4, minimax-m3.1-flash).
// It preserves tool_result images, places ephemeral prompt-cache breakpoints, injects
// non-protected model_params, and maps reasoning effort to adaptive/disabled thinking.
func openAIToAnthropicRequest(body map[string]any, model ModelMeta, upstreamModel string, stream bool, effort string) map[string]any {
	out := map[string]any{}
	protected := map[string]bool{
		"model": true, "messages": true, "system": true, "tools": true,
		"stream": true, "max_tokens": true, "thinking": true, "output_config": true,
		"reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			out[k] = deepCopyValue(v)
		}
	}
	out["model"] = upstreamModel
	out["stream"] = stream

	maxTokens := 8192
	if model.MaxOutputTokens > 0 && model.MaxOutputTokens < 131072 {
		maxTokens = int(model.MaxOutputTokens)
	}
	if v, ok := body["max_completion_tokens"].(float64); ok && int(v) > 0 {
		maxTokens = int(v)
	} else if v, ok := body["max_tokens"].(float64); ok && int(v) > 0 {
		maxTokens = int(v)
	}
	out["max_tokens"] = maxTokens

	if temp, ok := body["temperature"].(float64); ok {
		out["temperature"] = temp
	}
	if topP, ok := body["top_p"].(float64); ok {
		out["top_p"] = topP
	}
	if stop, ok := body["stop"]; ok && stop != nil {
		switch sv := stop.(type) {
		case string:
			if sv != "" {
				out["stop_sequences"] = []string{sv}
			}
		case []any:
			if len(sv) > 0 {
				out["stop_sequences"] = sv
			}
		}
	}

	var sysBlocks []map[string]any
	var msgs []map[string]any

	if rawMsgs, ok := body["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			switch role {
			case "system", "developer":
				if txt := extractPlainText(m["content"]); txt != "" {
					sysBlocks = append(sysBlocks, map[string]any{"type": "text", "text": txt})
				}
			case "tool":
				callID, _ := m["tool_call_id"].(string)
				contentBlocks := openAIContentToAnthropicBlocks(m["content"])
				var toolContent any = extractPlainText(m["content"])
				hasImg := false
				for _, b := range contentBlocks {
					if bm, ok := b.(map[string]any); ok && bm["type"] == "image" {
						hasImg = true
						break
					}
				}
				if hasImg {
					toolContent = contentBlocks
				}
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     toolContent,
				}
				msgs = appendAnthropicMessage(msgs, "user", []any{block})
			case "assistant":
				blocks := openAIContentToAnthropicBlocks(m["content"])
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, rawTC := range tcs {
						tc, ok := rawTC.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]any)
						name, _ := fn["name"].(string)
						argStr, _ := fn["arguments"].(string)
						var inputObj any = map[string]any{}
						if strings.TrimSpace(argStr) != "" {
							var parsed any
							if json.Unmarshal([]byte(argStr), &parsed) == nil {
								inputObj = parsed
							}
						}
						blocks = append(blocks, map[string]any{
							"type":  "tool_use",
							"id":    firstNonEmpty(asString(tc["id"]), "toolu_"+randomUUID()[:8]),
							"name":  name,
							"input": inputObj,
						})
					}
				}
				if len(blocks) > 0 {
					msgs = appendAnthropicMessage(msgs, "assistant", blocks)
				}
			default:
				blocks := openAIContentToAnthropicBlocks(m["content"])
				if len(blocks) > 0 {
					msgs = appendAnthropicMessage(msgs, "user", blocks)
				}
			}
		}
	}

	// Place ephemeral prompt-cache breakpoints on system, last user block, and last tool.
	if len(sysBlocks) > 0 {
		sysBlocks[len(sysBlocks)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
		out["system"] = sysBlocks
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i]["role"] == "user" {
			if blks, ok := msgs[i]["content"].([]any); ok && len(blks) > 0 {
				if last, ok := blks[len(blks)-1].(map[string]any); ok && last["type"] != "tool_use" {
					last["cache_control"] = map[string]string{"type": "ephemeral"}
				}
			}
			break
		}
	}
	out["messages"] = msgs

	if rawTools, ok := body["tools"].([]any); ok && len(rawTools) > 0 {
		anthTools := make([]map[string]any, 0, len(rawTools))
		for _, rt := range rawTools {
			tm, ok := rt.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := tm["function"].(map[string]any)
			name, _ := fn["name"].(string)
			if name == "" {
				continue
			}
			schema, ok := fn["parameters"].(map[string]any)
			if !ok || schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tEntry := map[string]any{
				"name":         name,
				"input_schema": schema,
			}
			if desc, _ := fn["description"].(string); desc != "" {
				tEntry["description"] = desc
			}
			anthTools = append(anthTools, tEntry)
		}
		if len(anthTools) > 0 {
			anthTools[len(anthTools)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
			out["tools"] = anthTools
		}
	}

	// Preserve explicit caller budget_tokens if provided; otherwise use adaptive/disabled thinking.
	if existing, ok := body["thinking"].(map[string]any); ok && existing != nil {
		if bt, okBT := existing["budget_tokens"].(float64); okBT && bt >= 1024 {
			out["thinking"] = deepCopyValue(existing)
			return out
		}
	}
	applyAnthropicThinkingAndEffort(out, effort, false)
	return out
}

func applyAnthropicThinkingAndEffort(body map[string]any, effort string, preserveExisting bool) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "none" {
		body["thinking"] = map[string]any{"type": "disabled"}
		if oc, ok := body["output_config"].(map[string]any); ok {
			delete(oc, "effort")
			if len(oc) == 0 {
				delete(body, "output_config")
			}
		}
		return
	}
	if effort == "" && !preserveExisting {
		return
	}
	hasValidThinking := false
	if preserveExisting {
		if existing, ok := body["thinking"].(map[string]any); ok && existing != nil {
			typ := strings.ToLower(asString(existing["type"]))
			if typ != "" && typ != "disabled" {
				hasValidThinking = true
			}
		}
	}
	if !hasValidThinking && effort != "" {
		body["thinking"] = map[string]any{"type": "adaptive"}
	}
	if effort != "" {
		oc, ok := body["output_config"].(map[string]any)
		if !ok || oc == nil {
			oc = map[string]any{}
		}
		oc["effort"] = effort
		body["output_config"] = oc
	}
}

func effortToBudget(effort string, maxTokens int) int {
	var b int
	switch effort {
	case "low":
		b = 2048
	case "medium":
		b = 8192
	case "high":
		b = 16384
	case "xhigh":
		b = 32768
	default:
		return 0
	}
	if maxTokens > 1024 && b >= maxTokens {
		b = maxTokens - 256
	}
	return b
}

func appendAnthropicMessage(msgs []map[string]any, role string, blocks []any) []map[string]any {
	if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == role {
		if existing, ok := msgs[len(msgs)-1]["content"].([]any); ok {
			msgs[len(msgs)-1]["content"] = append(existing, blocks...)
			return msgs
		}
	}
	return append(msgs, map[string]any{
		"role":    role,
		"content": blocks,
	})
}

func extractPlainText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func openAIContentToAnthropicBlocks(content any) []any {
	switch v := content.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": v}}
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text":
				if txt, _ := m["text"].(string); txt != "" {
					out = append(out, map[string]any{"type": "text", "text": txt})
				}
			case "image_url":
				var rawURL string
				switch iv := m["image_url"].(type) {
				case string:
					rawURL = strings.TrimSpace(iv)
				case map[string]any:
					rawURL, _ = iv["url"].(string)
				}
				if strings.HasPrefix(rawURL, "data:") {
					if semi := strings.Index(rawURL, ";base64,"); semi > 5 {
						mediaType := rawURL[5:semi]
						b64 := rawURL[semi+8:]
						out = append(out, map[string]any{
							"type": "image",
							"source": map[string]any{
								"type":       "base64",
								"media_type": mediaType,
								"data":       b64,
							},
						})
					}
				} else if rawURL != "" {
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type": "url",
							"url":  rawURL,
						},
					})
				}
			}
		}
		return out
	default:
		return nil
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func mapAnthropicStopReason(reason string) string {
	switch reason {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

// anthropicResponseToOpenAI converts a non-streaming Anthropic Messages response into OpenAI Chat Completions JSON.
func anthropicResponseToOpenAI(raw []byte, responseModel string) ([]byte, error) {
	var a struct {
		ID         string `json:"id"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}

	var textBuf, thinkBuf strings.Builder
	var toolCalls []map[string]any
	for _, blk := range a.Content {
		switch blk.Type {
		case "text":
			textBuf.WriteString(blk.Text)
		case "thinking":
			thinkBuf.WriteString(blk.Thinking)
		case "tool_use":
			args := "{}"
			if len(blk.Input) > 0 {
				args = string(blk.Input)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   blk.ID,
				"type": "function",
				"function": map[string]any{
					"name":      blk.Name,
					"arguments": args,
				},
			})
		}
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": textBuf.String(),
	}
	if thinkBuf.Len() > 0 {
		msg["reasoning_content"] = thinkBuf.String()
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	promptTokens := a.Usage.InputTokens + a.Usage.CacheReadInputTokens + a.Usage.CacheCreationInputTokens
	usage := map[string]any{
		"prompt_tokens":     promptTokens,
		"completion_tokens": a.Usage.OutputTokens,
		"total_tokens":      promptTokens + a.Usage.OutputTokens,
	}
	if a.Usage.CacheReadInputTokens > 0 {
		usage["prompt_tokens_details"] = map[string]any{
			"cached_tokens": a.Usage.CacheReadInputTokens,
		}
	}
	out := map[string]any{
		"id":      firstNonEmpty(a.ID, "chatcmpl-"+randomUUID()[:12]),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   responseModel,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": mapAnthropicStopReason(a.StopReason),
			},
		},
		"usage": usage,
	}
	return json.Marshal(out)
}

// anthropicSSETranslator converts Anthropic Messages SSE events into OpenAI Chat Completions SSE chunks.
type anthropicSSETranslator struct {
	id                string
	model             string
	created           int64
	sentRole          bool
	toolIndex         int
	sawToolUse        bool
	blockToTool       map[int]int
	finishReason      string
	inputTokens       int64
	outputTokens      int64
	cacheReadTokens   int64
	cacheCreateTokens int64
}

func newAnthropicSSETranslator(model string) *anthropicSSETranslator {
	return &anthropicSSETranslator{
		id:          "chatcmpl-" + randomUUID()[:12],
		model:       model,
		created:     time.Now().Unix(),
		blockToTool: map[int]int{},
	}
}

func (t *anthropicSSETranslator) translateData(data string) ([][]byte, error) {
	var ev map[string]any
	if json.Unmarshal([]byte(data), &ev) != nil {
		return nil, nil
	}
	evType, _ := ev["type"].(string)
	var chunks [][]byte

	emit := func(delta map[string]any, finish any, usage map[string]any) {
		if !t.sentRole && delta != nil {
			delta["role"] = "assistant"
			t.sentRole = true
		}
		choice := map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}
		if delta == nil {
			choice["delta"] = map[string]any{}
		}
		frame := map[string]any{
			"id":      t.id,
			"object":  "chat.completion.chunk",
			"created": t.created,
			"model":   t.model,
			"choices": []map[string]any{choice},
		}
		if usage != nil {
			frame["usage"] = usage
		}
		if b, err := json.Marshal(frame); err == nil {
			chunks = append(chunks, b)
		}
	}

	switch evType {
	case "message_start":
		if msg, ok := ev["message"].(map[string]any); ok {
			if id, _ := msg["id"].(string); id != "" {
				t.id = id
			}
			if u, ok := msg["usage"].(map[string]any); ok {
				if n, ok := coerceNonNegInt64(u["input_tokens"]); ok {
					t.inputTokens = n
				}
				if n, ok := coerceNonNegInt64(u["cache_read_input_tokens"]); ok {
					t.cacheReadTokens = n
				}
				if n, ok := coerceNonNegInt64(u["cache_creation_input_tokens"]); ok {
					t.cacheCreateTokens = n
				}
			}
		}
	case "content_block_start":
		idx := int(asFloat(ev["index"]))
		if cb, ok := ev["content_block"].(map[string]any); ok {
			if asString(cb["type"]) == "tool_use" {
				ti := t.toolIndex
				t.toolIndex++
				t.sawToolUse = true
				t.blockToTool[idx] = ti
				emit(map[string]any{
					"tool_calls": []map[string]any{
						{
							"index": ti,
							"id":    asString(cb["id"]),
							"type":  "function",
							"function": map[string]any{
								"name":      asString(cb["name"]),
								"arguments": "",
							},
						},
					},
				}, nil, nil)
			}
		}
	case "content_block_delta":
		idx := int(asFloat(ev["index"]))
		delta, _ := ev["delta"].(map[string]any)
		switch asString(delta["type"]) {
		case "text_delta":
			if txt := asString(delta["text"]); txt != "" {
				emit(map[string]any{"content": txt}, nil, nil)
			}
		case "thinking_delta":
			if th := asString(delta["thinking"]); th != "" {
				emit(map[string]any{"reasoning_content": th}, nil, nil)
			}
		case "input_json_delta":
			if pj := asString(delta["partial_json"]); pj != "" {
				ti := t.blockToTool[idx]
				emit(map[string]any{
					"tool_calls": []map[string]any{
						{
							"index": ti,
							"function": map[string]any{
								"arguments": pj,
							},
						},
					},
				}, nil, nil)
			}
		}
	case "message_delta":
		if delta, ok := ev["delta"].(map[string]any); ok {
			if sr := asString(delta["stop_reason"]); sr != "" {
				t.finishReason = mapAnthropicStopReason(sr)
			}
		}
		if u, ok := ev["usage"].(map[string]any); ok {
			if n, ok := coerceNonNegInt64(u["input_tokens"]); ok && n > 0 {
				t.inputTokens = n
			}
			if n, ok := coerceNonNegInt64(u["output_tokens"]); ok {
				t.outputTokens = n
			}
			if n, ok := coerceNonNegInt64(u["cache_read_input_tokens"]); ok && n > 0 {
				t.cacheReadTokens = n
			}
			if n, ok := coerceNonNegInt64(u["cache_creation_input_tokens"]); ok && n > 0 {
				t.cacheCreateTokens = n
			}
		}
	case "message_stop":
		fr := t.finishReason
		if fr == "" {
			if t.sawToolUse {
				fr = "tool_calls"
			} else {
				fr = "stop"
			}
		}
		promptTotal := t.inputTokens + t.cacheReadTokens + t.cacheCreateTokens
		var usage map[string]any
		if promptTotal > 0 || t.outputTokens > 0 {
			usage = map[string]any{
				"prompt_tokens":     promptTotal,
				"completion_tokens": t.outputTokens,
				"total_tokens":      promptTotal + t.outputTokens,
			}
			if t.cacheReadTokens > 0 {
				usage["prompt_tokens_details"] = map[string]any{
					"cached_tokens": t.cacheReadTokens,
				}
			}
		}
		emit(nil, fr, usage)
		chunks = append(chunks, []byte("[DONE]"))
	case "error":
		return nil, classifySSEErrorPayload(data, ev["error"])
	}
	return chunks, nil
}

func asFloat(v any) float64 {
	f, _ := v.(float64)
	return f
}

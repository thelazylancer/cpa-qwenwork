package qwenwork

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// openAIToAnthropicRequest converts an OpenAI Chat Completions payload into an
// Anthropic Messages payload for QwenWork models declared with format="anthropic/messages"
// (such as qwen4-max, minimax-m4, minimax-m3.1-flash).
func openAIToAnthropicRequest(body map[string]any, upstreamModel string, stream bool, effort string) map[string]any {
	out := map[string]any{
		"model":  upstreamModel,
		"stream": stream,
	}

	maxTokens := 8192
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
			out["stop_sequences"] = []string{sv}
		case []any:
			out["stop_sequences"] = sv
		}
	}

	var sysParts []string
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
					sysParts = append(sysParts, txt)
				}
			case "tool":
				callID, _ := m["tool_call_id"].(string)
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     extractPlainText(m["content"]),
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

	if len(sysParts) > 0 {
		out["system"] = strings.Join(sysParts, "\n\n")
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
			out["tools"] = anthTools
		}
	}

	if effort != "" && effort != "none" {
		budget := effortToBudget(effort, maxTokens)
		if budget >= 1024 {
			out["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": budget,
			}
		}
	}
	return out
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
				iu, _ := m["image_url"].(map[string]any)
				rawURL, _ := iu["url"].(string)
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
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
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
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": a.Usage.OutputTokens,
			"total_tokens":      promptTokens + a.Usage.OutputTokens,
		},
	}
	return json.Marshal(out)
}

// anthropicSSETranslator converts Anthropic Messages SSE events into OpenAI Chat Completions SSE chunks.
type anthropicSSETranslator struct {
	id            string
	model         string
	created       int64
	sentRole      bool
	toolIndex     int
	blockToTool   map[int]int
	finishReason  string
	inputTokens   int
	outputTokens  int
}

func newAnthropicSSETranslator(model string) *anthropicSSETranslator {
	return &anthropicSSETranslator{
		id:          "chatcmpl-" + randomUUID()[:12],
		model:       model,
		created:     time.Now().Unix(),
		blockToTool: map[int]int{},
	}
}

func (t *anthropicSSETranslator) translateData(data string) [][]byte {
	var ev map[string]any
	if json.Unmarshal([]byte(data), &ev) != nil {
		return nil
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
			chunks = append(chunks, []byte("data: "+string(b)+"\n\n"))
		}
	}

	switch evType {
	case "message_start":
		if msg, ok := ev["message"].(map[string]any); ok {
			if id, _ := msg["id"].(string); id != "" {
				t.id = id
			}
			if u, ok := msg["usage"].(map[string]any); ok {
				if inTok, ok := u["input_tokens"].(float64); ok {
					t.inputTokens = int(inTok)
				}
			}
		}
	case "content_block_start":
		idx := int(asFloat(ev["index"]))
		if cb, ok := ev["content_block"].(map[string]any); ok {
			if asString(cb["type"]) == "tool_use" {
				ti := t.toolIndex
				t.toolIndex++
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
			if outTok, ok := u["output_tokens"].(float64); ok {
				t.outputTokens = int(outTok)
			}
		}
	case "message_stop":
		fr := firstNonEmpty(t.finishReason, "stop")
		var usage map[string]any
		if t.inputTokens > 0 || t.outputTokens > 0 {
			usage = map[string]any{
				"prompt_tokens":     t.inputTokens,
				"completion_tokens": t.outputTokens,
				"total_tokens":      t.inputTokens + t.outputTokens,
			}
		}
		emit(nil, fr, usage)
		chunks = append(chunks, []byte("data: [DONE]\n\n"))
	case "error":
		// Surface upstream error cleanly
		msg := fmt.Sprintf("upstream error: %s", data)
		emit(map[string]any{"content": "\n[" + msg + "]"}, "stop", nil)
	}
	return chunks
}

func asFloat(v any) float64 {
	f, _ := v.(float64)
	return f
}

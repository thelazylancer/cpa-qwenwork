package qwenwork

import (
	"net/http"
	"reflect"
	"testing"
)

func TestV039NormalizeOpenAIChatEmptyContentAndToolHistory(t *testing.T) {
	model := ModelMeta{ID: "kimi-k3.2-flash", Format: "openai"}

	// 1. Empty, whitespace, and missing content on user/tool/plain assistant -> "(empty)";
	// system messages stay untouched.
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": ""},
			map[string]any{"role": "user", "content": "   "},
			map[string]any{"role": "assistant"},
			map[string]any{"role": "tool", "tool_call_id": "call_0", "content": ""},
		},
	}
	out := prepareNativeUpstreamBody(body, model, "kimi-k3.2-flash", protoOpenAIChat, "", false)
	msgs := out["messages"].([]any)
	if got := msgs[0].(map[string]any)["content"]; got != "" {
		t.Fatalf("system content modified: got %q, want empty", got)
	}
	for _, idx := range []int{1, 2, 3} {
		if got := msgs[idx].(map[string]any)["content"]; got != "(empty)" {
			t.Fatalf("msg[%d] content = %#v, want \"(empty)\"", idx, got)
		}
	}

	// 2. Non-prose assistant turns use single-space sentinel " ".
	nonProse := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "reasoning_content": "plan", "content": []any{}},
			map[string]any{"role": "assistant", "function_call": map[string]any{"name": "inspect", "arguments": "{}"}},
			map[string]any{
				"role":      "assistant",
				"toolCalls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "inspect", "arguments": "{}"}}},
			},
			map[string]any{"role": "tool", "toolCallId": "call_1"},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "   "}}},
		},
	}
	out = prepareNativeUpstreamBody(nonProse, model, "kimi-k3.2-flash", protoOpenAIChat, "", false)
	msgs = out["messages"].([]any)
	for _, idx := range []int{0, 1, 2} {
		if got := msgs[idx].(map[string]any)["content"]; got != " " {
			t.Fatalf("non-prose assistant msg[%d] content = %#v, want \" \"", idx, got)
		}
	}
	// CamelCase keys normalized.
	if _, ok := msgs[2].(map[string]any)["toolCalls"]; ok {
		t.Fatalf("expected toolCalls to be removed")
	}
	if calls, ok := msgs[2].(map[string]any)["tool_calls"].([]any); !ok || len(calls) != 1 {
		t.Fatalf("expected normalized tool_calls len 1, got %#v", msgs[2].(map[string]any)["tool_calls"])
	}
	if _, ok := msgs[3].(map[string]any)["toolCallId"]; ok {
		t.Fatalf("expected toolCallId to be removed")
	}
	if got := msgs[3].(map[string]any)["tool_call_id"]; got != "call_1" {
		t.Fatalf("expected tool_call_id=call_1, got %#v", got)
	}
	if got := msgs[3].(map[string]any)["content"]; got != "(empty)" {
		t.Fatalf("tool content = %#v, want \"(empty)\"", got)
	}
	if got := msgs[4].(map[string]any)["content"]; got != "(empty)" {
		t.Fatalf("whitespace text-part user content = %#v, want \"(empty)\"", got)
	}
}

func TestV039RepairToolHistoryAndMultimodalToolResult(t *testing.T) {
	model := ModelMeta{ID: "qwork-advanced", Format: "openai"}
	keepCall := map[string]any{"id": "keep", "type": "function", "function": map[string]any{"name": "inspect", "arguments": "{}"}}
	dropCall := map[string]any{"id": "drop", "type": "function", "function": map[string]any{"name": "inspect", "arguments": "{}"}}
	imgPart := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/fixture.png"}}
	prompt := map[string]any{"role": "user", "content": "Continue"}
	toolResult := map[string]any{"role": "tool", "tool_call_id": "keep", "content": []any{imgPart}}

	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role":              "assistant",
				"content":           "look",
				"reasoning_content": "plan",
				"tool_calls":        []any{keepCall, dropCall},
			},
			prompt,
			toolResult,
		},
	}
	out := prepareNativeUpstreamBody(body, model, "qwork-advanced", protoOpenAIChat, "", false)
	msgs := out["messages"].([]any)
	// Expected order:
	// 0: assistant (only keep call, reasoning_content preserved, content preserved)
	// 1: tool (keep, emptied after image extraction -> "(empty)")
	// 2: user ("[tool result images]" + image_url)
	// 3: user ("Continue")
	if len(msgs) != 4 {
		t.Fatalf("len(messages) = %d, want 4: %#v", len(msgs), msgs)
	}
	assistant := msgs[0].(map[string]any)
	if assistant["reasoning_content"] != "plan" || assistant["content"] != "look" {
		t.Fatalf("assistant fields lost: %#v", assistant)
	}
	if calls := assistant["tool_calls"].([]any); len(calls) != 1 || calls[0].(map[string]any)["id"] != "keep" {
		t.Fatalf("expected only surviving call 'keep', got %#v", calls)
	}
	repairedTool := msgs[1].(map[string]any)
	if repairedTool["role"] != "tool" || repairedTool["tool_call_id"] != "keep" || repairedTool["content"] != "(empty)" {
		t.Fatalf("unexpected repaired tool message: %#v", repairedTool)
	}
	surfaced := msgs[2].(map[string]any)
	if surfaced["role"] != "user" {
		t.Fatalf("expected surfaced image user message at index 2, got %#v", surfaced)
	}
	parts := surfaced["content"].([]any)
	if len(parts) != 2 || !reflect.DeepEqual(parts[1], imgPart) {
		t.Fatalf("expected surfaced image part intact, got %#v", parts)
	}
	if msgs[3].(map[string]any)["content"] != "Continue" {
		t.Fatalf("expected trailing user prompt at index 3, got %#v", msgs[3])
	}
}

func TestV039NonRetryableUpstream400AndMultimodalUserIntact(t *testing.T) {
	model := ModelMeta{ID: "qwork-advanced", Format: "openai"}
	imgPart := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/ok.png"}}
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{imgPart}},
		},
	}
	out := prepareNativeUpstreamBody(body, model, "qwork-advanced", protoOpenAIChat, "", false)
	gotParts, ok := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if !ok || len(gotParts) != 1 || !reflect.DeepEqual(gotParts[0], imgPart) {
		t.Fatalf("multimodal user content should stay intact, got %#v", out["messages"])
	}

	s := &Service{}
	errBody := []byte(`{"code":"400","message":"Error in upstream response"}`)
	abiErr := s.classifyUpstreamError(http.StatusBadRequest, http.Header{}, errBody)
	if abiErr == nil || abiErr.Retryable || abiErr.Code != "request_scoped" {
		t.Fatalf("expected non-retryable request_scoped error for HTTP 400, got %+v", abiErr)
	}
	if s.shouldFallbackAfterError(http.StatusBadRequest, errBody, abiErr) {
		t.Fatalf("expected shouldFallbackAfterError=false for generic HTTP 400")
	}
}

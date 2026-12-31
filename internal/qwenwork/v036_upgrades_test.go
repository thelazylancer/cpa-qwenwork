package qwenwork

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestV036DailyProtectionNothingToProtect(t *testing.T) {
	s := NewService(nil, "0.3.6")
	cfg := s.getConfig()
	cfg.DailyCreditProtection = true
	cfg.DailyCreditReserve = 1.0
	cred1 := ResolvedCredential{Provider: ProviderCN, Label: "c1", Token: "t1", UID: "uid-1", AccountID: "acct-1"}
	cred2 := ResolvedCredential{Provider: ProviderCN, Label: "c2", Token: "t2", UID: "uid-2", AccountID: "acct-2"}
	s.mu.Lock()
	s.cfg = cfg
	// Case 1: daily=0, longterm=0, monthly=777, no active <36h wallet -> must NOT block.
	s.wallets["acct-1"] = WalletSnapshot{
		AccountKey:        "acct-1",
		IdentityKey:       cred1.walletIdentityKey(),
		HasDaily:          true,
		DailyWindowActive: false,
		DailyBalance:      0,
		MonthlyBalance:    777.88,
		LongtermBal:       0,
		FetchedAt:         time.Now(),
	}
	// Case 2: daily=0, longterm=500 -> MUST block.
	s.wallets["acct-2"] = WalletSnapshot{
		AccountKey:        "acct-2",
		IdentityKey:       cred2.walletIdentityKey(),
		HasDaily:          true,
		DailyWindowActive: false,
		DailyBalance:      0,
		LongtermBal:       500,
		DailyResetAt:      nextCSTDayStart(time.Now()),
		FetchedAt:         time.Now(),
	}
	s.mu.Unlock()

	if blocked, _, _ := s.checkDailyCreditProtection("", cred1); blocked {
		t.Fatal("account with daily=0, longterm=0, no active daily window must not be blocked")
	}
	if blocked, retrySec, _ := s.checkDailyCreditProtection("", cred2); !blocked || retrySec <= 0 {
		t.Fatalf("account with longterm=500 and daily=0 must be blocked, got blocked=%v retry=%d", blocked, retrySec)
	}
}

func TestV036NativeDeveloperRoleAndMaxCompletionTokensClamp(t *testing.T) {
	raw := map[string]any{
		"model": "deepseek-flash",
		"messages": []any{
			map[string]any{"role": "developer", "content": "be concise"},
			map[string]any{"role": "user", "content": "hi"},
		},
		"max_completion_tokens": float64(200000),
	}
	meta := ModelMeta{ID: "deepseek-flash", Format: formatOpenAIChat, MaxOutputTokens: 65536}
	out := prepareNativeUpstreamBody(raw, meta, "deepseek-flash", protoOpenAIChat, "", false)
	msgs := out["messages"].([]any)
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("expected developer role normalized to system, got %v", first["role"])
	}
	if out["max_completion_tokens"] != int64(65536) {
		t.Fatalf("expected max_completion_tokens clamped to 65536, got %v", out["max_completion_tokens"])
	}
}

func TestV036BuildModelInfosUsesMaxOutputTokensAndNewCNStaticModels(t *testing.T) {
	infos := buildModelInfos([]ModelMeta{
		{ID: "glm-5.3", ContextLength: 1000000, MaxOutputTokens: 131072},
		{ID: "default-out", ContextLength: 100000},
	}, "", ProviderCN)
	if infos[0].OutputTokenLimit != 131072 || infos[0].MaxCompletionTokens != 131072 {
		t.Fatalf("expected 131072 output limit, got %d / %d", infos[0].OutputTokenLimit, infos[0].MaxCompletionTokens)
	}
	if infos[1].OutputTokenLimit != 32768 || infos[1].MaxCompletionTokens != 32768 {
		t.Fatalf("expected default 32768 output limit, got %d / %d", infos[1].OutputTokenLimit, infos[1].MaxCompletionTokens)
	}
	have := map[string]bool{}
	for _, m := range staticCNModels {
		have[m.ID] = true
	}
	for _, id := range []string{"kimi-k3.2-flash", "step-5", "ling-3.1-flash", "deepseek-v4-pro"} {
		if !have[id] {
			t.Errorf("missing staticCNModels entry %q", id)
		}
	}
}

func TestV036ValidateOpenAIImageLimits(t *testing.T) {
	// >32 images rejected
	parts := make([]any, 0, maxRequestImages+1)
	for range maxRequestImages + 1 {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}})
	}
	err := validateOpenAIImageLimits(map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}})
	if err == nil || !strings.Contains(err.Error(), "image_limit_exceeded") {
		t.Fatalf("expected image_limit_exceeded for 33 images, got %v", err)
	}
	// >1MiB decoded data URL rejected
	big := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, maxRequestImageBytes+10))
	err = validateOpenAIImageLimits(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": big}},
	}}}})
	if err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatalf("expected 1 MiB error, got %v", err)
	}
	// 2 external URLs pass
	err = validateOpenAIImageLimits(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/1.png"}},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/2.png"}},
	}}}})
	if err != nil {
		t.Fatalf("expected external URLs to pass, got %v", err)
	}
}

func TestV036AggregateSSECompletionIfNeeded(t *testing.T) {
	sse := []byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hel\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n")
	agg, ok := aggregateSSECompletionIfNeeded(sse, "text/event-stream")
	if !ok {
		t.Fatal("expected SSE payload to be aggregated")
	}
	var out map[string]any
	if err := json.Unmarshal(agg, &out); err != nil {
		t.Fatal(err)
	}
	choices := out["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "Hello" {
		t.Fatalf("expected content=Hello, got %v", msg["content"])
	}
	// Normal JSON left untouched.
	plain := []byte(`{"id":"1","choices":[]}`)
	if _, ok := aggregateSSECompletionIfNeeded(plain, http.DetectContentType(plain)); ok {
		t.Fatal("plain JSON must not be treated as SSE")
	}
}

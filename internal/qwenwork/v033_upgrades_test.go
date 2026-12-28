package qwenwork

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV033Soft429CooldownAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	svc := NewService(nil, "0.3.3")
	svc.Now = func() time.Time { return now }
	svc.randFloat = func() float64 { return 0 } // deterministic

	// 1st 429 tolerated.
	svc.recordModelRateLimit("acct", "m1", 0)
	if c, _, _ := svc.isModelCooling("acct", "m1"); c {
		t.Fatal("1st 429 must be tolerated")
	}
	// 2nd 429 cools 60s (30s * 2^1).
	svc.recordModelRateLimit("acct", "m1", 0)
	c, rem, _ := svc.isModelCooling("acct", "m1")
	if !c || rem != 60 {
		t.Fatalf("2nd 429 cooling=%v rem=%d, want true/60", c, rem)
	}
	// While cooling, additional 429 does not extend window.
	now = now.Add(10 * time.Second)
	svc.recordModelRateLimit("acct", "m1", 300)
	if _, rem2, _ := svc.isModelCooling("acct", "m1"); rem2 != 50 {
		t.Fatalf("active cooldown must not extend: got rem=%d want 50", rem2)
	}
	// Retry-After clamped to [10s, 300s] on next cooldown.
	now = now.Add(60 * time.Second)
	svc.recordModelRateLimit("acct", "m1", 9999)
	if _, rem3, _ := svc.isModelCooling("acct", "m1"); rem3 != 300 {
		t.Fatalf("Retry-After should clamp to 300s, got %d", rem3)
	}
	// Requires 3 consecutive successes after expiry to clear streak.
	now = now.Add(301 * time.Second)
	svc.recordModelSuccess("acct", "m1")
	svc.recordModelSuccess("acct", "m1")
	if _, ok := svc.cooldowns[cooldownKey("acct", "m1")]; !ok {
		t.Fatal("2 successes must not clear streak yet")
	}
	svc.recordModelSuccess("acct", "m1")
	if _, ok := svc.cooldowns[cooldownKey("acct", "m1")]; ok {
		t.Fatal("3 consecutive successes must clear streak")
	}

	// Retry-After parsing: guard-retry-after-ms & HTTP-Date.
	h1 := http.Header{}
	h1.Set("guard-retry-after-ms", "1501")
	if got := parseRetryAfterSeconds(h1); got != 2 {
		t.Fatalf("guard-retry-after-ms parsed %d, want 2", got)
	}
	h2 := http.Header{}
	h2.Set("Retry-After", time.Now().Add(45*time.Second).UTC().Format(http.TimeFormat))
	if got := parseRetryAfterSeconds(h2); got < 43 || got > 46 {
		t.Fatalf("HTTP-Date Retry-After parsed %d", got)
	}
}

func TestV033EnterpriseQuotaAndMaxTokensClamp(t *testing.T) {
	var hitV2, hitSettings bool
	svc := NewService(func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		switch {
		case strings.Contains(wrap.Request.URL, accountContextPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"data":{"user":{"id":"u-ent","is_biz":false},"plan":{"pid":"qwen-office-enterprise","name":"Enterprise","is_personal_version":false},"quota":{"remaining":10}}}`),
			})
		case strings.Contains(wrap.Request.URL, enterpriseUsagePath):
			hitV2 = true
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"data":{"user_id":"u-ent","user_quota":{"total":1000,"used":250,"remaining":750,"percentage":0.25},"org":{"total":5000,"remaining":400},"add_on_quota":{"remaining":100},"shared_quota":{"available":false,"remaining":999},"is_quota_exceeded":false}}`),
			})
		case strings.Contains(wrap.Request.URL, enterpriseQuotaPath):
			hitSettings = true
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"data":{"user_id":"u-ent","next_used_reset_at":"2027-01-01T00:00:00Z"}}`),
			})
		}
		return json.Marshal(pluginapi.HTTPResponse{StatusCode: 404, Body: []byte(`{}`)})
	}, "0.3.3")

	cred := ResolvedCredential{
		Provider: ProviderIntl,
		Site:     SiteIntl,
		Origin:   OriginIntl,
		UID:      "u-ent",
		Token:    "tok",
	}
	snap, err := svc.fetchWalletSnapshot("cb", cred, true)
	if err != nil {
		t.Fatal(err)
	}
	if !hitV2 || !hitSettings {
		t.Fatalf("expected enterprise endpoints hit: v2=%v settings=%v", hitV2, hitSettings)
	}
	if !snap.IsBiz || snap.RemainingTotal != 750 || snap.EnterpriseTotal != 1000 || snap.EnterprisePct != 25 {
		t.Fatalf("unexpected enterprise snapshot: %+v", snap)
	}
	if snap.OrgRemaining == nil || *snap.OrgRemaining != 400 || snap.OrgStatus != "limited" {
		t.Fatalf("unexpected org pool: %+v", snap)
	}
	if snap.AddOnRemaining == nil || *snap.AddOnRemaining != 100 || snap.SharedRemaining != nil {
		t.Fatalf("unexpected add-on/shared pool: %+v", snap)
	}

	// OpenAI Chat max_tokens clamped by model max_output_tokens while keeping key stripped.
	model := ModelMeta{
		ID:              "deepseek-flash",
		MaxOutputTokens: 4096,
		ModelParams:     map[string]any{"max_output_tokens": 2048},
	}
	body := prepareNativeUpstreamBody(map[string]any{
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		"max_tokens": 16000,
	}, model, "deepseek-flash", protoOpenAIChat, "", false)
	if got := positiveInt64(body["max_tokens"]); got != 2048 {
		t.Fatalf("max_tokens=%d, want 2048", got)
	}
	if _, leaked := body["max_output_tokens"]; leaked {
		t.Fatal("max_output_tokens must not leak into chat/completions body")
	}
}

func TestV033PoolWalletRefreshSkipsDisabledAndCapsWorkers(t *testing.T) {
	var inFlight, maxInFlight, fetched atomic.Int32
	svc := NewService(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.Marshal(map[string]any{
				"files": []map[string]any{
					{"auth_index": "i1", "provider": ProviderIntl, "name": "a1.json", "disabled": false},
					{"auth_index": "i2", "provider": ProviderIntl, "name": "a2.json", "disabled": true},
					{"auth_index": "i3", "provider": ProviderIntl, "name": "a3.json", "disabled": false},
					{"auth_index": "i4", "provider": ProviderIntl, "name": "a4.json", "disabled": false},
				},
			})
		case "host.auth.get":
			b, _ := json.Marshal(payload)
			var req struct {
				AuthIndex string `json:"auth_index"`
			}
			_ = json.Unmarshal(b, &req)
			return json.Marshal(map[string]any{
				"auth_index": req.AuthIndex,
				"name":       req.AuthIndex + ".json",
				"json":       map[string]any{"type": ProviderIntl, "uid": req.AuthIndex, "token": "t-" + req.AuthIndex},
			})
		default:
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			fetched.Add(1)
			inFlight.Add(-1)
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":{"user":{"id":"u"},"plan":{"name":"Free"},"quota":{"remaining":100}}}`)})
		}
	}, "0.3.3")
	svc.walletRefreshJitter = func() time.Duration { return 0 }

	refreshed, failed, errs := svc.refreshAllPoolWallets("cb")
	if failed != 0 || len(errs) != 0 || refreshed != 3 {
		t.Fatalf("refreshed=%d failed=%d errs=%v, want 3/0", refreshed, failed, errs)
	}
	if maxInFlight.Load() > 2 {
		t.Fatalf("max concurrent workers=%d, want <= 2", maxInFlight.Load())
	}
}

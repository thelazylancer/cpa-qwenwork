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

func TestV035CatalogSiteAwareVisionAndServerModelMerge(t *testing.T) {
	body := []byte(`{"catalog":[
		{
			"key": "deepseek-flash",
			"enable": true,
			"format": "openai/chat",
			"is_vl": false,
			"server_model": {
				"max_input_tokens": 524288,
				"thinking_config": {"enabled": true}
			},
			"i18n": {"display_name": {"en": "DeepSeek Flash"}}
		},
		{
			"key": "custom-vis",
			"enable": true,
			"format": "openai/chat",
			"vision": true,
			"serverModel": {"is_reasoning": true}
		}
	]}`)

	intl := ParseChatModesCatalogForSite(body, SiteIntl)
	if len(intl) != 2 {
		t.Fatalf("expected 2 models, got %d", len(intl))
	}
	if !intl[0].Vision || !intl[0].Reasoning || intl[0].ContextLength != 524288 {
		t.Fatalf("intl deepseek-flash should force Vision=true and merge server_model: %+v", intl[0])
	}
	if !intl[1].Vision || !intl[1].Reasoning {
		t.Fatalf("vision alias and serverModel merge failed: %+v", intl[1])
	}

	cn := ParseChatModesCatalogForSite(body, SiteCN)
	if cn[0].Vision {
		t.Fatalf("CN deepseek-flash must respect upstream is_vl=false: %+v", cn[0])
	}
}

func TestV035PollLoginTerminalHeadersAnd5xxRetry(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	var status atomic.Int32
	var flowState atomic.Value
	flowState.Store("")
	var calls atomic.Int32

	svc := NewService(func(method string, payload any) (json.RawMessage, error) {
		calls.Add(1)
		h := http.Header{}
		if fs := flowState.Load().(string); fs != "" {
			h.Set("X-Device-Flow-State", fs)
			h.Set("X-Device-Flow-Failure-Reason", "user_cancelled")
		}
		if status.Load() == http.StatusServiceUnavailable {
			h.Set("Retry-After", "10")
		}
		return json.Marshal(pluginapi.HTTPResponse{
			StatusCode: int(status.Load()),
			Headers:    h,
			Body:       []byte(`{}`),
		})
	}, "0.3.5")
	svc.Now = func() time.Time { return now }

	// Seed session for 5xx retry test.
	svc.logins["s1"] = &loginSession{State: "s1", Site: SiteIntl, Verifier: "v", CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	status.Store(http.StatusServiceUnavailable)
	res1, err := svc.pollLogin(pluginapi.AuthLoginPollRequest{State: "s1"}, "cb")
	if err != nil || res1.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("expected 503 #1 to stay pending, got %+v err=%v", res1, err)
	}
	// Within Retry-After window: must not hit upstream again.
	beforeCalls := calls.Load()
	resWait, err := svc.pollLogin(pluginapi.AuthLoginPollRequest{State: "s1"}, "cb")
	if err != nil || resWait.Status != pluginapi.AuthLoginStatusPending || calls.Load() != beforeCalls {
		t.Fatalf("expected Retry-After hold without upstream call, got %+v calls=%d/%d", resWait, calls.Load(), beforeCalls)
	}
	// Advance past Retry-After; 503 #2, #3 stay pending, #4 errors out.
	for range 3 {
		now = now.Add(15 * time.Second)
		res1, err = svc.pollLogin(pluginapi.AuthLoginPollRequest{State: "s1"}, "cb")
	}
	if err != nil || res1.Status != pluginapi.AuthLoginStatusError {
		t.Fatalf("expected 4th consecutive 503 to terminate with error, got %+v err=%v", res1, err)
	}

	// Terminal X-Device-Flow-State header terminates immediately.
	svc.logins["s2"] = &loginSession{State: "s2", Site: SiteCN, Verifier: "v", CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	status.Store(http.StatusOK)
	flowState.Store("denied")
	res2, err := svc.pollLogin(pluginapi.AuthLoginPollRequest{State: "s2"}, "cb")
	if err != nil || res2.Status != pluginapi.AuthLoginStatusError || !strings.Contains(res2.Message, "denied") {
		t.Fatalf("expected terminal denied error, got %+v err=%v", res2, err)
	}
}

func TestV035WalletCacheIdentityIsolation(t *testing.T) {
	var calls atomic.Int32
	svc := NewService(func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		if strings.Contains(wrap.Request.URL, accountContextPath) {
			n := calls.Add(1)
			rem := 10.0
			if n >= 2 {
				rem = 99.0
			}
			body, _ := json.Marshal(map[string]any{
				"data": map[string]any{
					"user":  map[string]any{"id": "u1", "is_biz": false},
					"plan":  map[string]any{"name": "Free"},
					"quota": map[string]any{"remaining": rem},
				},
			})
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: 200, Body: body})
		}
		return json.Marshal(pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":{}}`)})
	}, "0.3.5")

	personal := ResolvedCredential{Provider: ProviderIntl, Site: SiteIntl, Origin: OriginIntl, UID: "u1", Token: "tok"}
	snap1, err := svc.fetchWalletSnapshot("cb", personal, false)
	if err != nil || snap1.RemainingTotal != 10 {
		t.Fatalf("unexpected personal snap: %+v err=%v", snap1, err)
	}
	// Switching OrganizationID / IsBiz on same acctKey must bypass stale cached wallet.
	biz := personal
	biz.IsBiz = true
	biz.OrganizationID = "org-9"
	snap2, err := svc.fetchWalletSnapshot("cb", biz, false)
	if err != nil || snap2.RemainingTotal != 99 || calls.Load() != 2 {
		t.Fatalf("identity switch must refetch wallet: %+v calls=%d err=%v", snap2, calls.Load(), err)
	}
}

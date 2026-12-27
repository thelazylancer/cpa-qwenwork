package qwenwork

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func newMockService(t *testing.T, rpc RPC) *Service {
	t.Helper()
	svc := NewService(rpc, "0.1.0-test")
	svc.Now = func() time.Time {
		return time.Date(2026, 12, 26, 20, 0, 0, 0, cstZone)
	}
	svc.setHostAuthDir(t.TempDir())
	return svc
}

func TestHostPolicyBlocksUntrustedAndPrivateIPs(t *testing.T) {
	p := HostPolicy{
		LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
			if host == "private.qwenwork.ai" {
				return []net.IP{net.ParseIP("127.0.0.1")}, nil
			}
			return []net.IP{net.ParseIP("8.8.8.8")}, nil
		},
	}

	if _, err := p.ValidateHTTPSBase(context.Background(), "https://api1.qwenwork.ai/"); err != nil {
		t.Fatalf("official host should pass: %v", err)
	}
	if _, err := p.ValidateHTTPSBase(context.Background(), "http://api1.qwenwork.ai"); err == nil {
		t.Fatalf("http scheme must fail")
	}
	if _, err := p.ValidateHTTPSBase(context.Background(), "https://evil.example.com"); err == nil {
		t.Fatalf("untrusted host must fail")
	}
	if _, err := p.ValidateHTTPSBase(context.Background(), "https://private.qwenwork.ai"); err == nil {
		t.Fatalf("private IP resolution must fail")
	}
}

func TestDualRegionPKCELoginAndRefreshDedup(t *testing.T) {
	refreshCalls := 0
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			t.Fatalf("unexpected RPC method: %s", method)
		}
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)

		switch {
		case strings.Contains(wrap.Request.URL, deviceTokenPollPath):
			if !strings.HasPrefix(wrap.Request.URL, OriginIntl) {
				t.Fatalf("expected intl gateway, got %s", wrap.Request.URL)
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"token":"tok_new","refresh_token":"rt_1","expires_in":3600}`),
			})
		case strings.Contains(wrap.Request.URL, "/account-context"):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"id":"u-intl-1","name":"alice","email":"alice@example.com"},"plan":{"name":"Free"}}}`),
			})
		case strings.Contains(wrap.Request.URL, deviceTokenRefreshPath):
			refreshCalls++
			if wrap.Request.Headers.Get("Authorization") != "" {
				t.Fatalf("refresh must not send stale Authorization header")
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"token":"tok_refreshed","refresh_token":"rt_2","expires_in":7200}`),
			})
		default:
			t.Fatalf("unexpected URL: %s", wrap.Request.URL)
			return nil, nil
		}
	})

	start, err := svc.startLogin(pluginapi.AuthLoginStartRequest{Provider: ProviderIntl})
	if err != nil {
		t.Fatalf("startLogin failed: %v", err)
	}
	if !strings.HasPrefix(start.URL, OriginIntl+deviceSelectPath) || !strings.Contains(start.URL, "redirect_uri=qwenwork%3A%2F%2F") {
		t.Fatalf("unexpected intl auth URL: %s", start.URL)
	}

	poll, err := svc.pollLogin(pluginapi.AuthLoginPollRequest{State: start.State}, "cb1")
	if err != nil || poll.Status != pluginapi.AuthLoginStatusSuccess || len(poll.Auth.StorageJSON) == 0 {
		t.Fatalf("pollLogin failed: %+v err=%v", poll, err)
	}
	if poll.Auth.Provider != ProviderIntl || poll.Auth.Label != "alice" {
		t.Fatalf("unexpected auth metadata: %+v", poll.Auth)
	}

	// Refresh twice with same refresh_token -> second must deduplicate!
	r1, err := svc.refreshAuth(pluginapi.AuthRefreshRequest{AuthProvider: ProviderIntl, StorageJSON: poll.Auth.StorageJSON}, "cb2")
	if err != nil {
		t.Fatalf("first refresh failed: %v", err)
	}
	r2, err := svc.refreshAuth(pluginapi.AuthRefreshRequest{AuthProvider: ProviderIntl, StorageJSON: poll.Auth.StorageJSON}, "cb3")
	if err != nil {
		t.Fatalf("second refresh failed: %v", err)
	}
	if refreshCalls != 1 {
		t.Fatalf("expected 1 upstream refresh due to dedup, got %d", refreshCalls)
	}
	if string(r1.Auth.StorageJSON) != string(r2.Auth.StorageJSON) {
		t.Fatalf("expected deduplicated refresh result to match")
	}
}

func TestChatModesDiscoveryAliasAndDisable(t *testing.T) {
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		if strings.Contains(wrap.Request.URL, chatModesPath) {
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{"schema_version":2,"catalog":[
					{"key":"qwen3.8-flash","enable":true,"format":"openai/chat-completions","price_factor":0.1,"is_vl":true,"is_reasoning":true,"max_input_tokens":1000000,"i18n":{"display_name":{"en":"Standard"}}},
					{"key":"qwen3.8-flash","enable":true,"format":"openai/chat-completions","price_factor":0.1,"is_vl":true,"is_reasoning":true,"max_input_tokens":1000000,"i18n":{"display_name":{"en":"Qwen3.8-Flash"}}},
					{"key":"deepseek-flash","enable":true,"format":"openai/chat-completions","price_factor":0.2,"is_vl":true,"is_reasoning":true,"max_input_tokens":1000000,"i18n":{"display_name":{"en":"DeepSeek-V4.1-Flash"}}},
					{"key":"qwen4-max","enable":true,"format":"anthropic/messages","price_factor":1.4,"is_vl":true,"is_reasoning":true,"max_input_tokens":1000000,"i18n":{"display_name":{"en":"Qwen4-Max"}}}
				]}`),
			})
		}
		return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusNotFound})
	})

	cfg := DefaultRuntimeConfig()
	cfg.ModelAliases = map[string]string{"deepseek-v4.1-flash": "deepseek-flash"}
	cfg.DisabledModels = []string{"qwen3.8-flash", "deepseek-flash", "qwen4-max"}
	if err := svc.saveRuntimeConfig(cfg); err != nil {
		t.Fatalf("saveRuntimeConfig failed: %v", err)
	}

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)
	res, err := svc.modelsForAuth(pluginapi.AuthModelRequest{
		AuthProvider: ProviderIntl,
		StorageJSON:  storage,
	}, "cb1")
	if err != nil {
		t.Fatalf("modelsForAuth failed: %v", err)
	}
	if len(res.Models) != 1 || res.Models[0].ID != "deepseek-v4.1-flash" {
		t.Fatalf("expected only deepseek-v4.1-flash exposed, got %+v", res.Models)
	}
	if got := svc.lookupUpstreamFormat(ProviderIntl, "qwen4-max"); got != formatAnthropic {
		t.Fatalf("expected qwen4-max format=%s, got %s", formatAnthropic, got)
	}
}

func TestExecuteOpenAIAliasAndAnthropicBridge(t *testing.T) {
	var seenPaths []string
	var seenModels []string
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		switch {
		case strings.Contains(wrap.Request.URL, desktopSessionsPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"sk-mm-1","base_url":"https://api1.qwenwork.ai","ttl_ms":7200000}`),
			})
		case strings.HasSuffix(wrap.Request.URL, "/v1/chat/completions"):
			seenPaths = append(seenPaths, "/v1/chat/completions")
			var reqBody map[string]any
			_ = json.Unmarshal(wrap.Request.Body, &reqBody)
			seenModels = append(seenModels, asString(reqBody["model"]))
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"c1","model":"deepseek-flash","choices":[{"index":0,"message":{"role":"assistant","content":"OK"}}]}`),
			})
		case strings.HasSuffix(wrap.Request.URL, "/v1/messages"):
			seenPaths = append(seenPaths, "/v1/messages")
			var reqBody map[string]any
			_ = json.Unmarshal(wrap.Request.Body, &reqBody)
			seenModels = append(seenModels, asString(reqBody["model"]))
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"msg_1","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"step1"},{"type":"text","text":"Hello from Qwen4"}],"usage":{"input_tokens":10,"output_tokens":5}}`),
			})
		default:
			t.Fatalf("unexpected URL: %s", wrap.Request.URL)
			return nil, nil
		}
	})

	cfg := DefaultRuntimeConfig()
	cfg.ModelAliases = map[string]string{"deepseek-v4.1-flash": "deepseek-flash"}
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)

	// 1. OpenAI alias request
	r1, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-v4.1-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	if err != nil {
		t.Fatalf("openai execute failed: %v", err)
	}
	if !strings.Contains(string(r1.Payload), `"model":"deepseek-v4.1-flash"`) {
		t.Fatalf("expected normalized display model, got %s", string(r1.Payload))
	}

	// 2. Anthropic-native upstream model (qwen4-max) bridged cleanly to OpenAI format
	r2, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "qwen4-max",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"qwen4-max","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb2",
	})
	if err != nil {
		t.Fatalf("anthropic bridge execute failed: %v", err)
	}
	if !strings.Contains(string(r2.Payload), `"Hello from Qwen4"`) || !strings.Contains(string(r2.Payload), `"reasoning_content":"step1"`) {
		t.Fatalf("unexpected bridged payload: %s", string(r2.Payload))
	}
	if len(seenPaths) != 2 || seenPaths[0] != "/v1/chat/completions" || seenPaths[1] != "/v1/messages" {
		t.Fatalf("unexpected upstream paths: %v", seenPaths)
	}
	if seenModels[0] != "deepseek-flash" || seenModels[1] != "qwen4-max" {
		t.Fatalf("unexpected upstream models: %v", seenModels)
	}
}

func TestDailyCreditProtectionAndQuotaBuckets(t *testing.T) {
	maasCalled := false
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		switch {
		case strings.Contains(wrap.Request.URL, "/account-context"):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":500.5,"exceeded":false}}}`),
			})
		case strings.Contains(wrap.Request.URL, walletsPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"active_wallets":{"wallets":[{"balance":0.5,"valid_to":"2026-12-27T00:00:00+08:00"},{"balance":500,"valid_to":"2027-03-26T18:00:00+08:00"}]},"daily_credits":{"total_balance":0.5},"longterm_credits":{"total_balance":500},"monthly_credits":{"total_balance":0}}}`),
			})
		default:
			maasCalled = true
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)})
		}
	})

	cfg := DefaultRuntimeConfig()
	cfg.DailyCreditProtection = true
	cfg.DailyCreditReserve = 1.0
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","label":"tester","origin":"https://gateway.qwenwork.ai"}`)

	// Quota fetch should report both daily & longterm buckets
	qRes, err := svc.fetchQuota(pluginapi.QuotaFetchRequest{Provider: ProviderIntl, StorageJSON: storage}, "cb-q")
	if err != nil || len(qRes.Groups) != 1 || len(qRes.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected quota response: %+v err=%v", qRes, err)
	}

	// Execution must be blocked before calling MaaS because daily 0.5 <= reserve 1.0
	_, err = svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb-exec",
	})
	if err == nil {
		t.Fatalf("expected daily credit protection to block execution")
	}
	abiErr := asABIError(err)
	if abiErr.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr.CredentialScoped || abiErr.RetryAfterSeconds < 3600 {
		t.Fatalf("expected credential quota cooldown with RetryAfterSeconds until midnight, got %+v", abiErr)
	}
	if maasCalled {
		t.Fatalf("MaaS must not be called when daily credit protection triggers")
	}
}

func TestFallbackChainOnRateLimit(t *testing.T) {
	var attempts []string
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		switch {
		case strings.Contains(wrap.Request.URL, desktopSessionsPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"sk-mm-1","base_url":"https://api1.qwenwork.ai","ttl_ms":7200000}`),
			})
		case strings.HasSuffix(wrap.Request.URL, "/v1/chat/completions"):
			var body map[string]any
			_ = json.Unmarshal(wrap.Request.Body, &body)
			mdl := asString(body["model"])
			attempts = append(attempts, mdl)
			if mdl == "deepseek-flash" {
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusTooManyRequests, Body: []byte(`{"error":"rate limit"}`)})
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"fb1","model":"qwen3.8-flash","choices":[{"index":0,"message":{"role":"assistant","content":"from fallback"}}]}`),
			})
		default:
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusNotFound})
		}
	})

	cfg := DefaultRuntimeConfig()
	cfg.FallbackEnabled = true
	cfg.FallbackModels = []string{"qwen3.8-flash"}
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)
	res, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	if err != nil {
		t.Fatalf("fallback execution failed: %v", err)
	}
	if len(attempts) != 2 || attempts[0] != "deepseek-flash" || attempts[1] != "qwen3.8-flash" {
		t.Fatalf("expected fallback sequence, got %v", attempts)
	}
	if !strings.Contains(string(res.Payload), `"model":"deepseek-flash"`) {
		t.Fatalf("expected response model to remain deepseek-flash for caller, got %s", string(res.Payload))
	}
}

func TestManagementPanelAndSettingsPersistence(t *testing.T) {
	svc := newMockService(t, nil)

	panelResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "GET", Path: routePanel}, "")
	if err != nil || panelResp.StatusCode != http.StatusOK || !strings.Contains(string(panelResp.Body), "CPA QwenWork") {
		t.Fatalf("panel HTML route failed: status=%d err=%v", panelResp.StatusCode, err)
	}

	putBody := []byte(`{"daily_credit_protection":true,"daily_credit_reserve":2.5,"model_aliases":{"deepseek-v4.1-flash":"deepseek-flash"},"disabled_models":["qwen4-max"]}`)
	putResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "PUT", Path: routeSettings, Body: putBody}, "")
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings failed: status=%d err=%v body=%s", putResp.StatusCode, err, string(putResp.Body))
	}

	// Reload in a fresh Service pointing at the same auth dir
	svc2 := NewService(nil, "0.1.0-test")
	svc2.setHostAuthDir(svc.hostAuthDir)
	got := svc2.getConfig()
	if !got.DailyCreditProtection || got.DailyCreditReserve != 2.5 || got.ModelAliases["deepseek-v4.1-flash"] != "deepseek-flash" {
		t.Fatalf("reloaded config mismatch: %+v", got)
	}
}

func TestAnthropicSSETranslator(t *testing.T) {
	tr := newAnthropicSSETranslator("qwen4-max")
	_, _ = tr.translateData(`{"type":"message_start","message":{"id":"msg_99","usage":{"input_tokens":12,"cache_read_input_tokens":40}}}`)
	chunks1, err := tr.translateData(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	chunks2, err := tr.translateData(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, _ = tr.translateData(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`)
	chunks3, err := tr.translateData(`{"type":"message_stop"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(chunks1) != 1 || !strings.Contains(string(chunks1[0]), `"reasoning_content":"plan"`) {
		t.Fatalf("expected thinking chunk, got %s", string(chunks1[0]))
	}
	if len(chunks2) != 1 || !strings.Contains(string(chunks2[0]), `"content":"done"`) {
		t.Fatalf("expected text chunk, got %s", string(chunks2[0]))
	}
	if len(chunks3) != 2 || !strings.Contains(string(chunks3[1]), "[DONE]") {
		t.Fatalf("expected final chunk + [DONE], got %d chunks", len(chunks3))
	}
	if !strings.Contains(string(chunks3[0]), `"cached_tokens":40`) || !strings.Contains(string(chunks3[0]), `"prompt_tokens":52`) {
		t.Fatalf("expected cache read tokens aggregated in final usage, got %s", string(chunks3[0]))
	}
}

func TestMultiAccountPoolListPatchTransferAndPerAccountGuard(t *testing.T) {
	saved := map[string]json.RawMessage{
		"qwenwork-intl-u1.json": json.RawMessage(`{"type":"qwenwork-intl","uid":"u1","account_id":"qwenwork-intl-u1","label":"acct-a","token":"tok_a","origin":"https://gateway.qwenwork.ai","priority":4,"proxy_url":"http://network-proxy:7924"}`),
		"qwenwork-intl-u2.json": json.RawMessage(`{"type":"qwenwork-intl","uid":"u2","account_id":"qwenwork-intl-u2","label":"acct-b","token":"tok_b","origin":"https://gateway.qwenwork.ai","priority":3}`),
	}

	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(map[string]any{
				"files": []map[string]any{
					{"auth_index": "idx1", "name": "qwenwork-intl-u1.json", "provider": ProviderIntl, "label": "acct-a", "status": "active"},
					{"auth_index": "idx2", "name": "qwenwork-intl-u2.json", "provider": ProviderIntl, "label": "acct-b", "status": "active"},
					{"auth_index": "idx_other", "name": "workbuddy-x.json", "provider": "workbuddy", "label": "other"},
				},
			})
		case pluginabi.MethodHostAuthGet:
			b, _ := json.Marshal(payload)
			var r struct {
				AuthIndex string `json:"auth_index"`
			}
			_ = json.Unmarshal(b, &r)
			name := "qwenwork-intl-u1.json"
			if r.AuthIndex == "idx2" {
				name = "qwenwork-intl-u2.json"
			}
			return json.Marshal(map[string]any{
				"auth_index": r.AuthIndex,
				"name":       name,
				"json":       saved[name],
			})
		case pluginabi.MethodHostAuthSave:
			b, _ := json.Marshal(payload)
			var r struct {
				Name string          `json:"name"`
				JSON json.RawMessage `json:"json"`
			}
			_ = json.Unmarshal(b, &r)
			saved[r.Name] = r.JSON
			return json.RawMessage(`{"status":"ok"}`), nil
		case pluginabi.MethodHostHTTPDo:
			b, _ := json.Marshal(payload)
			var wrap struct {
				Request pluginapi.HTTPRequest `json:"request"`
			}
			_ = json.Unmarshal(b, &wrap)
			switch {
			case strings.Contains(wrap.Request.URL, "/account-context"):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"user":{"is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":500.2,"exceeded":false}}}`),
				})
			case strings.Contains(wrap.Request.URL, walletsPath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"active_wallets":{"wallets":[{"balance":0.2,"valid_to":"2026-12-27T00:00:00+08:00"},{"balance":500,"valid_to":"2027-03-26T18:00:00+08:00"}]},"daily_credits":{"total_balance":0.2},"longterm_credits":{"total_balance":500},"monthly_credits":{"total_balance":0}}}`),
				})
			default:
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)})
			}
		default:
			t.Fatalf("unexpected RPC method: %s", method)
			return nil, nil
		}
	})

	// 1. Refresh all wallets concurrently
	refResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "POST", Path: routeWalletsRefresh}, "cb-ref")
	if err != nil || refResp.StatusCode != http.StatusOK || !strings.Contains(string(refResp.Body), `"refreshed":2`) {
		t.Fatalf("refresh all wallets failed: status=%d body=%s err=%v", refResp.StatusCode, string(refResp.Body), err)
	}

	// 2. Dashboard lists both accounts (ignoring non-QwenWork workbuddy entry) with aggregated pool credits
	dashResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "GET", Path: routeDashboard}, "")
	if err != nil || dashResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard failed: %v", err)
	}
	var dash struct {
		AccountCount int               `json:"account_count"`
		SumLongterm  float64           `json:"sum_longterm"`
		Accounts     []PoolAccountView `json:"accounts"`
	}
	if err := json.Unmarshal(dashResp.Body, &dash); err != nil {
		t.Fatalf("unmarshal dashboard: %v", err)
	}
	if dash.AccountCount != 2 || dash.SumLongterm != 1000 {
		t.Fatalf("expected 2 accounts with 1000 total longterm credits, got count=%d sum_long=%.2f", dash.AccountCount, dash.SumLongterm)
	}

	// 3. Patch account priority, proxy_url, and per-account daily protection override (burn long-term on u2 while global guard is ON)
	cfg := DefaultRuntimeConfig()
	cfg.DailyCreditProtection = true
	cfg.DailyCreditReserve = 1.0
	_ = svc.saveRuntimeConfig(cfg)

	patchBody := []byte(`{"auth_index":"idx2","account_key":"qwenwork-intl-u2","priority":5,"proxy_url":"http://network-proxy:7915","policy":{"daily_credit_protection":false}}`)
	pResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "POST", Path: routeAccountPatch, Body: patchBody}, "")
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("account patch failed: status=%d body=%s err=%v", pResp.StatusCode, string(pResp.Body), err)
	}
	if !strings.Contains(string(saved["qwenwork-intl-u2.json"]), "http://network-proxy:7915") {
		t.Fatalf("expected updated proxy_url persisted via host.auth.save, got %s", string(saved["qwenwork-intl-u2.json"]))
	}

	// Verify u1 is blocked by global daily guard, while u2 bypasses it due to per-account override!
	c1, _ := svc.resolveCredential(saved["qwenwork-intl-u1.json"], ProviderIntl)
	c2, _ := svc.resolveCredential(saved["qwenwork-intl-u2.json"], ProviderIntl)
	if blocked1, _, _ := svc.checkDailyCreditProtection("cb1", c1); !blocked1 {
		t.Fatalf("expected u1 to be blocked by global daily guard")
	}
	if blocked2, _, _ := svc.checkDailyCreditProtection("cb2", c2); blocked2 {
		t.Fatalf("expected u2 to bypass daily guard via per-account override")
	}

	// 4. Export & import transfer bundle
	expResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "POST", Path: routeTransferExport, Body: []byte(`{}`)}, "")
	if err != nil || expResp.StatusCode != http.StatusOK || !strings.Contains(string(expResp.Body), `"count":2`) {
		t.Fatalf("transfer export failed: status=%d body=%s", expResp.StatusCode, string(expResp.Body))
	}
	impResp, err := svc.handleManagement(pluginapi.ManagementRequest{Method: "POST", Path: routeTransferImport, Body: expResp.Body}, "")
	if err != nil || impResp.StatusCode != http.StatusOK || !strings.Contains(string(impResp.Body), `"imported":2`) {
		t.Fatalf("transfer import failed: status=%d body=%s", impResp.StatusCode, string(impResp.Body))
	}
}

package qwenwork

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV037Quota429WithEmptyWalletTriggers24hCredentialCooldown(t *testing.T) {
	var chatCalls int
	var walletCalls int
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
		case strings.Contains(wrap.Request.URL, accountContextPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"id":"u1","is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":0,"exceeded":false}}}`),
			})
		case strings.Contains(wrap.Request.URL, walletsPath):
			walletCalls++
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"active_wallets":{"wallets":[],"total":0},"daily_credits":{"total_balance":0},"longterm_credits":{"total_balance":-0.0014},"monthly_credits":{"total_balance":0}}}`),
			})
		default:
			chatCalls++
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusTooManyRequests,
				Body:       []byte(`{"error":"rate limit"}`),
			})
		}
	})

	cfg := DefaultRuntimeConfig()
	cfg.FallbackEnabled = true
	cfg.FallbackModels = []string{"qwen3.8-flash"}
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","label":"ferouzpavlides49","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	abiErr := asABIError(err)
	if abiErr == nil || abiErr.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr.CredentialScoped || abiErr.RetryAfterSeconds != 86400 {
		t.Fatalf("expected 24h credential quota cooldown, got %+v", abiErr)
	}
	if chatCalls != 1 || walletCalls != 1 {
		t.Fatalf("expected 1 chat call (no fallback on exhausted account) and 1 wallet refresh, got chat=%d wallet=%d", chatCalls, walletCalls)
	}

	// Follow-up request must short-circuit at gateway level with 0 upstream calls.
	_, err = svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb2",
	})
	abiErr2 := asABIError(err)
	if abiErr2 == nil || abiErr2.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr2.CredentialScoped || !strings.Contains(abiErr2.Message, "source=gateway") || chatCalls != 1 {
		t.Fatalf("expected gateway short-circuit with 0 extra chat calls, got err=%+v chatCalls=%d", abiErr2, chatCalls)
	}

	// Clearing ("acct", "*") lifts the cooldown.
	acctKey := "qwenwork-intl-u1"
	svc.clearCooldownEntry(acctKey, cooldownAccountModel)
	if cooling, _ := svc.isAccountQuotaCooling(acctKey); cooling {
		t.Fatal("expected clearCooldownEntry(acct, '*') to lift account quota cooldown")
	}
}

func TestV037Quota429WithActiveDailyWindowCoolsUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, cstZone).UTC()
	nextReset := nextCSTDayStart(now) // 14 hours away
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
		case strings.Contains(wrap.Request.URL, accountContextPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"id":"u2","is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":0,"exceeded":false}}}`),
			})
		case strings.Contains(wrap.Request.URL, walletsPath):
			body, _ := json.Marshal(map[string]any{
				"data": map[string]any{
					"active_wallets":   map[string]any{"wallets": []any{map[string]any{"balance": 0, "valid_to": nextReset.In(cstZone).Format(time.RFC3339)}}, "total": 1},
					"daily_credits":    map[string]any{"total_balance": 0},
					"longterm_credits": map[string]any{"total_balance": 0},
					"monthly_credits":  map[string]any{"total_balance": 0},
				},
			})
			return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: body})
		default:
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusTooManyRequests,
				Body:       []byte(`{"error":"rate limit"}`),
			})
		}
	})
	svc.Now = func() time.Time { return now }

	storage := []byte(`{"type":"qwenwork-intl","token":"t2","uid":"u2","label":"daily-zero","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	abiErr := asABIError(err)
	wantSec := int(nextReset.Sub(now).Seconds())
	if abiErr == nil || abiErr.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr.CredentialScoped || abiErr.RetryAfterSeconds != wantSec {
		t.Fatalf("expected cooldown until daily reset (%ds), got %+v", wantSec, abiErr)
	}
}

func TestV037Transient429WithPositiveBalanceStaysTransient(t *testing.T) {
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
		case strings.Contains(wrap.Request.URL, accountContextPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"id":"u3","is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":550,"exceeded":false}}}`),
			})
		case strings.Contains(wrap.Request.URL, walletsPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"active_wallets":{"wallets":[],"total":0},"daily_credits":{"total_balance":50},"longterm_credits":{"total_balance":500},"monthly_credits":{"total_balance":0}}}`),
			})
		default:
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusTooManyRequests,
				Body:       []byte(`{"error":"rate limit"}`),
			})
		}
	})

	storage := []byte(`{"type":"qwenwork-intl","token":"t3","uid":"u3","label":"healthy","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	abiErr := asABIError(err)
	if abiErr == nil || abiErr.Code != pluginabi.ErrorCodeTransientRateLimit || abiErr.CredentialScoped {
		t.Fatalf("expected transient_rate_limit when balance is positive, got %+v", abiErr)
	}
	if cooling, _ := svc.isAccountQuotaCooling("qwenwork-intl-u3"); cooling {
		t.Fatal("positive-balance transient 429 must not trigger account quota cooldown")
	}
}

func TestV037Quota402WithoutWalletStillCools24h(t *testing.T) {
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
		case strings.Contains(wrap.Request.URL, accountContextPath), strings.Contains(wrap.Request.URL, walletsPath):
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusInternalServerError,
				Body:       []byte(`{"error":"wallet down"}`),
			})
		default:
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusPaymentRequired,
				Body:       []byte(`{"error":"insufficient balance"}`),
			})
		}
	})

	storage := []byte(`{"type":"qwenwork-intl","token":"t4","uid":"u4","label":"no-wallet","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	abiErr := asABIError(err)
	if abiErr == nil || abiErr.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr.CredentialScoped || abiErr.RetryAfterSeconds != 86400 {
		t.Fatalf("expected 24h credential quota cooldown on 402 even when wallet fetch fails, got %+v", abiErr)
	}
}

func TestV037InlineSSE429WithZeroWalletTriggers24hCooldown(t *testing.T) {
	type mockStream struct {
		chunks []streamChunk
		idx    int
	}
	streams := map[string]*mockStream{}
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostHTTPDo:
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
			case strings.Contains(wrap.Request.URL, accountContextPath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"user":{"id":"u5","is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":0,"exceeded":false}}}`),
				})
			case strings.Contains(wrap.Request.URL, walletsPath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"active_wallets":{"wallets":[],"total":0},"daily_credits":{"total_balance":0},"longterm_credits":{"total_balance":0},"monthly_credits":{"total_balance":0}}}`),
				})
			}
		case pluginabi.MethodHostHTTPDoStream:
			streams["s1"] = &mockStream{chunks: []streamChunk{
				{Payload: []byte("data: {\"error\":{\"message\":\"rate limit\",\"code\":429}}\n\n"), Done: true},
			}}
			return json.Marshal(upstreamStream{Status: http.StatusOK, ID: "s1"})
		case pluginabi.MethodHostHTTPStreamRead:
			st := streams["s1"]
			if st == nil || st.idx >= len(st.chunks) {
				return json.Marshal(streamChunk{Done: true})
			}
			ch := st.chunks[st.idx]
			st.idx++
			return json.Marshal(ch)
		case pluginabi.MethodHostHTTPStreamClose:
			return json.RawMessage(`{}`), nil
		}
		return json.RawMessage(`{}`), nil
	})

	storage := []byte(`{"type":"qwenwork-intl","token":"t5","uid":"u5","label":"sse-zero","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.executeStream(executorRPCRequest{
		StreamID: "out-1",
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb1",
	})
	abiErr := asABIError(err)
	if abiErr == nil || abiErr.Code != pluginabi.ErrorCodeCredentialQuota || !abiErr.CredentialScoped || abiErr.RetryAfterSeconds != 86400 {
		t.Fatalf("expected 24h credential quota cooldown on inline SSE 429 with zero wallet, got %+v", abiErr)
	}
}

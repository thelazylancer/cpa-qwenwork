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

func TestDesktopHeaders292AndMaaSFingerprint(t *testing.T) {
	dh := desktopHeaders("t1")
	if dh.Get("User-Agent") != "qoderwork/2.10.2" {
		t.Fatalf("unexpected desktop UA: %s", dh.Get("User-Agent"))
	}
	if dh.Get("X-QwenWork-Version") != "2.10.2" || dh.Get("X-QwenWork-Release-Version") != "2.10.2-26123102" || dh.Get("X-QwenWork-Build") != "26123102" || dh.Get("X-QwenWork-App-Mode") != "standard" {
		t.Fatalf("missing 2.10.2 desktop headers: %+v", dh)
	}
	if dh.Get("X-QwenWork-Platform") != "win32" || dh.Get("X-QwenWork-Arch") != "x64" {
		t.Fatalf("expected fixed win32/x64 desktop headers, got %s/%s", dh.Get("X-QwenWork-Platform"), dh.Get("X-QwenWork-Arch"))
	}
	if dh.Get("X-Request-Id") == "" {
		t.Fatalf("expected non-empty X-Request-Id")
	}
	if dh.Get("X-QwenWork-Language") != "" {
		t.Fatalf("generic desktop headers must omit X-QwenWork-Language, got %q", dh.Get("X-QwenWork-Language"))
	}
	ih := desktopHeadersForSite(SiteIntl, "t2")
	if ih.Get("User-Agent") != "qoderwork/2.1.0" || ih.Get("X-QwenWork-Version") != "2.1.0" || ih.Get("X-QwenWork-Build") != "26120204" || ih.Get("X-QwenWork-App-Mode") != "standard" {
		t.Fatalf("unexpected intl desktop headers: %+v", ih)
	}
	if ih.Get("X-QwenWork-Platform") != "win32" || ih.Get("X-QwenWork-Arch") != "x64" {
		t.Fatalf("expected fixed win32/x64 intl headers, got %s/%s", ih.Get("X-QwenWork-Platform"), ih.Get("X-QwenWork-Arch"))
	}
	cnCtx := accountContextHeadersForSite(SiteCN, "t1")
	if cnCtx.Get("X-QwenWork-Language") != "zh-CN" || cnCtx.Get("User-Agent") != "qoderwork/2.10.2" {
		t.Fatalf("unexpected CN account-context headers: %+v", cnCtx)
	}
	intlCtx := accountContextHeadersForSite(SiteIntl, "t2")
	if intlCtx.Get("X-QwenWork-Language") != "en-US" || intlCtx.Get("User-Agent") != "qoderwork/2.1.0" {
		t.Fatalf("unexpected INTL account-context headers: %+v", intlCtx)
	}

	mh := buildMaaSHeaders(&sessionTicket{AccessToken: "sk-t2", SessionID: "sess-1"}, "seed", true, protoAnthropic)
	if mh.Get("User-Agent") != MaasEngineUserAgent {
		t.Fatalf("unexpected MaaS UA: %s", mh.Get("User-Agent"))
	}
	if mh.Get("anthropic-version") != AnthropicVersionHeader {
		t.Fatalf("missing anthropic-version header")
	}
	for k := range mh {
		if strings.HasPrefix(strings.ToLower(k), "x-mm-") {
			t.Fatalf("MaaS headers must not include x-mm-* header: %s", k)
		}
	}
}

func TestSessionTokenExchangeRotationAndTargetedInvalidation(t *testing.T) {
	baseNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := baseNow
	mintCalls := 0
	exchangeCalls := 0
	exchangeStatus := http.StatusOK

	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		switch {
		case strings.Contains(wrap.Request.URL, desktopSessionsPath):
			mintCalls++
			var body map[string]any
			_ = json.Unmarshal(wrap.Request.Body, &body)
			if asString(body["session_id"]) == "" {
				t.Fatalf("expected deterministic session_id in desktop-sessions body")
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body: []byte(`{"access_token":"tok_v1","base_url":"https://api1.qwenwork.ai/v1","session_id":"` + asString(body["session_id"]) + `","ttl_ms":7200000,"expires_at_ms":` +
					jsonNumber(now.Add(2*time.Hour).UnixMilli()) + `}`),
			})
		case strings.Contains(wrap.Request.URL, accessTokenExchangePath):
			exchangeCalls++
			if exchangeStatus != http.StatusOK {
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: exchangeStatus, Body: []byte(`{"error":"temp"}`)})
			}
			// Return seconds-based expires_at to verify sec/ms normalization
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"tok_v2","expires_at":` + jsonNumber(now.Add(2*time.Hour).Unix()) + `}`),
			})
		default:
			t.Fatalf("unexpected URL: %s", wrap.Request.URL)
			return nil, nil
		}
	})
	svc.Now = func() time.Time { return now }

	cred, _ := svc.resolveCredential([]byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`), ProviderIntl)
	t1, err := svc.ensureSession("cb", cred, "conv-a", "")
	if err != nil || t1.AccessToken != "tok_v1" || t1.BaseURL != "https://api1.qwenwork.ai" {
		t.Fatalf("initial mint failed: %+v err=%v", t1, err)
	}
	if mintCalls != 1 {
		t.Fatalf("expected 1 mint, got %d", mintCalls)
	}

	// Advance past ttl/2 -> triggers in-place exchange, NOT mint
	now = baseNow.Add(65 * time.Minute)
	t2, err := svc.ensureSession("cb", cred, "conv-a", "")
	if err != nil || t2.AccessToken != "tok_v2" {
		t.Fatalf("expected rotated tok_v2, got %+v err=%v", t2, err)
	}
	if exchangeCalls != 1 || mintCalls != 1 {
		t.Fatalf("expected 1 exchange & 1 mint, got exchange=%d mint=%d", exchangeCalls, mintCalls)
	}

	// Targeted invalidation with stale credential ID must NOT drop tok_v2
	svc.invalidateSession(cred, "conv-a", t1.CredentialID)
	t3, err := svc.ensureSession("cb", cred, "conv-a", "")
	if err != nil || t3.AccessToken != "tok_v2" || mintCalls != 1 {
		t.Fatalf("stale invalidation should not evict tok_v2: %+v err=%v mint=%d", t3, err, mintCalls)
	}

	// Exchange temp 503 backoff keeps existing valid token
	now = now.Add(65 * time.Minute)
	exchangeStatus = http.StatusServiceUnavailable
	t4, err := svc.ensureSession("cb", cred, "conv-a", "")
	if err != nil || t4.AccessToken != "tok_v2" {
		t.Fatalf("temp exchange failure should keep existing ticket: %+v err=%v", t4, err)
	}
	if mintCalls != 1 {
		t.Fatalf("temp exchange failure should not re-mint, got mint=%d", mintCalls)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOpenAIStreamNormalizerQuirks(t *testing.T) {
	norm := newOpenAIStreamNormalizer("deepseek-v4.1-flash")

	// 1. Same upstream index with two different non-empty tool_call IDs splits into distinct indices
	c1, err := norm.processData(`{"id":"1","model":"raw","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f1","arguments":"{\"a\":"}}]}}]}`)
	if err != nil || len(c1) != 1 || !strings.Contains(string(c1[0]), `"index":0`) {
		t.Fatalf("first tool call failed: %v %s", err, c1)
	}
	// Continuation with empty id stays on index 0
	c2, err := norm.processData(`{"id":"1","model":"raw","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`)
	if err != nil || len(c2) != 1 || !strings.Contains(string(c2[0]), `"index":0`) {
		t.Fatalf("continuation tool call failed: %v %s", err, c2)
	}
	// New non-empty id on same upstream index=0 must split to index=1
	c3, err := norm.processData(`{"id":"1","model":"raw","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_b","type":"function","function":{"name":"f2","arguments":"{}"}}]}}]}`)
	if err != nil || len(c3) != 1 || !strings.Contains(string(c3[0]), `"index":1`) {
		t.Fatalf("reused upstream index with new id must split to index 1: %v %s", err, c3)
	}

	// 2. Delta-less finish chunk + provider metadata + float integer usage cleanup
	c4, err := norm.processData(`{"id":"1","model":"raw","choices":[{"index":0,"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10.0,"completion_tokens":5.0,"total_tokens":15.0},"raw_usage":{"k":1},"sub_usages":[],"metadata":{},"agent":{}}`)
	if err != nil || len(c4) != 1 {
		t.Fatalf("delta-less finish chunk failed: %v %s", err, c4)
	}
	if !strings.Contains(string(c4[0]), `"delta":{}`) || !strings.Contains(string(c4[0]), `"model":"deepseek-v4.1-flash"`) || !strings.Contains(string(c4[0]), `"raw_usage"`) {
		t.Fatalf("unexpected normalized finish chunk: %s", string(c4[0]))
	}

	// 3. Leading <think>...</think> routes to reasoning_content
	nt := newOpenAIStreamNormalizer("glm-5.4")
	o1, err := nt.processData(`{"id":"2","choices":[{"index":0,"delta":{"content":"<think>step"}}],"model":"x"}`)
	if err != nil || len(o1) != 1 || !strings.Contains(string(o1[0]), `"reasoning_content":"step"`) {
		t.Fatalf("expected reasoning_content extraction, got %s err=%v", o1, err)
	}
	o2, err := nt.processData(`{"id":"2","choices":[{"index":0,"delta":{"content":" one</think>hello"}}],"model":"x"}`)
	if err != nil || len(o2) != 1 || !strings.Contains(string(o2[0]), `"reasoning_content":" one"`) || !strings.Contains(string(o2[0]), `"content":"hello"`) {
		t.Fatalf("expected split reasoning & content, got %s err=%v", o2, err)
	}

	// 4. Unmatched </think> contamination triggers retryable 502
	nu := newOpenAIStreamNormalizer("glm-5.4")
	_, err = nu.processData(`{"id":"3","choices":[{"index":0,"delta":{"content":"leaked</think>oops"}}],"model":"x"}`)
	if err == nil {
		t.Fatalf("expected unmatched </think> to return error")
	}
	abiErr := asABIError(err)
	if abiErr.HTTPStatus != http.StatusBadGateway || !abiErr.Retryable {
		t.Fatalf("expected retryable 502, got %+v", abiErr)
	}

	// 5. HTTP 200 inline SSE error payload classified properly
	ne := newOpenAIStreamNormalizer("glm-5.4")
	_, err = ne.processData(`{"error":{"message":"rate limit exceeded","code":429}}`)
	if err == nil || asABIError(err).Code != pluginabi.ErrorCodeTransientRateLimit {
		t.Fatalf("expected transient rate limit error, got %v", err)
	}
}

func TestMultiProtocolNativePassthroughAndCrossBridge(t *testing.T) {
	var seenPath string
	var seenBody map[string]any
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
		case strings.HasSuffix(wrap.Request.URL, "/v1/messages"):
			seenPath = "/v1/messages"
			_ = json.Unmarshal(wrap.Request.Body, &seenBody)
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"qwen4-max","stop_reason":"end_turn","content":[{"type":"text","text":"native ok"}],"usage":{"input_tokens":5,"cache_read_input_tokens":100,"output_tokens":3}}`),
			})
		case strings.HasSuffix(wrap.Request.URL, "/v1/chat/completions"):
			seenPath = "/v1/chat/completions"
			_ = json.Unmarshal(wrap.Request.Body, &seenBody)
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"c1","model":"deepseek-flash","choices":[{"index":0,"message":{"role":"assistant","content":"bridged ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":80}}}`),
			})
		default:
			t.Fatalf("unexpected URL: %s", wrap.Request.URL)
			return nil, nil
		}
	})
	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)

	// 1. Native Anthropic client -> Anthropic upstream model (qwen4-max): cache_control preserved!
	res1, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "qwen4-max@high",
			Format:       "claude",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"qwen4-max","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
		},
		Callback: "cb1",
	})
	if err != nil {
		t.Fatalf("native claude failed: %v", err)
	}
	if seenPath != "/v1/messages" || !strings.Contains(string(res1.Payload), `"native ok"`) {
		t.Fatalf("unexpected native claude path/resp: %s %s", seenPath, string(res1.Payload))
	}
	rawSeen, _ := json.Marshal(seenBody)
	if !strings.Contains(string(rawSeen), `"ephemeral"`) || !strings.Contains(string(rawSeen), `"effort":"high"`) {
		t.Fatalf("native passthrough lost cache_control or effort: %s", string(rawSeen))
	}

	// 2. Anthropic client -> OpenAI upstream model (deepseek-flash): input_tokens subtracts cached_tokens!
	res2, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "claude",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb2",
	})
	if err != nil {
		t.Fatalf("claude->openai bridge failed: %v", err)
	}
	if seenPath != "/v1/chat/completions" {
		t.Fatalf("expected /v1/chat/completions, got %s", seenPath)
	}
	if !strings.Contains(string(res2.Payload), `"input_tokens":20`) || !strings.Contains(string(res2.Payload), `"cache_read_input_tokens":80`) {
		t.Fatalf("expected uncached input_tokens=20 & cache_read_input_tokens=80, got %s", string(res2.Payload))
	}

	// 3. Responses client -> OpenAI upstream model
	res3, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai-response",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","instructions":"be terse","input":"ping"}`),
		},
		Callback: "cb3",
	})
	if err != nil {
		t.Fatalf("responses->openai bridge failed: %v", err)
	}
	if !strings.Contains(string(res3.Payload), `"object":"response"`) || !strings.Contains(string(res3.Payload), `"bridged ok"`) {
		t.Fatalf("unexpected responses output: %s", string(res3.Payload))
	}

	// 4. OpenAI Chat tool_result images surfaced to trailing user message
	oaiWithToolImg := map[string]any{
		"messages": []any{
			map[string]any{"role": "tool", "tool_call_id": "tc1", "content": []any{
				map[string]any{"type": "text", "text": "screenshot"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA"}},
			}},
		},
	}
	normalizeOpenAIChatToolImages(oaiWithToolImg)
	msgs := oaiWithToolImg["messages"].([]any)
	if len(msgs) != 2 || asString(msgs[1].(map[string]any)["role"]) != "user" {
		t.Fatalf("expected trailing user message with tool image, got %+v", msgs)
	}
}

func TestStreamPreCommitBufferingFallbackOnSSEError(t *testing.T) {
	type mockStream struct {
		chunks []streamChunk
		idx    int
	}
	streams := map[string]*mockStream{}
	var attempts []string
	var emitted []string
	openIdx := 0

	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostHTTPDo:
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"sk-mm-1","base_url":"https://api1.qwenwork.ai","ttl_ms":7200000}`),
			})
		case pluginabi.MethodHostHTTPDoStream:
			b, _ := json.Marshal(payload)
			var wrap struct {
				Request pluginapi.HTTPRequest `json:"request"`
			}
			_ = json.Unmarshal(b, &wrap)
			var reqBody map[string]any
			_ = json.Unmarshal(wrap.Request.Body, &reqBody)
			mdl := asString(reqBody["model"])
			attempts = append(attempts, mdl)
			openIdx++
			id := "up-" + jsonNumber(int64(openIdx))
			if mdl == "deepseek-flash" {
				// HTTP 200 followed immediately by an inline SSE 429 error frame!
				streams[id] = &mockStream{chunks: []streamChunk{
					{Payload: []byte("data: {\"error\":{\"message\":\"rate limit\",\"code\":429}}\n\n"), Done: true},
				}}
			} else {
				streams[id] = &mockStream{chunks: []streamChunk{
					{Payload: []byte("data: {\"id\":\"fb\",\"model\":\"qwen3.8-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n")},
					{Payload: []byte("data: [DONE]\n\n"), Done: true},
				}}
			}
			return json.Marshal(upstreamStream{Status: http.StatusOK, ID: id})
		case pluginabi.MethodHostHTTPStreamRead:
			b, _ := json.Marshal(payload)
			var r struct {
				StreamID string `json:"stream_id"`
			}
			_ = json.Unmarshal(b, &r)
			st := streams[r.StreamID]
			if st == nil || st.idx >= len(st.chunks) {
				return json.Marshal(streamChunk{Done: true})
			}
			ch := st.chunks[st.idx]
			st.idx++
			return json.Marshal(ch)
		case pluginabi.MethodHostHTTPStreamClose:
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamEmit:
			b, _ := json.Marshal(payload)
			var r struct {
				Payload []byte `json:"payload"`
			}
			_ = json.Unmarshal(b, &r)
			emitted = append(emitted, string(r.Payload))
			return json.RawMessage(`{}`), nil
		default:
			return json.RawMessage(`{}`), nil
		}
	})

	cfg := DefaultRuntimeConfig()
	cfg.FallbackEnabled = true
	cfg.FallbackModels = []string{"qwen3.8-flash"}
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)
	_, err := svc.executeStream(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`),
		},
		Callback: "cb",
		StreamID: "down-1",
	})
	if err != nil {
		t.Fatalf("expected pre-commit fallback to succeed, got %v", err)
	}
	svc.wg.Wait()
	if len(attempts) != 2 || attempts[0] != "deepseek-flash" || attempts[1] != "qwen3.8-flash" {
		t.Fatalf("expected fallback sequence, got %v", attempts)
	}
	joined := strings.Join(emitted, "")
	if strings.Contains(joined, "rate limit") || !strings.Contains(joined, `"content":"hello"`) {
		t.Fatalf("expected clean fallback output without error leak, got %s", joined)
	}
	// Tolerance=1: first transient 429 records streak without parking; second 429 cools down
	if cooling, _, _ := svc.isModelCooling("qwenwork-intl-u1", "deepseek-flash"); cooling {
		t.Fatalf("first transient 429 should be tolerated without cooling")
	}
	svc.recordModelRateLimit("qwenwork-intl-u1", "deepseek-flash", 0)
	if cooling, _, _ := svc.isModelCooling("qwenwork-intl-u1", "deepseek-flash"); !cooling {
		t.Fatalf("expected primary model to be cooled after second 429")
	}
}

func TestReactiveIllegalRefMendAndCache(t *testing.T) {
	calls := 0
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		if strings.Contains(wrap.Request.URL, desktopSessionsPath) {
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"sk-mm-1","base_url":"https://api1.qwenwork.ai","ttl_ms":7200000}`),
			})
		}
		calls++
		if calls == 1 {
			// Verify literal "$ref" property triggers reactive mend
			if !strings.Contains(string(wrap.Request.Body), `"$ref":{"type":"string"}`) {
				t.Fatalf("first call expected literal $ref property intact, got %s", string(wrap.Request.Body))
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusBadRequest,
				Body:       []byte(`{"error":"illegal ref in tool schema"}`),
			})
		}
		if strings.Contains(string(wrap.Request.Body), `"$ref":{"type":"string"}`) {
			t.Fatalf("expected literal $ref property moved to description after mend, got %s", string(wrap.Request.Body))
		}
		return json.Marshal(pluginapi.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"ok1","model":"deepseek-flash","choices":[{"index":0,"message":{"role":"assistant","content":"mended"}}]}`),
		})
	})

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)
	payload := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"t","parameters":{"type":"object","properties":{"$ref":{"type":"string"}},"required":["$ref"],"additionalProperties":false}}}]}`)

	res, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      payload,
		},
		Callback: "cb",
	})
	if err != nil || !strings.Contains(string(res.Payload), `"mended"`) || calls != 2 {
		t.Fatalf("expected reactive $ref mend retry success in 2 calls, calls=%d err=%v body=%s", calls, err, string(res.Payload))
	}

	// Second call should proactively apply the cached fix and succeed in 1 upstream call (total=3)
	if _, err := svc.execute(executorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthProvider: ProviderIntl,
			Model:        "deepseek-flash",
			Format:       "openai",
			StorageJSON:  storage,
			Payload:      payload,
		},
		Callback: "cb2",
	}); err != nil || calls != 3 {
		t.Fatalf("expected cached refNames fix to succeed in 1 call, calls=%d err=%v", calls, err)
	}
}

func TestCooldownSkipsPrimaryAndWalletInvalidationOn402(t *testing.T) {
	var seenModels []string
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request pluginapi.HTTPRequest `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		if strings.Contains(wrap.Request.URL, desktopSessionsPath) {
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"access_token":"sk-mm-1","base_url":"https://api1.qwenwork.ai","ttl_ms":7200000}`),
			})
		}
		var reqBody map[string]any
		_ = json.Unmarshal(wrap.Request.Body, &reqBody)
		mdl := asString(reqBody["model"])
		seenModels = append(seenModels, mdl)
		return json.Marshal(pluginapi.HTTPResponse{
			StatusCode: http.StatusPaymentRequired,
			Body:       []byte(`{"error":"insufficient balance"}`),
		})
	})

	svc.mu.Lock()
	svc.wallets["qwenwork-intl-u1"] = WalletSnapshot{AccountKey: "qwenwork-intl-u1", DailyBalance: 50, FetchedAt: svc.now()}
	svc.mu.Unlock()

	cfg := DefaultRuntimeConfig()
	cfg.FallbackEnabled = true
	cfg.FallbackModels = []string{"qwen3.8-flash"}
	_ = svc.saveRuntimeConfig(cfg)

	storage := []byte(`{"type":"qwenwork-intl","token":"t1","uid":"u1","origin":"https://gateway.qwenwork.ai"}`)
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
	if err == nil {
		t.Fatalf("expected error when both models return 402")
	}
	svc.mu.Lock()
	_, walletExists := svc.wallets["qwenwork-intl-u1"]
	svc.mu.Unlock()
	if walletExists {
		t.Fatalf("expected 402 insufficient balance to invalidate wallet cache")
	}

	// Next request sees all candidates cooling and returns source=gateway 429 without calling upstream
	before := len(seenModels)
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
	if err == nil || !strings.Contains(err.Error(), "source=gateway") || len(seenModels) != before {
		t.Fatalf("expected gateway-level cooling 429 without upstream hit, err=%v calls=%d->%d", err, before, len(seenModels))
	}
}

func TestP2PATLoginIdentitiesSwitchPingAndCooldownClear(t *testing.T) {
	saved := map[string]json.RawMessage{}
	svc := newMockService(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthSave:
			b, _ := json.Marshal(payload)
			var r struct {
				Name string          `json:"name"`
				JSON json.RawMessage `json:"json"`
			}
			_ = json.Unmarshal(b, &r)
			saved[r.Name] = r.JSON
			return json.RawMessage(`{"status":"ok"}`), nil
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(map[string]any{
				"auth_index": "idx1",
				"name":       "qwenwork-intl-u1.json",
				"json":       saved["qwenwork-intl-u1.json"],
			})
		case pluginabi.MethodHostHTTPDo:
			b, _ := json.Marshal(payload)
			var wrap struct {
				Request pluginapi.HTTPRequest `json:"request"`
			}
			_ = json.Unmarshal(b, &wrap)
			switch {
			case strings.Contains(wrap.Request.URL, patExchangePath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"token":"pat_tok_1","refresh_token":"rt_pat","expires_in":3600}`),
				})
			case strings.Contains(wrap.Request.URL, "/account-context"):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"user":{"id":"u1","name":"pat-user","email":"p@example.com"},"plan":{"name":"Pro"}}}`),
				})
			case strings.Contains(wrap.Request.URL, pingPath):
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`pong`)})
			case strings.Contains(wrap.Request.URL, authIdentitiesPath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"data":{"c_site_user":{"user_id":"u1","username":"personal-u1","has_active_plan":true},"identities":[{"user_id":"u1","org_id":"org1","org_name":"Acme","team_id":"team1","team_name":"Core","role":"member"}]}}`),
				})
			case strings.Contains(wrap.Request.URL, authSwitchPath):
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"token":"biz_tok_2","expires_in":3600}`),
				})
			default:
				t.Fatalf("unexpected URL: %s", wrap.Request.URL)
				return nil, nil
			}
		default:
			return json.RawMessage(`{}`), nil
		}
	})

	// 1. PAT login
	patResp, err := svc.handleManagement(pluginapi.ManagementRequest{
		Method: "POST", Path: routeLoginPAT,
		Body: []byte(`{"provider":"qwenwork-intl","personal_token":"qw_pat_secret"}`),
	}, "cb-pat")
	if err != nil || patResp.StatusCode != http.StatusOK || !strings.Contains(string(patResp.Body), `"status":"success"`) {
		t.Fatalf("PAT login failed: status=%d body=%s err=%v", patResp.StatusCode, string(patResp.Body), err)
	}

	// 2. Zero-credit ping
	pingResp, err := svc.handleManagement(pluginapi.ManagementRequest{
		Method: "POST", Path: routeAccountPing,
		Body: []byte(`{"auth_index":"idx1"}`),
	}, "cb-ping")
	if err != nil || !strings.Contains(string(pingResp.Body), `"ok":true`) || !strings.Contains(string(pingResp.Body), `"pong"`) {
		t.Fatalf("ping failed: body=%s err=%v", string(pingResp.Body), err)
	}

	// 3. List identities
	idResp, err := svc.handleManagement(pluginapi.ManagementRequest{
		Method: "POST", Path: routeIdentities,
		Body: []byte(`{"auth_index":"idx1"}`),
	}, "cb-id")
	if err != nil || !strings.Contains(string(idResp.Body), `"Acme"`) || !strings.Contains(string(idResp.Body), `"target":"c"`) {
		t.Fatalf("identities failed: body=%s err=%v", string(idResp.Body), err)
	}

	// 4. Hot switch to biz identity
	swResp, err := svc.handleManagement(pluginapi.ManagementRequest{
		Method: "POST", Path: routeSwitchIdentity,
		Body: []byte(`{"auth_index":"idx1","target":"biz","org_id":"org1","team_id":"team1"}`),
	}, "cb-sw")
	if err != nil || swResp.StatusCode != http.StatusOK || !strings.Contains(string(swResp.Body), `"is_biz":true`) {
		t.Fatalf("switch identity failed: status=%d body=%s err=%v", swResp.StatusCode, string(swResp.Body), err)
	}

	// 5. Cooldown listing and clear (tolerance=1: 2nd 429 enters active cooldown)
	svc.recordModelRateLimit("qwenwork-intl-u1", "deepseek-flash", 120)
	svc.recordModelRateLimit("qwenwork-intl-u1", "deepseek-flash", 120)
	if len(svc.listActiveCooldowns()) != 1 {
		t.Fatalf("expected 1 active cooldown")
	}
	clResp, err := svc.handleManagement(pluginapi.ManagementRequest{
		Method: "POST", Path: routeCooldownsClear,
		Body: []byte(`{"account_key":"qwenwork-intl-u1","model":"deepseek-flash"}`),
	}, "")
	if err != nil || clResp.StatusCode != http.StatusOK || len(svc.listActiveCooldowns()) != 0 {
		t.Fatalf("cooldown clear failed: status=%d remaining=%d err=%v", clResp.StatusCode, len(svc.listActiveCooldowns()), err)
	}
}

func TestDesktopPlatformSpoofingAndAccountScopedUUIDv4(t *testing.T) {
	if p, a := desktopPlatformNameFor("linux"), desktopArchNameFor("linux", "amd64"); p != "win32" || a != "x64" {
		t.Fatalf("linux/amd64 must spoof win32/x64, got %s/%s", p, a)
	}
	if p, a := desktopPlatformNameFor("linux"), desktopArchNameFor("linux", "arm64"); p != "win32" || a != "x64" {
		t.Fatalf("linux/arm64 must spoof win32/x64, got %s/%s", p, a)
	}
	if p, a := desktopPlatformNameFor("android"), desktopArchNameFor("android", "arm64"); p != "win32" || a != "x64" {
		t.Fatalf("android/arm64 must spoof win32/x64, got %s/%s", p, a)
	}
	if p, a := desktopPlatformNameFor("darwin"), desktopArchNameFor("darwin", "arm64"); p != "darwin" || a != "arm64" {
		t.Fatalf("darwin/arm64 must stay darwin/arm64, got %s/%s", p, a)
	}

	uDesk := normalizeDesktopSessionUUID("prompt-hash-abc")
	partsDesk := strings.Split(uDesk, "-")
	if len(partsDesk) != 5 || !strings.HasPrefix(partsDesk[2], "4") {
		t.Fatalf("expected UUID v4 nibble '4', got %q", uDesk)
	}

	rawSharedUUID := "11111111-2222-4333-8444-555555555555"
	a1 := normalizeAccountSessionUUID("qwenwork-intl-a", rawSharedUUID)
	a2 := normalizeAccountSessionUUID("qwenwork-intl-a", rawSharedUUID)
	b1 := normalizeAccountSessionUUID("qwenwork-intl-b", rawSharedUUID)
	if a1 != a2 {
		t.Fatalf("same account + seed must be deterministic: %s vs %s", a1, a2)
	}
	if a1 == b1 || a1 == rawSharedUUID {
		t.Fatalf("different accounts must never share session_id: a=%s b=%s raw=%s", a1, b1, rawSharedUUID)
	}
	if parts := strings.Split(a1, "-"); len(parts) != 5 || !strings.HasPrefix(parts[2], "4") {
		t.Fatalf("expected account-scoped UUID v4 nibble '4', got %q", a1)
	}
}

func TestPrepareNativeStripsClientTrackingFields(t *testing.T) {
	model := ModelMeta{ID: "qwen3.8-flash", Format: "anthropic/messages"}
	raw := map[string]any{
		"model":                "qwen3.8-flash",
		"user":                 "client_user_123",
		"prompt_cache_key":     "cache_key_abc",
		"session_id":           "sess_leak_1",
		"conversation_id":      "conv_leak_2",
		"previous_response_id": "resp_leak_3",
		"metadata":             map[string]any{"user_id": "u_track", "session_id": "s_track"},
		"messages":             []any{map[string]any{"role": "user", "content": "hi"}},
	}
	out := prepareNativeUpstreamBody(raw, model, "qwen3.8-flash", protoAnthropic, "", true)
	for _, forbidden := range []string{"user", "prompt_cache_key", "session_id", "conversation_id", "previous_response_id", "metadata"} {
		if _, exists := out[forbidden]; exists {
			t.Fatalf("tracking field %q must be stripped: %+v", forbidden, out)
		}
	}

	raw2 := map[string]any{
		"model":    "qwen3.8-flash",
		"metadata": map[string]any{"user_id": "u_track", "custom_tag": "keep_me"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	out2 := prepareNativeUpstreamBody(raw2, model, "qwen3.8-flash", protoAnthropic, "", true)
	meta2, _ := out2["metadata"].(map[string]any)
	if meta2 == nil || meta2["custom_tag"] != "keep_me" || meta2["user_id"] != nil {
		t.Fatalf("metadata partial strip failed: %+v", out2)
	}
}

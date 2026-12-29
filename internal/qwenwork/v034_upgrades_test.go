package qwenwork

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV034WalletSnapshotSingleFlightAndErrorNonCaching(t *testing.T) {
	var ctxCalls atomic.Int32
	gate := make(chan struct{})
	failMode := atomic.Bool{}

	svc := NewService(func(method string, payload any) (json.RawMessage, error) {
		b, _ := json.Marshal(payload)
		var wrap struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		_ = json.Unmarshal(b, &wrap)
		if strings.Contains(wrap.Request.URL, accountContextPath) {
			if ctxCalls.Add(1) == 1 {
				<-gate
			}
			if failMode.Load() {
				return json.Marshal(pluginapi.HTTPResponse{
					StatusCode: http.StatusInternalServerError,
					Body:       []byte(`{}`),
				})
			}
			return json.Marshal(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"data":{"user":{"id":"u1","is_biz":false},"plan":{"name":"Free"},"quota":{"remaining":42,"exceeded":false}}}`),
			})
		}
		return json.Marshal(pluginapi.HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"data":{}}`),
		})
	}, "0.3.4")

	cred := ResolvedCredential{
		Provider: ProviderIntl,
		Site:     SiteIntl,
		Origin:   OriginIntl,
		UID:      "u1",
		Token:    "tok",
		Label:    "test",
	}

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, err := svc.fetchWalletSnapshot("cb", cred, false)
			if err == nil && snap.RemainingTotal != 42 {
				t.Errorf("unexpected remaining total: %v", snap.RemainingTotal)
			}
			errs <- err
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if got := ctxCalls.Load(); got != 1 {
		t.Fatalf("expected 5 concurrent wallet fetches to coalesce into 1 upstream call, got %d", got)
	}

	// Errors must never be cached.
	svc.wallets = map[string]WalletSnapshot{}
	failMode.Store(true)
	if _, err := svc.fetchWalletSnapshot("cb", cred, true); err == nil {
		t.Fatal("expected upstream 500 error")
	}
	if _, exists := svc.wallets[cred.accountKey()]; exists {
		t.Fatal("failed wallet fetch must not be cached")
	}
}

func TestV034ModelTokenValidation(t *testing.T) {
	if !isValidModelToken("qwen3.8-max:free@high") {
		t.Fatal("valid model token rejected")
	}
	if isValidModelToken("bad model name") || isValidModelToken("bad\nmodel") || isValidModelToken("") {
		t.Fatal("invalid model token accepted")
	}
	longName := make([]byte, 129)
	for i := range longName {
		longName[i] = 'a'
	}
	if isValidModelToken(string(longName)) {
		t.Fatal("overlong model token (>128) accepted")
	}

	cfg := normalizeRuntimeConfig(RuntimeConfig{
		ModelAliases: map[string]string{
			"good-alias":  "qwen3.8-max",
			"bad alias":   "qwen3.8-max",
			"good-alias2": "bad target\n",
		},
		DisabledModels: []string{"ok/model", "bad model!"},
		FallbackModels: []string{"fb:1@low", "fb\tbad"},
		ModelEfforts:   map[string]string{"ok-model": "high", "bad model": "high"},
	})
	if len(cfg.ModelAliases) != 1 || cfg.ModelAliases["good-alias"] != "qwen3.8-max" {
		t.Fatalf("unexpected cleaned aliases: %+v", cfg.ModelAliases)
	}
	if len(cfg.DisabledModels) != 1 || cfg.DisabledModels[0] != "ok/model" {
		t.Fatalf("unexpected cleaned disabled models: %+v", cfg.DisabledModels)
	}
	if len(cfg.FallbackModels) != 1 || cfg.FallbackModels[0] != "fb:1@low" {
		t.Fatalf("unexpected cleaned fallback models: %+v", cfg.FallbackModels)
	}
	if len(cfg.ModelEfforts) != 1 || cfg.ModelEfforts["ok-model"] != "high" {
		t.Fatalf("unexpected cleaned model efforts: %+v", cfg.ModelEfforts)
	}
}

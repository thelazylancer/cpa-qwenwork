package qwenwork

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	desktopSessionsPath = "/api/desktop-sessions"
	sessionRefreshLead  = 5 * time.Minute
	stickyTTL           = 15 * time.Minute
)

type sessionTicket struct {
	AccessToken string
	BaseURL     string
	SessionID   string
	ExpiresAt   time.Time
}

func (s *Service) ensureSession(callbackID string, cred ResolvedCredential) (*sessionTicket, error) {
	key := cred.cacheKey()
	now := s.now()

	s.mu.Lock()
	if t, ok := s.sessions[key]; ok && t != nil && t.AccessToken != "" && now.Add(sessionRefreshLead).Before(t.ExpiresAt) {
		cp := *t
		s.mu.Unlock()
		return &cp, nil
	}
	s.mu.Unlock()

	// Serialize desktop-sessions exchange to prevent thundering herd on cache expiry.
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()

	now = s.now()
	s.mu.Lock()
	if t, ok := s.sessions[key]; ok && t != nil && t.AccessToken != "" && now.Add(sessionRefreshLead).Before(t.ExpiresAt) {
		cp := *t
		s.mu.Unlock()
		return &cp, nil
	}
	s.mu.Unlock()

	resp, err := s.doHTTP(callbackID, http.MethodPost, cred.Origin+desktopSessionsPath, desktopHeaders(cred.Token), []byte("{}"))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fault("invalid_auth", fmt.Sprintf("cpa-qwenwork: desktop-sessions rejected auth (HTTP %d)", resp.StatusCode), resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fault("upstream_error", fmt.Sprintf("cpa-qwenwork: desktop-sessions returned HTTP %d", resp.StatusCode), resp.StatusCode)
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		Token       string `json:"token"`
		BaseURL     string `json:"base_url"`
		SessionID   string `json:"session_id"`
		TTLMs       int64  `json:"ttl_ms"`
		ExpiresAtMs int64  `json:"expires_at_ms"`
		Data        *struct {
			AccessToken string `json:"access_token"`
			Token       string `json:"token"`
			BaseURL     string `json:"base_url"`
			SessionID   string `json:"session_id"`
			TTLMs       int64  `json:"ttl_ms"`
			ExpiresAtMs int64  `json:"expires_at_ms"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &parsed) != nil {
		return nil, fault("upstream_error", "cpa-qwenwork: malformed desktop-sessions response", http.StatusBadGateway)
	}
	tok := firstNonEmpty(parsed.AccessToken, parsed.Token)
	baseURL := strings.TrimSpace(parsed.BaseURL)
	sessID := strings.TrimSpace(parsed.SessionID)
	ttlMs := parsed.TTLMs
	expMs := parsed.ExpiresAtMs
	if parsed.Data != nil {
		tok = firstNonEmpty(tok, parsed.Data.AccessToken, parsed.Data.Token)
		baseURL = firstNonEmpty(baseURL, parsed.Data.BaseURL)
		sessID = firstNonEmpty(sessID, parsed.Data.SessionID)
		if ttlMs == 0 {
			ttlMs = parsed.Data.TTLMs
		}
		if expMs == 0 {
			expMs = parsed.Data.ExpiresAtMs
		}
	}
	if tok == "" || baseURL == "" {
		return nil, fault("upstream_error", "cpa-qwenwork: desktop-sessions missing access_token or base_url", http.StatusBadGateway)
	}
	validBase, err := s.policy.ValidateHTTPSBase(s.ctx, baseURL)
	if err != nil {
		return nil, err
	}
	var exp time.Time
	switch {
	case expMs > 1e12:
		exp = time.UnixMilli(expMs).UTC()
	case expMs > 1e9:
		exp = time.Unix(expMs, 0).UTC()
	case ttlMs > 0:
		exp = now.Add(time.Duration(ttlMs) * time.Millisecond).UTC()
	default:
		exp = now.Add(2 * time.Hour).UTC()
	}

	ticket := &sessionTicket{
		AccessToken: tok,
		BaseURL:     validBase,
		SessionID:   sessID,
		ExpiresAt:   exp,
	}
	s.mu.Lock()
	s.sessions[key] = ticket
	s.mu.Unlock()
	cp := *ticket
	return &cp, nil
}

func (s *Service) invalidateSession(cred ResolvedCredential) {
	s.mu.Lock()
	delete(s.sessions, cred.cacheKey())
	s.mu.Unlock()
}

// deterministicSessionUUID maps a conversation hint into a stable RFC 4122 v5 UUID
// so upstream prompt caches can be reused across multi-turn conversations.
func deterministicSessionUUID(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	ns := []byte{0x6b, 0xa7, 0xb8, 0x10, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	h := sha1.New()
	_, _ = h.Write(ns)
	_, _ = h.Write([]byte("cpa-qwenwork:" + seed))
	sum := h.Sum(nil)
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

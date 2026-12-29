package qwenwork

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	desktopSessionsPath     = "/api/desktop-sessions"
	accessTokenExchangePath = "/v1/access-tokens/exchange"
	sessionRefreshLead      = 5 * time.Minute
	rotationRetryDelay      = 30 * time.Second
	stickyTTL               = 15 * time.Minute
)

var reSessionUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type sessionTicket struct {
	CredentialID string
	AccessToken  string
	BaseURL      string
	SessionID    string
	ExpiresAt    time.Time
	TTL          time.Duration
	RetryWaitAt  time.Time
}

type sessionFlight struct {
	done        chan struct{}
	ticket      *sessionTicket
	err         error
	baseCredID  string
	invalidated bool
}

func fingerprintToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func normalizeMaasBaseURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.TrimSuffix(s, "/v1")
}

// normalizeDesktopSessionUUID maps an arbitrary conversation hint into a stable
// RFC-4122 v4-shaped UUID matching the official desktop client crypto.randomUUID().
func normalizeDesktopSessionUUID(seed string) string {
	trimmed := strings.TrimSpace(seed)
	if trimmed == "" {
		return ""
	}
	if reSessionUUID.MatchString(trimmed) {
		return strings.ToLower(trimmed)
	}
	sum := sha256.Sum256([]byte("cpa-qwenwork:" + trimmed))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// normalizeAccountSessionUUID folds accountID into the session seed so distinct
// accounts never emit the same session_id on failover or shared prompts.
func normalizeAccountSessionUUID(accountID, seed string) string {
	trimmedSeed := strings.TrimSpace(seed)
	if trimmedSeed == "" {
		return ""
	}
	trimmedAcc := strings.TrimSpace(accountID)
	if trimmedAcc == "" {
		return normalizeDesktopSessionUUID(trimmedSeed)
	}
	sum := sha256.Sum256([]byte("cpa-qwenwork:" + trimmedAcc + ":" + trimmedSeed))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// deterministicSessionUUID is retained as an alias for normalizeDesktopSessionUUID.
func deterministicSessionUUID(seed string) string {
	return normalizeDesktopSessionUUID(seed)
}

func sessionScopeKey(cred ResolvedCredential, sessionSeed string) string {
	uuid := normalizeAccountSessionUUID(cred.accountKey(), sessionSeed)
	if uuid == "" {
		uuid = "default"
	}
	return cred.cacheKey() + "|" + uuid
}

func (s *Service) isTicketUsable(t *sessionTicket, now time.Time) bool {
	if t == nil || t.AccessToken == "" {
		return false
	}
	if t.ExpiresAt.IsZero() {
		return true
	}
	if !now.Before(t.ExpiresAt) {
		return false
	}
	if !t.RetryWaitAt.IsZero() && now.Before(t.RetryWaitAt) {
		return true
	}
	lead := sessionRefreshLead
	if t.TTL > 0 {
		lead = t.TTL / 2
	}
	return t.ExpiresAt.Sub(now) > lead
}

func (s *Service) ensureSession(callbackID string, cred ResolvedCredential, sessionSeed, rejectedCredentialID string) (*sessionTicket, error) {
	uuid := normalizeAccountSessionUUID(cred.accountKey(), sessionSeed)
	scope := sessionScopeKey(cred, sessionSeed)

	for {
		now := s.now()
		s.mu.Lock()
		if rejectedCredentialID != "" {
			if cur, ok := s.sessions[scope]; ok && cur != nil && cur.CredentialID == rejectedCredentialID {
				delete(s.sessions, scope)
			}
			if fl, ok := s.sessionFlights[scope]; ok && fl.baseCredID == rejectedCredentialID {
				fl.invalidated = true
				delete(s.sessionFlights, scope)
			}
			rejectedCredentialID = ""
		}

		if cur, ok := s.sessions[scope]; ok && s.isTicketUsable(cur, now) {
			cp := *cur
			s.mu.Unlock()
			return &cp, nil
		}

		if fl, ok := s.sessionFlights[scope]; ok {
			s.mu.Unlock()
			<-fl.done
			if fl.err != nil {
				return nil, fl.err
			}
			if fl.ticket != nil && !fl.invalidated {
				cp := *fl.ticket
				return &cp, nil
			}
			continue
		}

		var existing *sessionTicket
		baseCredID := ""
		if cur := s.sessions[scope]; cur != nil {
			cp := *cur
			existing = &cp
			baseCredID = cur.CredentialID
		}
		fl := &sessionFlight{
			done:       make(chan struct{}),
			baseCredID: baseCredID,
		}
		s.sessionFlights[scope] = fl
		s.mu.Unlock()

		ticket, err := s.resolveFreshSession(callbackID, cred, uuid, existing, now)

		s.mu.Lock()
		stale := fl.invalidated
		if err == nil && ticket != nil && !stale {
			s.sessions[scope] = ticket
		}
		if s.sessionFlights[scope] == fl {
			delete(s.sessionFlights, scope)
		}
		fl.ticket = ticket
		fl.err = err
		close(fl.done)
		s.mu.Unlock()

		if err != nil {
			return nil, err
		}
		cp := *ticket
		return &cp, nil
	}
}

func (s *Service) resolveFreshSession(callbackID string, cred ResolvedCredential, sessionUUID string, existing *sessionTicket, now time.Time) (*sessionTicket, error) {
	if existing != nil && existing.AccessToken != "" && existing.TTL > 0 && (existing.ExpiresAt.IsZero() || now.Before(existing.ExpiresAt)) {
		status, rotated := s.exchangeSessionToken(callbackID, existing, now)
		switch status {
		case "success":
			return rotated, nil
		case "unavailable":
			cp := *existing
			cp.RetryWaitAt = now.Add(rotationRetryDelay)
			return &cp, nil
		}
	}
	return s.mintSessionTicket(callbackID, cred, sessionUUID, now)
}

func (s *Service) exchangeSessionToken(callbackID string, existing *sessionTicket, now time.Time) (string, *sessionTicket) {
	payload, _ := json.Marshal(map[string]int64{
		"ttl_ms": existing.TTL.Milliseconds(),
	})
	h := http.Header{
		"Authorization":   {"Bearer " + existing.AccessToken},
		"Content-Type":    {"application/json"},
		"Accept":          {"application/json"},
		"Accept-Encoding": {"identity"},
		"User-Agent":      {MaasEngineUserAgent},
	}
	resp, err := s.doHTTP(callbackID, http.MethodPost, existing.BaseURL+accessTokenExchangePath, h, payload)
	if err != nil {
		return "unavailable", nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return "rejected", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "unavailable", nil
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		Token       string `json:"token"`
		ExpiresAt   int64  `json:"expires_at"`
		ExpiresAtMs int64  `json:"expires_at_ms"`
		TTLMs       int64  `json:"ttl_ms"`
		Data        *struct {
			AccessToken string `json:"access_token"`
			Token       string `json:"token"`
			ExpiresAt   int64  `json:"expires_at"`
			ExpiresAtMs int64  `json:"expires_at_ms"`
			TTLMs       int64  `json:"ttl_ms"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &parsed) != nil {
		return "unavailable", nil
	}
	tok := firstNonEmpty(parsed.AccessToken, parsed.Token)
	expRaw := parsed.ExpiresAtMs
	if expRaw == 0 {
		expRaw = parsed.ExpiresAt
	}
	ttlMs := parsed.TTLMs
	if parsed.Data != nil {
		tok = firstNonEmpty(tok, parsed.Data.AccessToken, parsed.Data.Token)
		if expRaw == 0 {
			if parsed.Data.ExpiresAtMs > 0 {
				expRaw = parsed.Data.ExpiresAtMs
			} else {
				expRaw = parsed.Data.ExpiresAt
			}
		}
		if ttlMs == 0 {
			ttlMs = parsed.Data.TTLMs
		}
	}
	if tok == "" || expRaw <= 0 {
		return "unavailable", nil
	}
	exp := normalizeSessionExpiry(expRaw)
	next := *existing
	next.CredentialID = fingerprintToken(tok)
	next.AccessToken = tok
	next.ExpiresAt = exp
	next.RetryWaitAt = time.Time{}
	if ttlMs > 0 {
		next.TTL = time.Duration(ttlMs) * time.Millisecond
	} else if d := exp.Sub(now); d > 0 {
		next.TTL = d
	}
	return "success", &next
}

func normalizeSessionExpiry(raw int64) time.Time {
	if raw > 1e12 {
		return time.UnixMilli(raw).UTC()
	}
	return time.Unix(raw, 0).UTC()
}

func (s *Service) mintSessionTicket(callbackID string, cred ResolvedCredential, sessionUUID string, now time.Time) (*sessionTicket, error) {
	reqObj := map[string]any{}
	if sessionUUID != "" {
		reqObj["session_id"] = sessionUUID
	}
	bodyBytes, _ := json.Marshal(reqObj)
	resp, err := s.doHTTP(callbackID, http.MethodPost, cred.Origin+desktopSessionsPath, desktopHeadersForSite(cred.Site, cred.Token), bodyBytes)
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
		ExpiresAt   int64  `json:"expires_at"`
		Data        *struct {
			AccessToken string `json:"access_token"`
			Token       string `json:"token"`
			BaseURL     string `json:"base_url"`
			SessionID   string `json:"session_id"`
			TTLMs       int64  `json:"ttl_ms"`
			ExpiresAtMs int64  `json:"expires_at_ms"`
			ExpiresAt   int64  `json:"expires_at"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &parsed) != nil {
		return nil, fault("upstream_error", "cpa-qwenwork: malformed desktop-sessions response", http.StatusBadGateway)
	}
	tok := firstNonEmpty(parsed.AccessToken, parsed.Token)
	baseURL := strings.TrimSpace(parsed.BaseURL)
	sessID := strings.TrimSpace(parsed.SessionID)
	ttlMs := parsed.TTLMs
	expRaw := parsed.ExpiresAtMs
	if expRaw == 0 {
		expRaw = parsed.ExpiresAt
	}
	if parsed.Data != nil {
		tok = firstNonEmpty(tok, parsed.Data.AccessToken, parsed.Data.Token)
		baseURL = firstNonEmpty(baseURL, parsed.Data.BaseURL)
		sessID = firstNonEmpty(sessID, parsed.Data.SessionID)
		if ttlMs == 0 {
			ttlMs = parsed.Data.TTLMs
		}
		if expRaw == 0 {
			if parsed.Data.ExpiresAtMs > 0 {
				expRaw = parsed.Data.ExpiresAtMs
			} else {
				expRaw = parsed.Data.ExpiresAt
			}
		}
	}
	if tok == "" || baseURL == "" {
		return nil, fault("upstream_error", "cpa-qwenwork: desktop-sessions missing access_token or base_url", http.StatusBadGateway)
	}
	validBase, err := s.policy.ValidateHTTPSBase(s.ctx, normalizeMaasBaseURL(baseURL))
	if err != nil {
		return nil, err
	}
	var exp time.Time
	switch {
	case expRaw > 0:
		exp = normalizeSessionExpiry(expRaw)
	case ttlMs > 0:
		exp = now.Add(time.Duration(ttlMs) * time.Millisecond).UTC()
	default:
		exp = now.Add(2 * time.Hour).UTC()
	}
	var ttl time.Duration
	if ttlMs > 0 {
		ttl = time.Duration(ttlMs) * time.Millisecond
	} else if d := exp.Sub(now); d > 0 {
		ttl = d
	}
	if sessID == "" {
		sessID = sessionUUID
	}

	return &sessionTicket{
		CredentialID: fingerprintToken(tok),
		AccessToken:  tok,
		BaseURL:      validBase,
		SessionID:    sessID,
		ExpiresAt:    exp,
		TTL:          ttl,
	}, nil
}

func (s *Service) invalidateSession(cred ResolvedCredential, sessionSeed, credentialID string) {
	scope := sessionScopeKey(cred, sessionSeed)
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.sessions[scope]; ok && cur != nil {
		if credentialID == "" || cur.CredentialID == credentialID {
			delete(s.sessions, scope)
		}
	}
	if fl, ok := s.sessionFlights[scope]; ok {
		if credentialID == "" || fl.baseCredID == credentialID {
			fl.invalidated = true
			delete(s.sessionFlights, scope)
		}
	}
}

func (s *Service) invalidateAccountCaches(cred ResolvedCredential) {
	prefix := cred.cacheKey() + "|"
	acctKey := cred.accountKey()
	s.mu.Lock()
	for k := range s.sessions {
		if strings.HasPrefix(k, prefix) {
			delete(s.sessions, k)
		}
	}
	for k, fl := range s.sessionFlights {
		if strings.HasPrefix(k, prefix) {
			fl.invalidated = true
			delete(s.sessionFlights, k)
		}
	}
	delete(s.wallets, acctKey)
	s.mu.Unlock()
}

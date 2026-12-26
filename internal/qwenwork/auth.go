package qwenwork

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	deviceSelectPath      = "/device/selectAccounts"
	deviceTokenPollPath   = "/api/v1/deviceToken/poll"
	deviceTokenRefreshPath = "/api/v1/deviceToken/refresh"
	accountContextPath    = "/api/v1/adapter/user/account-context?include=user,plan,quota"
	loginSessionTTL       = 10 * time.Minute
	spentRefreshTTL       = 3 * time.Minute
)

// CredentialFile is the JSON structure persisted in CPA's oauth auth directory.
type CredentialFile struct {
	Type                   string   `json:"type"`
	Provider               string   `json:"provider,omitempty"`
	OAuthProvider          string   `json:"oauth_provider,omitempty"`
	AuthKind               string   `json:"auth_kind,omitempty"`
	AccountID              string   `json:"account_id,omitempty"`
	UID                    string   `json:"uid,omitempty"`
	Name                   string   `json:"name,omitempty"`
	DisplayName            string   `json:"display_name,omitempty"`
	Label                  string   `json:"label,omitempty"`
	Email                  string   `json:"email,omitempty"`
	Origin                 string   `json:"origin,omitempty"`
	MachineID              string   `json:"machine_id,omitempty"`
	Token                  string   `json:"token,omitempty"`
	AccessToken            string   `json:"access_token,omitempty"`
	RefreshToken           string   `json:"refresh_token,omitempty"`
	ExpiresAt              string   `json:"expires_at,omitempty"`
	LastRefresh            string   `json:"last_refresh,omitempty"`
	UpdatedAt              string   `json:"updated_at,omitempty"`
	RefreshIntervalSeconds int      `json:"refresh_interval_seconds,omitempty"`
	KeySource              string   `json:"key_source,omitempty"`
	OrganizationID         string   `json:"organization_id,omitempty"`
	TeamID                 string   `json:"team_id,omitempty"`
	IsBiz                  bool     `json:"is_biz,omitempty"`
	PlanName               string   `json:"plan_name,omitempty"`
	Disabled               bool     `json:"disabled,omitempty"`
	ProxyURL               string   `json:"proxy_url,omitempty"`
	Priority               int      `json:"priority,omitempty"`
	ExcludedModels         []string `json:"excluded_models,omitempty"`
}

// ResolvedCredential is the normalized runtime credential used for upstream API calls.
type ResolvedCredential struct {
	Provider       string
	Site           SiteProfile
	Origin         string
	AccountID      string
	UID            string
	Label          string
	Email          string
	Token          string
	RefreshToken   string
	MachineID      string
	ExpiresAt      time.Time
	OrganizationID string
	TeamID         string
	IsBiz          bool
	PlanName       string
}

func (c ResolvedCredential) cacheKey() string {
	h := sha256.Sum256([]byte(c.Provider + "|" + c.Origin + "|" + c.UID + "|" + c.Token))
	return hex.EncodeToString(h[:12])
}

func (c ResolvedCredential) accountKey() string {
	return firstNonEmpty(c.AccountID, c.Provider+"-"+c.UID, c.UID)
}

type loginSession struct {
	State      string
	Site       SiteProfile
	Verifier   string
	MachineID  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

type spentRefresh struct {
	Result    pluginapi.AuthRefreshResponse
	CreatedAt time.Time
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func generatePKCE() (verifier, challenge string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	verifier = base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge
}

func desktopHeaders(token string) http.Header {
	arch := "x64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	platform := runtime.GOOS
	if platform == "darwin" {
		platform = "darwin"
	}
	h := http.Header{
		"Accept":                     {"application/json"},
		"Content-Type":               {"application/json"},
		"User-Agent":                 {UserAgentApp},
		"X-Request-Id":               {randomUUID()},
		"X-Qwenwork-Version":         {ClientVersion},
		"X-Qwenwork-Release-Version": {ReleaseVersion},
		"X-Qwenwork-Build":           {ClientBuild},
		"X-Qwenwork-Channel":         {"stable"},
		"X-Qwenwork-Platform":        {platform},
		"X-Qwenwork-Arch":            {arch},
	}
	if strings.TrimSpace(token) != "" {
		h.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	return h
}

func resolveSiteFromDoc(doc CredentialFile, fallbackProvider string) SiteProfile {
	for _, cand := range []string{doc.Type, doc.Provider, doc.OAuthProvider, fallbackProvider} {
		if site, ok := SiteForProvider(cand); ok {
			return site
		}
	}
	if site, ok := SiteForOrigin(doc.Origin); ok {
		return site
	}
	return SiteCN
}

func (s *Service) resolveCredential(storageJSON []byte, authProvider string) (ResolvedCredential, error) {
	var doc CredentialFile
	if len(storageJSON) == 0 || json.Unmarshal(storageJSON, &doc) != nil {
		return ResolvedCredential{}, fault("invalid_auth", "cpa-qwenwork: malformed credential JSON", http.StatusUnauthorized)
	}
	site := resolveSiteFromDoc(doc, authProvider)
	tok := firstNonEmpty(doc.Token, doc.AccessToken)
	if tok == "" {
		return ResolvedCredential{}, fault("invalid_auth", "cpa-qwenwork: credential missing access token", http.StatusUnauthorized)
	}
	origin := firstNonEmpty(doc.Origin, site.Origin)
	validOrigin, err := s.policy.ValidateHTTPSBase(s.ctx, origin)
	if err != nil {
		return ResolvedCredential{}, err
	}
	var exp time.Time
	if doc.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, doc.ExpiresAt); err == nil {
			exp = t
		} else if t, err := time.Parse(time.RFC3339, doc.ExpiresAt); err == nil {
			exp = t
		}
	}
	uid := firstNonEmpty(doc.UID, strings.TrimPrefix(doc.AccountID, site.ProviderID+"-"))
	label := firstNonEmpty(doc.Label, doc.DisplayName, doc.Name, doc.Email, uid)
	accountID := firstNonEmpty(doc.AccountID, site.ProviderID+"-"+uid)

	return ResolvedCredential{
		Provider:       site.ProviderID,
		Site:           site,
		Origin:         validOrigin,
		AccountID:      accountID,
		UID:            uid,
		Label:          label,
		Email:          doc.Email,
		Token:          tok,
		RefreshToken:   strings.TrimSpace(doc.RefreshToken),
		MachineID:      firstNonEmpty(doc.MachineID, randomUUID()),
		ExpiresAt:      exp,
		OrganizationID: doc.OrganizationID,
		TeamID:         doc.TeamID,
		IsBiz:          doc.IsBiz,
		PlanName:       doc.PlanName,
	}, nil
}

func (s *Service) startLogin(req pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	site, ok := SiteForProvider(firstNonEmpty(req.Provider, ProviderCN))
	if !ok {
		site = SiteCN
	}
	state := randomUUID()
	machineID := randomUUID()
	verifier, challenge := generatePKCE()
	now := s.now()

	sess := &loginSession{
		State:     state,
		Site:      site,
		Verifier:  verifier,
		MachineID: machineID,
		CreatedAt: now,
		ExpiresAt: now.Add(loginSessionTTL),
	}
	s.mu.Lock()
	for k, v := range s.logins {
		if now.After(v.ExpiresAt) {
			delete(s.logins, k)
		}
	}
	s.logins[state] = sess
	s.mu.Unlock()

	q := url.Values{}
	q.Set("challenge", challenge)
	q.Set("challenge_method", "S256")
	q.Set("client_id", site.DeviceClientID)
	q.Set("machine_id", machineID)
	q.Set("nonce", state)
	q.Set("redirect_uri", site.DeviceRedirect)

	return pluginapi.AuthLoginStartResponse{
		Provider:  site.ProviderID,
		State:     state,
		URL:       site.Origin + deviceSelectPath + "?" + q.Encode(),
		ExpiresAt: sess.ExpiresAt,
	}, nil
}

type tokenPollPayload struct {
	Token        string `json:"token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	ExpiresAt    any    `json:"expires_at"`
	Data         *struct {
		Token        string `json:"token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		ExpiresAt    any    `json:"expires_at"`
	} `json:"data"`
}

func extractTokenTuple(raw []byte, now time.Time) (tok, refresh string, exp time.Time) {
	var p tokenPollPayload
	if json.Unmarshal(raw, &p) != nil {
		return "", "", time.Time{}
	}
	tok = firstNonEmpty(p.Token, p.AccessToken)
	refresh = strings.TrimSpace(p.RefreshToken)
	expiresIn := p.ExpiresIn
	expRaw := p.ExpiresAt
	if p.Data != nil {
		tok = firstNonEmpty(tok, p.Data.Token, p.Data.AccessToken)
		refresh = firstNonEmpty(refresh, p.Data.RefreshToken)
		if expiresIn == 0 {
			expiresIn = p.Data.ExpiresIn
		}
		if expRaw == nil {
			expRaw = p.Data.ExpiresAt
		}
	}
	if expiresIn > 0 {
		exp = now.Add(time.Duration(expiresIn) * time.Second).UTC()
	} else if expRaw != nil {
		exp = parseFlexibleTime(expRaw)
	}
	if exp.IsZero() {
		exp = now.Add(7 * 24 * time.Hour).UTC()
	}
	return tok, refresh, exp
}

func parseFlexibleTime(v any) time.Time {
	switch tv := v.(type) {
	case string:
		tv = strings.TrimSpace(tv)
		if t, err := time.Parse(time.RFC3339Nano, tv); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, tv); err == nil {
			return t.UTC()
		}
	case float64:
		n := int64(tv)
		if n > 1e12 {
			return time.UnixMilli(n).UTC()
		}
		if n > 1e9 {
			return time.Unix(n, 0).UTC()
		}
	}
	return time.Time{}
}

func (s *Service) pollLogin(req pluginapi.AuthLoginPollRequest, callbackID string) (pluginapi.AuthLoginPollResponse, error) {
	state := strings.TrimSpace(req.State)
	s.mu.Lock()
	sess, ok := s.logins[state]
	s.mu.Unlock()
	if !ok {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: "login session not found or expired"}, nil
	}
	now := s.now()
	if now.After(sess.ExpiresAt) {
		s.mu.Lock()
		delete(s.logins, state)
		s.mu.Unlock()
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: "login session expired"}, nil
	}

	q := url.Values{}
	q.Set("nonce", sess.State)
	q.Set("verifier", sess.Verifier)
	q.Set("challenge_method", "S256")
	pollURL := sess.Site.Origin + deviceTokenPollPath + "?" + q.Encode()

	resp, err := s.doHTTP(callbackID, http.MethodGet, pollURL, desktopHeaders(""), nil)
	if err != nil {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusAccepted {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusError,
			Message: fmt.Sprintf("device token poll returned HTTP %d", resp.StatusCode),
		}, nil
	}

	tok, refresh, exp := extractTokenTuple(resp.Body, now)
	if tok == "" {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}

	// Fetch account identity from account-context
	ctxData := s.fetchAccountContext(callbackID, sess.Site.Origin, tok)
	uid := firstNonEmpty(ctxData.UserID, randomUUID())
	label := firstNonEmpty(ctxData.Name, ctxData.Email, uid)

	doc := CredentialFile{
		Type:                   sess.Site.ProviderID,
		Provider:               sess.Site.ProviderID,
		OAuthProvider:          sess.Site.ProviderID,
		AuthKind:               "oauth",
		AccountID:              sess.Site.ProviderID + "-" + uid,
		UID:                    uid,
		Name:                   label,
		DisplayName:            label,
		Label:                  label,
		Email:                  ctxData.Email,
		Origin:                 sess.Site.Origin,
		MachineID:              sess.MachineID,
		Token:                  tok,
		RefreshToken:           refresh,
		ExpiresAt:              exp.Format(time.RFC3339),
		LastRefresh:            now.UTC().Format(time.RFC3339),
		UpdatedAt:              now.UTC().Format(time.RFC3339),
		RefreshIntervalSeconds: RefreshLeadSeconds,
		KeySource:              "oauth",
		OrganizationID:         ctxData.OrgID,
		TeamID:                 ctxData.TeamID,
		IsBiz:                  ctxData.IsBiz,
		PlanName:               ctxData.PlanName,
	}
	storageBytes, _ := json.MarshalIndent(doc, "", "  ")

	s.mu.Lock()
	delete(s.logins, state)
	s.mu.Unlock()

	fileName := fmt.Sprintf("%s-%s.json", sess.Site.ProviderID, uid)
	return pluginapi.AuthLoginPollResponse{
		Status: pluginapi.AuthLoginStatusSuccess,
		Auth: pluginapi.AuthData{
			Provider:         sess.Site.ProviderID,
			ID:               fileName,
			FileName:         fileName,
			Label:            label,
			StorageJSON:      storageBytes,
			NextRefreshAfter: exp.Add(-time.Duration(RefreshLeadSeconds) * time.Second),
		},
	}, nil
}

type parsedAccountContext struct {
	UserID   string
	Name     string
	Email    string
	IsBiz    bool
	OrgID    string
	TeamID   string
	PlanName string
}

func (s *Service) fetchAccountContext(callbackID, origin, token string) parsedAccountContext {
	var out parsedAccountContext
	resp, err := s.doHTTP(callbackID, http.MethodGet, origin+accountContextPath, desktopHeaders(token), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		return out
	}
	var raw struct {
		Data struct {
			User struct {
				ID           string `json:"id"`
				Name         string `json:"name"`
				Username     string `json:"username"`
				Email        string `json:"email"`
				IsBiz        bool   `json:"is_biz"`
				Organization *struct {
					ID     string `json:"id"`
					TeamID string `json:"team_id"`
				} `json:"organization"`
			} `json:"user"`
			Plan struct {
				Name string `json:"name"`
			} `json:"plan"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &raw) != nil {
		return out
	}
	out.UserID = strings.TrimSpace(raw.Data.User.ID)
	out.Name = firstNonEmpty(raw.Data.User.Name, raw.Data.User.Username)
	out.Email = strings.TrimSpace(raw.Data.User.Email)
	out.IsBiz = raw.Data.User.IsBiz
	out.PlanName = strings.TrimSpace(raw.Data.Plan.Name)
	if raw.Data.User.Organization != nil {
		out.OrgID = strings.TrimSpace(raw.Data.User.Organization.ID)
		out.TeamID = strings.TrimSpace(raw.Data.User.Organization.TeamID)
	}
	return out
}

func (s *Service) parseAuth(req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	var doc CredentialFile
	if len(req.RawJSON) == 0 || json.Unmarshal(req.RawJSON, &doc) != nil {
		return pluginapi.AuthParseResponse{Handled: false}, nil
	}
	if _, ok := SiteForProvider(firstNonEmpty(doc.Type, doc.Provider, doc.OAuthProvider, req.Provider)); !ok {
		if _, ok := SiteForOrigin(doc.Origin); !ok {
			return pluginapi.AuthParseResponse{Handled: false}, nil
		}
	}
	cred, err := s.resolveCredential(req.RawJSON, req.Provider)
	if err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	nextRefresh := time.Time{}
	if !cred.ExpiresAt.IsZero() {
		nextRefresh = cred.ExpiresAt.Add(-time.Duration(RefreshLeadSeconds) * time.Second)
	}
	fileName := firstNonEmpty(req.FileName, fmt.Sprintf("%s-%s.json", cred.Provider, cred.UID))
	return pluginapi.AuthParseResponse{
		Handled: true,
		Auth: pluginapi.AuthData{
			Provider:         cred.Provider,
			ID:               fileName,
			FileName:         fileName,
			Label:            cred.Label,
			Disabled:         doc.Disabled,
			ProxyURL:         doc.ProxyURL,
			StorageJSON:      req.RawJSON,
			NextRefreshAfter: nextRefresh,
		},
	}, nil
}

func (s *Service) refreshAuth(req pluginapi.AuthRefreshRequest, callbackID string) (pluginapi.AuthRefreshResponse, error) {
	var doc CredentialFile
	if len(req.StorageJSON) == 0 || json.Unmarshal(req.StorageJSON, &doc) != nil {
		return pluginapi.AuthRefreshResponse{}, fault("invalid_auth", "cpa-qwenwork: invalid credential JSON", http.StatusBadRequest)
	}
	cred, err := s.resolveCredential(req.StorageJSON, req.AuthProvider)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	if cred.RefreshToken == "" {
		return pluginapi.AuthRefreshResponse{}, fault("refresh_failed", "cpa-qwenwork: credential has no refresh_token", http.StatusUnauthorized)
	}

	// Serialize refreshes to prevent concurrent calls from consuming a one-time refresh_token twice.
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	now := s.now()
	rtKey := cred.Provider + ":" + cred.RefreshToken
	s.mu.Lock()
	for k, v := range s.spent {
		if now.Sub(v.CreatedAt) > spentRefreshTTL {
			delete(s.spent, k)
		}
	}
	if prev, ok := s.spent[rtKey]; ok {
		s.mu.Unlock()
		return prev.Result, nil
	}
	s.mu.Unlock()

	payload := map[string]any{
		"refresh_token": cred.RefreshToken,
		"client_id":     cred.Site.DeviceClientID,
		"machine_id":    cred.MachineID,
	}
	if !cred.IsBiz && cred.Site.DeviceRedirect != "" {
		payload["redirect_uri"] = cred.Site.DeviceRedirect
	}
	rawBody, _ := json.Marshal(payload)

	// Send ONLY refresh_token payload without stale Authorization header.
	resp, err := s.doHTTP(callbackID, http.MethodPost, cred.Origin+deviceTokenRefreshPath, desktopHeaders(""), rawBody)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pluginapi.AuthRefreshResponse{}, fault("refresh_failed", fmt.Sprintf("cpa-qwenwork: refresh returned HTTP %d", resp.StatusCode), resp.StatusCode)
	}

	newTok, newRefresh, newExp := extractTokenTuple(resp.Body, now)
	if newTok == "" {
		return pluginapi.AuthRefreshResponse{}, fault("refresh_failed", "cpa-qwenwork: refresh response missing access token", http.StatusBadGateway)
	}
	doc.Token = newTok
	doc.AccessToken = ""
	if newRefresh != "" {
		doc.RefreshToken = newRefresh
	}
	doc.ExpiresAt = newExp.Format(time.RFC3339)
	doc.LastRefresh = now.UTC().Format(time.RFC3339)
	doc.UpdatedAt = now.UTC().Format(time.RFC3339)
	doc.RefreshIntervalSeconds = RefreshLeadSeconds

	updatedBytes, _ := json.MarshalIndent(doc, "", "  ")
	fileName := firstNonEmpty(fmt.Sprintf("%s-%s.json", cred.Provider, cred.UID))
	nextRefresh := newExp.Add(-time.Duration(RefreshLeadSeconds) * time.Second)
	result := pluginapi.AuthRefreshResponse{
		Auth: pluginapi.AuthData{
			Provider:         cred.Provider,
			ID:               fileName,
			FileName:         fileName,
			Label:            cred.Label,
			Disabled:         doc.Disabled,
			ProxyURL:         doc.ProxyURL,
			StorageJSON:      updatedBytes,
			NextRefreshAfter: nextRefresh,
		},
		NextRefreshAfter: nextRefresh,
	}

	s.mu.Lock()
	s.spent[rtKey] = spentRefresh{Result: result, CreatedAt: now}
	delete(s.sessions, cred.cacheKey())
	s.mu.Unlock()

	return result, nil
}

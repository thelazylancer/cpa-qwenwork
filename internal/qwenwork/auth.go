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
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	deviceSelectPath       = "/device/selectAccounts"
	deviceTokenPollPath    = "/api/v1/deviceToken/poll"
	deviceTokenRefreshPath = "/api/v1/deviceToken/refresh"
	patExchangePath        = "/api/v1/jobToken/exchange"
	authIdentitiesPath     = "/api/v1/adapter/auth/identities"
	authSwitchPath         = "/api/v1/adapter/auth/switch"
	pingPath               = "/algo/api/v1/ping"
	accountContextPath     = "/api/v1/adapter/user/account-context?include=user,plan,quota"
	loginSessionTTL        = 10 * time.Minute
	spentRefreshTTL        = 3 * time.Minute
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
	h := sha256.Sum256([]byte(c.Provider + "|" + c.Origin + "|" + c.UID + "|" + c.OrganizationID + "|" + c.TeamID + "|" + c.Token))
	return hex.EncodeToString(h[:12])
}

func (c ResolvedCredential) accountKey() string {
	return firstNonEmpty(c.AccountID, c.Provider+"-"+c.UID, c.UID)
}

type loginSession struct {
	State             string
	Site              SiteProfile
	Verifier          string
	MachineID         string
	CreatedAt         time.Time
	ExpiresAt         time.Time
	Transient5xxCount int
	RetryAfter        time.Time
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

func desktopPlatformNameFor(goos string) string {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "darwin":
		return "darwin"
	case "windows", "linux", "android":
		return "win32"
	default:
		return "win32"
	}
}

func desktopArchNameFor(goos, goarch string) string {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "linux", "android":
		return "x64"
	}
	switch strings.ToLower(strings.TrimSpace(goarch)) {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	case "arm64":
		return "arm64"
	default:
		return "x64"
	}
}

func desktopHeadersForSite(site SiteProfile, token string) http.Header {
	if site.ClientVersion == "" {
		site = SiteCN
	}
	platform := firstNonEmpty(site.ClientPlatform, ClientPlatform)
	arch := firstNonEmpty(site.ClientArch, ClientArch)
	h := make(http.Header)
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", firstNonEmpty(site.UserAgentApp, UserAgentApp))
	h.Set("X-Request-Id", randomUUID())
	h.Set("X-QwenWork-Version", firstNonEmpty(site.ClientVersion, ClientVersion))
	h.Set("X-QwenWork-Release-Version", firstNonEmpty(site.ReleaseVersion, ReleaseVersion))
	h.Set("X-QwenWork-Build", firstNonEmpty(site.ClientBuild, ClientBuild))
	h.Set("X-QwenWork-Channel", "stable")
	h.Set("X-QwenWork-Platform", platform)
	h.Set("X-QwenWork-Arch", arch)
	h.Set("X-QwenWork-App-Mode", "standard")
	if strings.TrimSpace(token) != "" {
		h.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	return h
}

func accountContextHeadersForSite(site SiteProfile, token string) http.Header {
	if site.ClientVersion == "" {
		site = SiteCN
	}
	h := desktopHeadersForSite(site, token)
	h.Set("X-QwenWork-Language", firstNonEmpty(site.Language, "zh-CN"))
	return h
}

func desktopHeaders(token string) http.Header {
	return desktopHeadersForSite(SiteCN, token)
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

	if !sess.RetryAfter.IsZero() && now.Before(sess.RetryAfter) {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}

	q := url.Values{}
	q.Set("nonce", sess.State)
	q.Set("verifier", sess.Verifier)
	q.Set("challenge_method", "S256")
	pollURL := sess.Site.Origin + deviceTokenPollPath + "?" + q.Encode()

	resp, err := s.doHTTP(callbackID, http.MethodGet, pollURL, desktopHeadersForSite(sess.Site, ""), nil)
	if err != nil {
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	flowState := strings.ToLower(strings.TrimSpace(resp.Headers.Get("X-Device-Flow-State")))
	flowReason := strings.TrimSpace(resp.Headers.Get("X-Device-Flow-Failure-Reason"))
	if flowState == "failed" || flowState == "expired" || flowState == "denied" {
		s.mu.Lock()
		delete(s.logins, state)
		s.mu.Unlock()
		msg := "device authorization " + flowState
		if flowReason != "" {
			msg += ": " + flowReason
		}
		return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusError, Message: msg}, nil
	}
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		s.mu.Lock()
		cur, exists := s.logins[state]
		var count int
		if exists {
			cur.Transient5xxCount++
			count = cur.Transient5xxCount
			if secs := parseRetryAfterSeconds(resp.Headers); secs > 0 {
				cur.RetryAfter = now.Add(time.Duration(min(secs, 60)) * time.Second)
			}
			if count > 3 {
				delete(s.logins, state)
			}
		}
		s.mu.Unlock()
		if exists && count <= 3 {
			return pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
		}
		return pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusError,
			Message: fmt.Sprintf("device token poll returned HTTP %d", resp.StatusCode),
		}, nil
	}
	s.mu.Lock()
	if cur, exists := s.logins[state]; exists {
		cur.Transient5xxCount = 0
		cur.RetryAfter = time.Time{}
	}
	s.mu.Unlock()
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
	site, ok := SiteForOrigin(origin)
	if !ok {
		site = SiteCN
	}
	resp, err := s.doHTTP(callbackID, http.MethodGet, origin+accountContextPath, accountContextHeadersForSite(site, token), nil)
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
				PID               string `json:"pid"`
				Name              string `json:"name"`
				IsPersonalVersion *bool  `json:"is_personal_version"`
			} `json:"plan"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &raw) != nil {
		return out
	}
	out.UserID = strings.TrimSpace(raw.Data.User.ID)
	out.Name = firstNonEmpty(raw.Data.User.Name, raw.Data.User.Username)
	out.Email = strings.TrimSpace(raw.Data.User.Email)
	out.IsBiz = raw.Data.User.IsBiz ||
		(raw.Data.Plan.IsPersonalVersion != nil && !*raw.Data.Plan.IsPersonalVersion) ||
		strings.EqualFold(strings.TrimSpace(raw.Data.Plan.PID), "qwen-office-enterprise")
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
	resp, err := s.doHTTP(callbackID, http.MethodPost, cred.Origin+deviceTokenRefreshPath, desktopHeadersForSite(cred.Site, ""), rawBody)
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
	s.mu.Unlock()
	s.invalidateAccountCaches(cred)

	return result, nil
}

// IdentityItem represents a selectable personal or enterprise organization identity.
type IdentityItem struct {
	Target        string `json:"target"` // "c" | "biz"
	UserID        string `json:"user_id"`
	Username      string `json:"username"`
	OrgID         string `json:"org_id,omitempty"`
	OrgName       string `json:"org_name,omitempty"`
	TeamID        string `json:"team_id,omitempty"`
	TeamName      string `json:"team_name,omitempty"`
	Role          string `json:"role,omitempty"`
	Status        string `json:"status,omitempty"`
	HasActivePlan bool   `json:"has_active_plan"`
	Current       bool   `json:"current"`
}

func decodeJWTClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	return claims
}

func (s *Service) exchangePersonalAccessToken(callbackID, provider, pat string) (CredentialFile, string, error) {
	pat = strings.TrimSpace(pat)
	if pat == "" {
		return CredentialFile{}, "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: personal_token is required", http.StatusBadRequest)
	}
	site, ok := SiteForProvider(firstNonEmpty(provider, ProviderIntl))
	if !ok {
		site = SiteIntl
	}
	payload, _ := json.Marshal(map[string]string{"personal_token": pat})
	resp, err := s.doHTTP(callbackID, http.MethodPost, site.Origin+patExchangePath, desktopHeadersForSite(site, ""), payload)
	if err != nil {
		return CredentialFile{}, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CredentialFile{}, "", fault("invalid_auth", fmt.Sprintf("cpa-qwenwork: PAT exchange rejected (HTTP %d)", resp.StatusCode), resp.StatusCode)
	}
	now := s.now()
	tok, refresh, exp := extractTokenTuple(resp.Body, now)
	if tok == "" {
		return CredentialFile{}, "", fault("upstream_error", "cpa-qwenwork: PAT response missing token", http.StatusBadGateway)
	}
	claims := decodeJWTClaims(tok)
	ctxData := s.fetchAccountContext(callbackID, site.Origin, tok)
	uid := firstNonEmpty(ctxData.UserID, asString(claims["user_id"]), asString(claims["sub"]), randomUUID())
	label := firstNonEmpty(ctxData.Name, asString(claims["username"]), ctxData.Email, asString(claims["email"]), uid)
	orgID := firstNonEmpty(ctxData.OrgID, asString(claims["biz_org_id"]), asString(claims["org_id"]))
	teamID := firstNonEmpty(ctxData.TeamID, asString(claims["team_id"]))
	isBiz := ctxData.IsBiz || (orgID != "" && teamID != "")

	doc := CredentialFile{
		Type:                   site.ProviderID,
		Provider:               site.ProviderID,
		OAuthProvider:          site.ProviderID,
		AuthKind:               "oauth",
		AccountID:              site.ProviderID + "-" + uid,
		UID:                    uid,
		Name:                   label,
		DisplayName:            label,
		Label:                  label,
		Email:                  firstNonEmpty(ctxData.Email, asString(claims["email"])),
		Origin:                 site.Origin,
		MachineID:              randomUUID(),
		Token:                  tok,
		RefreshToken:           refresh,
		ExpiresAt:              exp.Format(time.RFC3339),
		LastRefresh:            now.UTC().Format(time.RFC3339),
		UpdatedAt:              now.UTC().Format(time.RFC3339),
		RefreshIntervalSeconds: RefreshLeadSeconds,
		KeySource:              "pat",
		OrganizationID:         orgID,
		TeamID:                 teamID,
		IsBiz:                  isBiz,
		PlanName:               ctxData.PlanName,
	}
	fileName := fmt.Sprintf("%s-%s.json", site.ProviderID, uid)
	return doc, fileName, nil
}

func (s *Service) fetchAuthIdentities(callbackID string, cred ResolvedCredential) ([]IdentityItem, error) {
	resp, err := s.doHTTP(callbackID, http.MethodGet, cred.Origin+authIdentitiesPath, desktopHeadersForSite(cred.Site, cred.Token), nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fault("upstream_error", fmt.Sprintf("cpa-qwenwork: auth/identities returned HTTP %d", resp.StatusCode), resp.StatusCode)
	}
	var raw map[string]any
	if json.Unmarshal(resp.Body, &raw) != nil || raw == nil {
		return nil, fault("upstream_error", "cpa-qwenwork: malformed identities response", http.StatusBadGateway)
	}
	data := raw
	if d, ok := raw["data"].(map[string]any); ok && d != nil {
		data = d
	}

	out := []IdentityItem{}
	if personal, ok := data["c_site_user"].(map[string]any); ok && personal != nil {
		uid := firstNonEmpty(asString(personal["user_id"]), asString(personal["id"]), cred.UID)
		hasPlan, _ := personal["has_active_plan"].(bool)
		out = append(out, IdentityItem{
			Target:        "c",
			UserID:        uid,
			Username:      firstNonEmpty(asString(personal["username"]), asString(personal["name"]), uid),
			Status:        "active",
			HasActivePlan: hasPlan,
			Current:       !cred.IsBiz,
		})
	}
	if list, ok := data["identities"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok || m == nil {
				continue
			}
			uid := firstNonEmpty(asString(m["user_id"]), asString(m["userId"]))
			orgID := firstNonEmpty(asString(m["org_id"]), asString(m["orgId"]))
			teamID := firstNonEmpty(asString(m["team_id"]), asString(m["teamId"]))
			orgType := strings.ToLower(firstNonEmpty(asString(m["org_type"]), asString(m["orgType"])))
			target := "biz"
			if asString(m["target"]) == "c" || orgType == "personal" || (orgID == "" && teamID == "") {
				target = "c"
			}
			if target == "c" && len(out) > 0 && out[0].Target == "c" {
				continue
			}
			if target == "biz" && (orgID == "" || teamID == "") {
				continue
			}
			current := false
			if target == "c" {
				current = !cred.IsBiz
			} else {
				current = cred.IsBiz && (cred.TeamID == teamID || (cred.TeamID == "" && cred.OrganizationID == orgID))
			}
			hasPlan, _ := m["has_active_plan"].(bool)
			out = append(out, IdentityItem{
				Target:        target,
				UserID:        uid,
				Username:      firstNonEmpty(asString(m["username"]), asString(m["name"]), uid),
				OrgID:         orgID,
				OrgName:       firstNonEmpty(asString(m["org_name"]), asString(m["orgName"])),
				TeamID:        teamID,
				TeamName:      firstNonEmpty(asString(m["team_name"]), asString(m["teamName"])),
				Role:          asString(m["role"]),
				Status:        firstNonEmpty(asString(m["status"]), "active"),
				HasActivePlan: hasPlan,
				Current:       current,
			})
		}
	}
	return out, nil
}

func (s *Service) switchAuthIdentity(callbackID, authIndex, target, orgID, teamID string) (CredentialFile, error) {
	rec, err := s.hostGetAuth(authIndex)
	if err != nil {
		return CredentialFile{}, err
	}
	var doc CredentialFile
	if len(rec.JSON) == 0 || json.Unmarshal(rec.JSON, &doc) != nil {
		return CredentialFile{}, fault("invalid_auth", "cpa-qwenwork: malformed stored credential JSON", http.StatusBadRequest)
	}
	cred, err := s.resolveCredential(rec.JSON, "")
	if err != nil {
		return CredentialFile{}, err
	}
	target = strings.ToLower(strings.TrimSpace(target))
	if target != "c" && target != "biz" {
		return CredentialFile{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: target must be 'c' or 'biz'", http.StatusBadRequest)
	}
	reqBody := map[string]any{"target": target}
	if target == "biz" {
		if strings.TrimSpace(orgID) == "" || strings.TrimSpace(teamID) == "" {
			return CredentialFile{}, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: org_id and team_id are required for biz identity", http.StatusBadRequest)
		}
		reqBody["org_id"] = strings.TrimSpace(orgID)
		reqBody["team_id"] = strings.TrimSpace(teamID)
	}
	rawReq, _ := json.Marshal(reqBody)
	resp, err := s.doHTTP(callbackID, http.MethodPost, cred.Origin+authSwitchPath, desktopHeadersForSite(cred.Site, cred.Token), rawReq)
	if err != nil {
		return CredentialFile{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CredentialFile{}, fault("upstream_error", fmt.Sprintf("cpa-qwenwork: auth/switch returned HTTP %d", resp.StatusCode), resp.StatusCode)
	}
	now := s.now()
	newTok, newRefresh, newExp := extractTokenTuple(resp.Body, now)
	if newTok == "" {
		return CredentialFile{}, fault("upstream_error", "cpa-qwenwork: auth/switch response missing token", http.StatusBadGateway)
	}
	ctxData := s.fetchAccountContext(callbackID, cred.Origin, newTok)
	doc.Token = newTok
	doc.AccessToken = ""
	if newRefresh != "" {
		doc.RefreshToken = newRefresh
	}
	doc.ExpiresAt = newExp.Format(time.RFC3339)
	doc.LastRefresh = now.UTC().Format(time.RFC3339)
	doc.UpdatedAt = now.UTC().Format(time.RFC3339)
	doc.IsBiz = target == "biz"
	if target == "c" {
		doc.OrganizationID = ""
		doc.TeamID = ""
	} else {
		doc.OrganizationID = firstNonEmpty(ctxData.OrgID, strings.TrimSpace(orgID))
		doc.TeamID = firstNonEmpty(ctxData.TeamID, strings.TrimSpace(teamID))
	}
	if ctxData.PlanName != "" {
		doc.PlanName = ctxData.PlanName
	}
	updated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return CredentialFile{}, err
	}
	if err := s.hostSaveAuth(rec.Name, updated); err != nil {
		return CredentialFile{}, err
	}
	s.invalidateAccountCaches(cred)
	return doc, nil
}

func (s *Service) pingAccount(callbackID, authIndex string) (latencyMs int64, status int, detail string, err error) {
	rec, err := s.hostGetAuth(authIndex)
	if err != nil {
		return 0, 0, "", err
	}
	cred, err := s.resolveCredential(rec.JSON, "")
	if err != nil {
		return 0, 0, "", err
	}
	start := time.Now()
	resp, err := s.doHTTP(callbackID, http.MethodGet, cred.Origin+pingPath, desktopHeadersForSite(cred.Site, cred.Token), nil)
	latencyMs = time.Since(start).Milliseconds()
	if err != nil {
		return latencyMs, 0, err.Error(), err
	}
	detail = truncateMsg(string(resp.Body), 120)
	if detail == "" {
		detail = http.StatusText(resp.StatusCode)
	}
	return latencyMs, resp.StatusCode, detail, nil
}

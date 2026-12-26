package qwenwork

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

type hostAuthListEntry struct {
	ID            string `json:"id,omitempty"`
	AuthIndex     string `json:"auth_index,omitempty"`
	Name          string `json:"name"`
	Type          string `json:"type,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Label         string `json:"label,omitempty"`
	Status        string `json:"status,omitempty"`
	StatusMessage string `json:"status_message,omitempty"`
	Disabled      bool   `json:"disabled,omitempty"`
	Unavailable   bool   `json:"unavailable,omitempty"`
}

type hostAuthGetResult struct {
	AuthIndex string          `json:"auth_index"`
	Name      string          `json:"name"`
	Path      string          `json:"path"`
	JSON      json.RawMessage `json:"json"`
}

// PoolAccountView is the unified per-account view rendered in the CPAMP multi-account pool table.
type PoolAccountView struct {
	AuthIndex      string         `json:"auth_index"`
	FileName       string         `json:"file_name"`
	AccountKey     string         `json:"account_key"`
	Provider       string         `json:"provider"`
	Region         string         `json:"region"`
	Label          string         `json:"label"`
	Email          string         `json:"email,omitempty"`
	PlanName       string         `json:"plan_name"`
	Disabled       bool           `json:"disabled"`
	Status         string         `json:"status"`
	Priority       int            `json:"priority"`
	ProxyURL       string         `json:"proxy_url,omitempty"`
	ExpiresAt      string         `json:"expires_at,omitempty"`
	HasDaily       bool           `json:"has_daily"`
	DailyBalance   float64        `json:"daily_balance"`
	DailyResetAt   string         `json:"daily_reset_at,omitempty"`
	MonthlyBalance float64        `json:"monthly_balance"`
	LongtermBal    float64        `json:"longterm_balance"`
	RemainingTotal float64        `json:"remaining_total"`
	WalletAgeSec   int64          `json:"wallet_age_sec"`
	Requests       int64          `json:"requests"`
	Successes      int64          `json:"successes"`
	Failures       int64          `json:"failures"`
	LastModel      string         `json:"last_model,omitempty"`
	LastStatus     string         `json:"last_status,omitempty"`
	LastUsedAt     string         `json:"last_used_at,omitempty"`
	Policy         *AccountPolicy `json:"policy,omitempty"`
}

func isQwenWorkProvider(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	return p == ProviderCN || p == ProviderIntl
}

func (s *Service) hostListQwenWorkAuths() ([]hostAuthListEntry, error) {
	if s.RPC == nil {
		return nil, fault("host_unavailable", "cpa-qwenwork: host RPC unavailable", http.StatusServiceUnavailable)
	}
	raw, err := s.RPC(pluginabi.MethodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Files []hostAuthListEntry `json:"files"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fault("upstream_error", "cpa-qwenwork: malformed host.auth.list payload", http.StatusBadGateway)
	}
	out := make([]hostAuthListEntry, 0, len(parsed.Files))
	for _, f := range parsed.Files {
		if isQwenWorkProvider(f.Provider) || isQwenWorkProvider(f.Type) {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *Service) hostGetAuth(authIndex string) (hostAuthGetResult, error) {
	var out hostAuthGetResult
	if s.RPC == nil {
		return out, fault("host_unavailable", "cpa-qwenwork: host RPC unavailable", http.StatusServiceUnavailable)
	}
	raw, err := s.RPC(pluginabi.MethodHostAuthGet, map[string]any{"auth_index": authIndex})
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fault("upstream_error", "cpa-qwenwork: malformed host.auth.get payload", http.StatusBadGateway)
	}
	return out, nil
}

func (s *Service) hostSaveAuth(fileName string, rawJSON []byte) error {
	if s.RPC == nil {
		return fault("host_unavailable", "cpa-qwenwork: host RPC unavailable", http.StatusServiceUnavailable)
	}
	name := filepath.Base(strings.TrimSpace(fileName))
	if name == "" || name == "." || name == "/" {
		return fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: invalid auth filename", http.StatusBadRequest)
	}
	_, err := s.RPC(pluginabi.MethodHostAuthSave, map[string]any{
		"name": name,
		"json": json.RawMessage(rawJSON),
	})
	return err
}

func (s *Service) buildPoolAccounts() ([]PoolAccountView, error) {
	entries, err := s.hostListQwenWorkAuths()
	if err != nil {
		return nil, err
	}
	cfg := s.getConfig()
	now := s.now()

	s.mu.Lock()
	walletsCopy := make(map[string]WalletSnapshot, len(s.wallets))
	for k, v := range s.wallets {
		walletsCopy[k] = v
	}
	statsCopy := make(map[string]AccountStats, len(s.stats))
	for k, v := range s.stats {
		if v != nil {
			statsCopy[k] = *v
		}
	}
	s.mu.Unlock()

	views := make([]PoolAccountView, 0, len(entries))
	for _, e := range entries {
		var doc CredentialFile
		fileName := firstNonEmpty(e.Name, e.ID)
		if e.AuthIndex != "" {
			if rec, gErr := s.hostGetAuth(e.AuthIndex); gErr == nil && len(rec.JSON) > 0 {
				_ = json.Unmarshal(rec.JSON, &doc)
				if rec.Name != "" {
					fileName = rec.Name
				}
			}
		}
		site := resolveSiteFromDoc(doc, firstNonEmpty(e.Provider, e.Type))
		uid := firstNonEmpty(doc.UID, strings.TrimSuffix(strings.TrimPrefix(fileName, site.ProviderID+"-"), ".json"))
		acctKey := firstNonEmpty(doc.AccountID, site.ProviderID+"-"+uid)
		label := firstNonEmpty(doc.Label, doc.DisplayName, doc.Name, e.Label, doc.Email, uid)

		v := PoolAccountView{
			AuthIndex:  e.AuthIndex,
			FileName:   fileName,
			AccountKey: acctKey,
			Provider:   site.ProviderID,
			Region:     site.Label,
			Label:      label,
			Email:      doc.Email,
			PlanName:   firstNonEmpty(doc.PlanName, "Free"),
			Disabled:   e.Disabled || doc.Disabled,
			Status:     firstNonEmpty(e.Status, "active"),
			Priority:   doc.Priority,
			ProxyURL:   doc.ProxyURL,
			ExpiresAt:  doc.ExpiresAt,
		}
		if w, ok := walletsCopy[acctKey]; ok {
			v.PlanName = firstNonEmpty(w.PlanName, v.PlanName)
			v.HasDaily = w.HasDaily
			v.DailyBalance = round2(w.DailyBalance)
			if !w.DailyResetAt.IsZero() {
				v.DailyResetAt = w.DailyResetAt.In(cstZone).Format("15:04 MST")
			}
			v.MonthlyBalance = round2(w.MonthlyBalance)
			v.LongtermBal = round2(w.LongtermBal)
			v.RemainingTotal = round2(w.RemainingTotal)
			if !w.FetchedAt.IsZero() {
				v.WalletAgeSec = int64(now.Sub(w.FetchedAt).Seconds())
			}
		}
		if st, ok := statsCopy[acctKey]; ok {
			v.Requests = st.Requests
			v.Successes = st.Successes
			v.Failures = st.Failures
			v.LastModel = st.LastModel
			v.LastStatus = st.LastStatus
			v.LastUsedAt = st.LastUsedAt
		}
		if ov, ok := cfg.AccountOverrides[acctKey]; ok {
			cp := ov
			v.Policy = &cp
		}
		views = append(views, v)
	}

	sort.Slice(views, func(i, j int) bool {
		if views[i].Priority != views[j].Priority {
			return views[i].Priority > views[j].Priority
		}
		if views[i].Disabled != views[j].Disabled {
			return !views[i].Disabled
		}
		return views[i].Label < views[j].Label
	})
	return views, nil
}

// refreshAllPoolWallets queries account-context + wallets for every QwenWork account concurrently.
func (s *Service) refreshAllPoolWallets(callbackID string) (refreshed int, failed int, errs []string) {
	entries, err := s.hostListQwenWorkAuths()
	if err != nil {
		return 0, 1, []string{err.Error()}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)

	for _, e := range entries {
		if e.AuthIndex == "" {
			continue
		}
		entry := e
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			rec, gErr := s.hostGetAuth(entry.AuthIndex)
			if gErr != nil || len(rec.JSON) == 0 {
				mu.Lock()
				failed++
				errs = append(errs, fmt.Sprintf("%s: read failed", firstNonEmpty(entry.Label, entry.Name)))
				mu.Unlock()
				return
			}
			cred, rErr := s.resolveCredential(rec.JSON, firstNonEmpty(entry.Provider, entry.Type))
			if rErr != nil {
				mu.Lock()
				failed++
				errs = append(errs, fmt.Sprintf("%s: %v", firstNonEmpty(entry.Label, entry.Name), rErr))
				mu.Unlock()
				return
			}
			if _, wErr := s.fetchWalletSnapshot(callbackID, cred, true); wErr != nil {
				mu.Lock()
				failed++
				errs = append(errs, fmt.Sprintf("%s: %v", cred.Label, wErr))
				mu.Unlock()
				return
			}
			mu.Lock()
			refreshed++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return refreshed, failed, errs
}

func (s *Service) patchHostAuthFields(authIndex string, disabled *bool, priority *int, proxyURL *string) error {
	rec, err := s.hostGetAuth(authIndex)
	if err != nil {
		return err
	}
	obj := map[string]any{}
	if len(bytes.TrimSpace(rec.JSON)) > 0 {
		if err := json.Unmarshal(rec.JSON, &obj); err != nil {
			return fault("invalid_auth", "cpa-qwenwork: malformed stored credential JSON", http.StatusBadRequest)
		}
	}
	if disabled != nil {
		obj["disabled"] = *disabled
	}
	if priority != nil {
		obj["priority"] = *priority
	}
	if proxyURL != nil {
		p := strings.TrimSpace(*proxyURL)
		if p == "" {
			delete(obj, "proxy_url")
		} else {
			obj["proxy_url"] = p
		}
	}
	updated, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	return s.hostSaveAuth(rec.Name, updated)
}

type transferBundle struct {
	Version    string            `json:"version"`
	ExportedAt string            `json:"exported_at"`
	Count      int               `json:"count"`
	Accounts   []json.RawMessage `json:"accounts"`
}

func (s *Service) exportPoolBundle(authIndices []string) (transferBundle, error) {
	entries, err := s.hostListQwenWorkAuths()
	if err != nil {
		return transferBundle{}, err
	}
	want := map[string]bool{}
	for _, idx := range authIndices {
		if strings.TrimSpace(idx) != "" {
			want[strings.TrimSpace(idx)] = true
		}
	}
	bundle := transferBundle{
		Version:    s.version,
		ExportedAt: s.now().In(cstZone).Format("2006-01-02T15:04:05-07:00"),
		Accounts:   []json.RawMessage{},
	}
	for _, e := range entries {
		if len(want) > 0 && !want[e.AuthIndex] {
			continue
		}
		if e.AuthIndex == "" {
			continue
		}
		rec, gErr := s.hostGetAuth(e.AuthIndex)
		if gErr == nil && len(rec.JSON) > 0 {
			bundle.Accounts = append(bundle.Accounts, append(json.RawMessage(nil), rec.JSON...))
		}
	}
	bundle.Count = len(bundle.Accounts)
	return bundle, nil
}

func (s *Service) importPoolBundle(raw []byte) (imported int, skipped int, errs []string) {
	var items []json.RawMessage
	var bundle struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if json.Unmarshal(raw, &bundle) == nil && len(bundle.Accounts) > 0 {
		items = bundle.Accounts
	} else if json.Unmarshal(raw, &items) == nil && len(items) > 0 {
		// JSON array of credentials
	} else {
		// Single credential JSON object
		var single map[string]any
		if json.Unmarshal(raw, &single) == nil && len(single) > 0 {
			items = []json.RawMessage{raw}
		}
	}
	if len(items) == 0 {
		return 0, 0, []string{"no valid QwenWork credential objects found in payload"}
	}
	for i, item := range items {
		cred, err := s.resolveCredential(item, "")
		if err != nil {
			skipped++
			errs = append(errs, fmt.Sprintf("#%d: %v", i+1, err))
			continue
		}
		fileName := fmt.Sprintf("%s-%s.json", cred.Provider, firstNonEmpty(cred.UID, randomUUID()))
		if err := s.hostSaveAuth(fileName, item); err != nil {
			skipped++
			errs = append(errs, fmt.Sprintf("%s: %v", cred.Label, err))
			continue
		}
		imported++
	}
	return imported, skipped, errs
}

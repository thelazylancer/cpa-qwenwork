package qwenwork

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	walletsPath         = "/api/v1/adapter/user/wallets"
	enterpriseUsagePath = "/api/v2/quota/usage"
	enterpriseQuotaPath = "/api/v1/adapter/biz/settings/enterprise/quota"
	walletCacheTTL      = 60 * time.Second
	defaultDailyCap     = 200.0
	defaultLongCap      = 500.0
)

var cstZone = time.FixedZone("CST", 8*3600)

func sanitizeFinite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 1e100 {
		return 0
	}
	return v
}

// WalletSnapshot tracks an account's latest read-only credit breakdown for quota display
// and Daily Credit Protection decisions.
type WalletSnapshot struct {
	AccountKey        string    `json:"account_key"`
	IdentityKey       string    `json:"identity_key,omitempty"`
	Label             string    `json:"label"`
	Provider          string    `json:"provider"`
	PlanName          string    `json:"plan_name"`
	IsBiz             bool      `json:"is_biz"`
	RemainingTotal    float64   `json:"remaining_total"`
	HasDaily          bool      `json:"has_daily"`
	DailyWindowActive bool      `json:"daily_window_active,omitempty"`
	DailyBalance      float64   `json:"daily_balance"`
	DailyResetAt      time.Time `json:"daily_reset_at,omitempty"`
	MonthlyBalance    float64   `json:"monthly_balance"`
	MonthlyResetAt    time.Time `json:"monthly_reset_at,omitempty"`
	LongtermBal       float64   `json:"longterm_balance"`
	LongtermExpAt     time.Time `json:"longterm_expires_at,omitempty"`
	EnterpriseTotal   float64   `json:"enterprise_total,omitempty"`
	EnterpriseUsed    float64   `json:"enterprise_used,omitempty"`
	EnterprisePct     float64   `json:"enterprise_pct,omitempty"`
	EnterpriseResetAt time.Time `json:"enterprise_reset_at,omitempty"`
	OrgRemaining      *float64  `json:"org_remaining,omitempty"`
	OrgStatus         string    `json:"org_status,omitempty"`
	AddOnRemaining    *float64  `json:"addon_remaining,omitempty"`
	SharedRemaining   *float64  `json:"shared_remaining,omitempty"`
	Exceeded          bool      `json:"exceeded"`
	HasQuotaData      bool      `json:"-"`
	FetchedAt         time.Time `json:"fetched_at"`
}

type accountContextQuotaResp struct {
	Data struct {
		User struct {
			ID    string `json:"id"`
			IsBiz bool   `json:"is_biz"`
		} `json:"user"`
		Plan struct {
			PID               string  `json:"pid"`
			Name              string  `json:"name"`
			IsPersonalVersion *bool   `json:"is_personal_version"`
			NextRefreshDate   *string `json:"next_refresh_date"`
			NextDueDate       *string `json:"next_due_date"`
		} `json:"plan"`
		Quota struct {
			Remaining *float64 `json:"remaining"`
			Total     *float64 `json:"total"`
			Used      *float64 `json:"used"`
			Exceeded  bool     `json:"exceeded"`
		} `json:"quota"`
	} `json:"data"`
}

type enterpriseQuotaDetail struct {
	Total      *float64 `json:"total"`
	Used       *float64 `json:"used"`
	Remaining  *float64 `json:"remaining"`
	Percentage *float64 `json:"percentage"`
	Available  *bool    `json:"available"`
}

type enterpriseUsageResp struct {
	Data struct {
		UserID             string                 `json:"user_id"`
		UserIDCamel        string                 `json:"userId"`
		UserQuota          *enterpriseQuotaDetail `json:"user_quota"`
		UserQuotaCamel     *enterpriseQuotaDetail `json:"userQuota"`
		Org                *enterpriseQuotaDetail `json:"org"`
		AddOnQuota         *enterpriseQuotaDetail `json:"add_on_quota"`
		AddOnQuotaCamel    *enterpriseQuotaDetail `json:"addOnQuota"`
		OrgResourcePkg     *enterpriseQuotaDetail `json:"org_resource_package"`
		OrgResourcePkgCml  *enterpriseQuotaDetail `json:"orgResourcePackage"`
		SharedQuota        *enterpriseQuotaDetail `json:"shared_quota"`
		SharedQuotaCamel   *enterpriseQuotaDetail `json:"sharedQuota"`
		IsQuotaExceeded    *bool                  `json:"is_quota_exceeded"`
		IsQuotaExceededCml *bool                  `json:"isQuotaExceeded"`
	} `json:"data"`
}

type enterpriseSettingsQuotaResp struct {
	Data struct {
		UserID           string `json:"user_id"`
		UserIDCamel      string `json:"userId"`
		NextUsedResetAt  string `json:"next_used_reset_at"`
		NextUsedResetCml string `json:"nextUsedResetAt"`
	} `json:"data"`
}

type walletsAPIResp struct {
	Data struct {
		ActiveWallets struct {
			Wallets []struct {
				Balance *float64 `json:"balance"`
				ValidTo string   `json:"valid_to"`
			} `json:"wallets"`
		} `json:"active_wallets"`
		DailyCredits struct {
			TotalBalance *float64 `json:"total_balance"`
		} `json:"daily_credits"`
		MonthlyCredits struct {
			TotalBalance *float64 `json:"total_balance"`
		} `json:"monthly_credits"`
		LongtermCredits struct {
			TotalBalance *float64 `json:"total_balance"`
		} `json:"longterm_credits"`
	} `json:"data"`
}

type walletFlight struct {
	done chan struct{}
	snap WalletSnapshot
	err  error
}

func (c ResolvedCredential) walletIdentityKey() string {
	biz := "0"
	if c.IsBiz {
		biz = "1"
	}
	return c.accountKey() + "|" + c.OrganizationID + "|" + c.TeamID + "|" + biz
}

// fetchWalletSnapshot performs read-only account-context + wallets queries and caches the result.
// Concurrent requests for the same account identity coalesce via single-flight; errors are never cached.
func (s *Service) fetchWalletSnapshot(callbackID string, cred ResolvedCredential, force bool) (WalletSnapshot, error) {
	acctKey := cred.accountKey()
	idKey := cred.walletIdentityKey()
	now := s.now()
	if !force {
		s.mu.Lock()
		if snap, ok := s.wallets[acctKey]; ok && snap.IdentityKey == idKey && now.Sub(snap.FetchedAt) < walletCacheTTL {
			s.mu.Unlock()
			return snap, nil
		}
		s.mu.Unlock()
	}

	s.mu.Lock()
	if s.walletFlights == nil {
		s.walletFlights = map[string]*walletFlight{}
	}
	if fl, ok := s.walletFlights[idKey]; ok {
		s.mu.Unlock()
		<-fl.done
		return fl.snap, fl.err
	}
	fl := &walletFlight{done: make(chan struct{})}
	s.walletFlights[idKey] = fl
	s.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			fl.err = fault("internal_error", "cpa-qwenwork: wallet fetch panicked", http.StatusInternalServerError)
			s.mu.Lock()
			delete(s.walletFlights, idKey)
			s.mu.Unlock()
			close(fl.done)
			panic(r)
		}
		s.mu.Lock()
		delete(s.walletFlights, idKey)
		s.mu.Unlock()
		close(fl.done)
	}()

	snap, err := s.fetchWalletSnapshotOnce(callbackID, cred, acctKey, idKey, now)
	fl.snap = snap
	fl.err = err
	return snap, err
}

func (s *Service) fetchWalletSnapshotOnce(callbackID string, cred ResolvedCredential, acctKey, idKey string, now time.Time) (WalletSnapshot, error) {
	ctxResp, err := s.doHTTP(callbackID, http.MethodGet, cred.Origin+accountContextPath, accountContextHeadersForSite(cred.Site, cred.Token), nil)
	if err != nil {
		return WalletSnapshot{}, err
	}
	if ctxResp.StatusCode == http.StatusUnauthorized || ctxResp.StatusCode == http.StatusForbidden {
		return WalletSnapshot{}, fault("invalid_auth", fmt.Sprintf("cpa-qwenwork: account-context rejected auth (HTTP %d)", ctxResp.StatusCode), ctxResp.StatusCode)
	}
	if ctxResp.StatusCode != http.StatusOK {
		return WalletSnapshot{}, fault("upstream_error", fmt.Sprintf("cpa-qwenwork: account-context returned HTTP %d", ctxResp.StatusCode), ctxResp.StatusCode)
	}

	var ctxData accountContextQuotaResp
	if err := json.Unmarshal(ctxResp.Body, &ctxData); err != nil {
		return WalletSnapshot{}, fault("upstream_error", "cpa-qwenwork: malformed account-context JSON", http.StatusBadGateway)
	}

	isEnterprise := ctxData.Data.User.IsBiz ||
		cred.IsBiz ||
		(ctxData.Data.Plan.IsPersonalVersion != nil && !*ctxData.Data.Plan.IsPersonalVersion) ||
		strings.EqualFold(strings.TrimSpace(ctxData.Data.Plan.PID), "qwen-office-enterprise")
	snap := WalletSnapshot{
		AccountKey:  acctKey,
		IdentityKey: idKey,
		Label:       cred.Label,
		Provider:   cred.Provider,
		PlanName:   firstNonEmpty(ctxData.Data.Plan.Name, cred.PlanName, "Free"),
		IsBiz:      isEnterprise,
		Exceeded:   ctxData.Data.Quota.Exceeded,
		FetchedAt:  now,
	}
	if ctxData.Data.Quota.Remaining != nil {
		snap.RemainingTotal = sanitizeFinite(*ctxData.Data.Quota.Remaining)
		snap.HasQuotaData = true
	}
	expectedUID := firstNonEmpty(strings.TrimSpace(ctxData.Data.User.ID), strings.TrimSpace(cred.UID))

	// Enterprise accounts report authoritative quotas via /api/v2/quota/usage.
	if snap.IsBiz {
		if uResp, uErr := s.doHTTP(callbackID, http.MethodGet, cred.Origin+enterpriseUsagePath, desktopHeadersForSite(cred.Site, cred.Token), nil); uErr == nil && uResp.StatusCode == http.StatusOK {
			var eu enterpriseUsageResp
			if json.Unmarshal(uResp.Body, &eu) == nil {
				gotUID := firstNonEmpty(strings.TrimSpace(eu.Data.UserID), strings.TrimSpace(eu.Data.UserIDCamel))
				if expectedUID == "" || gotUID == "" || gotUID == expectedUID {
					uq := eu.Data.UserQuota
					if uq == nil {
						uq = eu.Data.UserQuotaCamel
					}
					if uq != nil {
						if uq.Total != nil {
							snap.EnterpriseTotal = sanitizeFinite(*uq.Total)
						}
						if uq.Used != nil {
							snap.EnterpriseUsed = sanitizeFinite(*uq.Used)
						}
						if uq.Remaining != nil {
							snap.RemainingTotal = sanitizeFinite(*uq.Remaining)
							snap.HasQuotaData = true
						}
						if uq.Percentage != nil {
							pct := sanitizeFinite(*uq.Percentage)
							if pct > 0 && pct <= 1 {
								pct *= 100
							}
							snap.EnterprisePct = pct
						}
					}
					if eu.Data.Org != nil && eu.Data.Org.Remaining != nil {
						v := sanitizeFinite(*eu.Data.Org.Remaining)
						snap.OrgRemaining = &v
						switch {
						case v <= 0:
							snap.OrgStatus = "exhausted"
						case eu.Data.Org.Total != nil && *eu.Data.Org.Total > 0 && v / *eu.Data.Org.Total <= 0.1:
							snap.OrgStatus = "limited"
						default:
							snap.OrgStatus = "normal"
						}
					} else {
						snap.OrgStatus = "unknown"
					}
					addOn := eu.Data.AddOnQuota
					if addOn == nil {
						addOn = eu.Data.AddOnQuotaCamel
					}
					if addOn != nil && addOn.Remaining != nil {
						v := sanitizeFinite(*addOn.Remaining)
						snap.AddOnRemaining = &v
					}
					shared := eu.Data.OrgResourcePkg
					if shared == nil {
						shared = eu.Data.OrgResourcePkgCml
					}
					if shared == nil {
						shared = eu.Data.SharedQuota
					}
					if shared == nil {
						shared = eu.Data.SharedQuotaCamel
					}
					if shared != nil && (shared.Available == nil || *shared.Available) && shared.Remaining != nil {
						v := sanitizeFinite(*shared.Remaining)
						snap.SharedRemaining = &v
					}
					if eu.Data.IsQuotaExceeded != nil {
						snap.Exceeded = *eu.Data.IsQuotaExceeded
					} else if eu.Data.IsQuotaExceededCml != nil {
						snap.Exceeded = *eu.Data.IsQuotaExceededCml
					}
				}
			}
		}
		if sResp, sErr := s.doHTTP(callbackID, http.MethodGet, cred.Origin+enterpriseQuotaPath, desktopHeadersForSite(cred.Site, cred.Token), nil); sErr == nil && sResp.StatusCode == http.StatusOK {
			var es enterpriseSettingsQuotaResp
			if json.Unmarshal(sResp.Body, &es) == nil {
				gotUID := firstNonEmpty(strings.TrimSpace(es.Data.UserID), strings.TrimSpace(es.Data.UserIDCamel))
				if expectedUID == "" || gotUID == "" || gotUID == expectedUID {
					if rawReset := firstNonEmpty(es.Data.NextUsedResetAt, es.Data.NextUsedResetCml); rawReset != "" {
						if t := parseFlexibleTime(rawReset); !t.IsZero() {
							snap.EnterpriseResetAt = t
						}
					}
				}
			}
		}
	}

	// Personal accounts expose granular daily / monthly / long-term wallets.
	if !snap.IsBiz {
		if wResp, wErr := s.doHTTP(callbackID, http.MethodGet, cred.Origin+walletsPath, desktopHeadersForSite(cred.Site, cred.Token), nil); wErr == nil && wResp.StatusCode == http.StatusOK {
			var wd walletsAPIResp
			if json.Unmarshal(wResp.Body, &wd) == nil {
				if wd.Data.DailyCredits.TotalBalance != nil {
					snap.HasDaily = true
					snap.HasQuotaData = true
					snap.DailyBalance = *wd.Data.DailyCredits.TotalBalance
					if snap.DailyBalance > 0 {
						snap.DailyWindowActive = true
					}
				}
				if wd.Data.MonthlyCredits.TotalBalance != nil {
					snap.HasQuotaData = true
					snap.MonthlyBalance = *wd.Data.MonthlyCredits.TotalBalance
				}
				if wd.Data.LongtermCredits.TotalBalance != nil {
					snap.HasQuotaData = true
					snap.LongtermBal = *wd.Data.LongtermCredits.TotalBalance
				}
				// Match wallet valid_to timestamps to daily (<36h) vs long-term (>35d) vs monthly buckets
				for _, w := range wd.Data.ActiveWallets.Wallets {
					t := parseFlexibleTime(w.ValidTo)
					if t.IsZero() {
						continue
					}
					until := t.Sub(now)
					switch {
					case until <= 36*time.Hour:
						if t.After(now) {
							snap.DailyWindowActive = true
						}
						if snap.DailyResetAt.IsZero() || t.Before(snap.DailyResetAt) {
							snap.DailyResetAt = t
						}
					case until <= 35*24*time.Hour:
						if snap.MonthlyResetAt.IsZero() || t.Before(snap.MonthlyResetAt) {
							snap.MonthlyResetAt = t
						}
					default:
						if snap.LongtermExpAt.IsZero() || t.Before(snap.LongtermExpAt) {
							snap.LongtermExpAt = t
						}
					}
				}
				if snap.HasDaily && snap.DailyResetAt.IsZero() {
					snap.DailyResetAt = nextCSTDayStart(now)
				}
			}
		}
	}

	s.mu.Lock()
	s.wallets[acctKey] = snap
	s.mu.Unlock()
	return snap, nil
}

func nextCSTDayStart(now time.Time) time.Time {
	local := now.In(cstZone)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, cstZone).UTC()
}

func walletSnapshotExhausted(snap WalletSnapshot) bool {
	if snap.Exceeded {
		return true
	}
	if !snap.HasQuotaData {
		return false
	}
	if snap.IsBiz {
		return snap.RemainingTotal <= 0 &&
			(snap.OrgRemaining == nil || *snap.OrgRemaining <= 0) &&
			(snap.AddOnRemaining == nil || *snap.AddOnRemaining <= 0) &&
			(snap.SharedRemaining == nil || *snap.SharedRemaining <= 0)
	}
	return snap.DailyBalance <= 0 && snap.MonthlyBalance <= 0 && snap.LongtermBal <= 0 && snap.RemainingTotal <= 0
}

func quotaExhaustedCooldownDuration(snap *WalletSnapshot, now time.Time) time.Duration {
	if snap == nil {
		return cooldownQuotaExhaustedTTL
	}
	var resetAt time.Time
	if !snap.IsBiz && snap.DailyWindowActive && !snap.DailyResetAt.IsZero() && snap.DailyResetAt.After(now) {
		resetAt = snap.DailyResetAt
	} else if snap.IsBiz && !snap.EnterpriseResetAt.IsZero() && snap.EnterpriseResetAt.After(now) {
		resetAt = snap.EnterpriseResetAt
	}
	if resetAt.IsZero() {
		return cooldownQuotaExhaustedTTL
	}
	d := resetAt.Sub(now)
	if d < cooldownQuotaMinTTL {
		return cooldownQuotaMinTTL
	}
	if d > cooldownQuotaExhaustedTTL {
		return cooldownQuotaExhaustedTTL
	}
	return d
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func (s *Service) fetchQuota(req pluginapi.QuotaFetchRequest, callbackID string) (pluginapi.QuotaFetchResponse, error) {
	cred, err := s.resolveCredential(req.StorageJSON, req.Provider)
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, err
	}
	snap, err := s.fetchWalletSnapshot(callbackID, cred, true)
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, err
	}

	buckets := make([]pluginapi.QuotaBucket, 0, 3)
	if snap.HasDaily {
		capDaily := math.Max(defaultDailyCap, snap.DailyBalance)
		frac := 0.0
		if capDaily > 0 {
			frac = math.Min(1.0, math.Max(0.0, snap.DailyBalance/capDaily))
		}
		resetStr := ""
		if !snap.DailyResetAt.IsZero() {
			resetStr = snap.DailyResetAt.In(cstZone).Format(time.RFC3339)
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "daily",
			RemainingFraction: round4(frac),
			ResetTime:         resetStr,
			Description:       fmt.Sprintf("Daily %.2f / %.0f", snap.DailyBalance, capDaily),
		})
	}
	if snap.MonthlyBalance > 0 {
		resetStr := ""
		if !snap.MonthlyResetAt.IsZero() {
			resetStr = snap.MonthlyResetAt.In(cstZone).Format(time.RFC3339)
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "30d",
			RemainingFraction: 1.0,
			ResetTime:         resetStr,
			Description:       fmt.Sprintf("Monthly %.2f", snap.MonthlyBalance),
		})
	}
	if snap.LongtermBal > 0 {
		capLong := math.Max(defaultLongCap, snap.LongtermBal)
		frac := math.Min(1.0, math.Max(0.0, snap.LongtermBal/capLong))
		resetStr := ""
		if !snap.LongtermExpAt.IsZero() {
			resetStr = snap.LongtermExpAt.In(cstZone).Format(time.RFC3339)
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "Extra",
			RemainingFraction: round4(frac),
			ResetTime:         resetStr,
			Description:       fmt.Sprintf("Long-term %.2f", snap.LongtermBal),
		})
	}
	if snap.IsBiz && (snap.EnterpriseTotal > 0 || snap.OrgRemaining != nil) {
		frac := 1.0
		if snap.Exceeded || snap.RemainingTotal <= 0 {
			frac = 0.0
		} else if snap.EnterpriseTotal > 0 {
			frac = math.Min(1.0, math.Max(0.0, snap.RemainingTotal/snap.EnterpriseTotal))
		}
		resetStr := ""
		if !snap.EnterpriseResetAt.IsZero() {
			resetStr = snap.EnterpriseResetAt.In(cstZone).Format(time.RFC3339)
		}
		desc := fmt.Sprintf("Remaining %.2f", snap.RemainingTotal)
		if snap.EnterpriseTotal > 0 {
			desc = fmt.Sprintf("Enterprise %.2f / %.2f", snap.RemainingTotal, snap.EnterpriseTotal)
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "enterprise",
			RemainingFraction: round4(frac),
			ResetTime:         resetStr,
			Description:       desc,
		})
	}
	if len(buckets) == 0 {
		frac := 1.0
		if snap.Exceeded || snap.RemainingTotal <= 0 {
			frac = 0.0
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "total",
			RemainingFraction: frac,
			Description:       fmt.Sprintf("Remaining %.2f", snap.RemainingTotal),
		})
	}

	summary := []pluginapi.QuotaMetric{
		{Key: "remaining", Label: "Total Credits", Value: round2(snap.RemainingTotal), Format: "number"},
	}
	if snap.HasDaily {
		summary = append(summary, pluginapi.QuotaMetric{Key: "daily", Label: "Daily Credits", Value: round2(snap.DailyBalance), Format: "number"})
	}
	if snap.LongtermBal > 0 {
		summary = append(summary, pluginapi.QuotaMetric{Key: "longterm", Label: "Long-term Credits", Value: round2(snap.LongtermBal), Format: "number"})
	}
	if snap.OrgRemaining != nil {
		summary = append(summary, pluginapi.QuotaMetric{Key: "org_remaining", Label: "Org Credits", Value: round2(*snap.OrgRemaining), Format: "number"})
	}
	if snap.AddOnRemaining != nil {
		summary = append(summary, pluginapi.QuotaMetric{Key: "addon_remaining", Label: "Add-on Credits", Value: round2(*snap.AddOnRemaining), Format: "number"})
	}

	return pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{
			Plan:     snap.PlanName,
			TierName: snap.PlanName,
		},
		Summary: summary,
		Groups: []pluginapi.QuotaGroup{
			{
				DisplayName: "Credits",
				Buckets:     buckets,
			},
		},
	}, nil
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func (s *Service) invalidateWalletCache(accountKey string) {
	key := strings.TrimSpace(accountKey)
	if key == "" {
		return
	}
	s.mu.Lock()
	delete(s.wallets, key)
	s.mu.Unlock()
}

// checkDailyCreditProtection guards long-term credits when daily_credit_protection is enabled
// (respecting per-account overrides in RuntimeConfig.AccountOverrides).
// Returns (blocked, retryAfterSeconds, reason).
func (s *Service) checkDailyCreditProtection(callbackID string, cred ResolvedCredential) (bool, int, string) {
	cfg := s.getConfig()
	enabled, reserve := cfg.effectiveDailyProtection(cred.accountKey())
	if !enabled {
		return false, 0, ""
	}
	snap, err := s.fetchWalletSnapshot(callbackID, cred, false)
	if err != nil || !snap.HasDaily || snap.IsBiz {
		return false, 0, ""
	}
	if !snap.DailyWindowActive && snap.LongtermBal <= 0 {
		return false, 0, ""
	}
	if snap.DailyBalance > reserve {
		return false, 0, ""
	}
	now := s.now()
	resetAt := snap.DailyResetAt
	if resetAt.IsZero() || !resetAt.After(now) {
		resetAt = nextCSTDayStart(now)
	}
	retrySec := int(math.Ceil(resetAt.Sub(now).Seconds()))
	if retrySec < 60 {
		retrySec = 60
	}
	reason := fmt.Sprintf(
		"cpa-qwenwork: daily credit protection active for %s (daily %.2f <= reserve %.2f; protecting %.2f long-term credits until %s)",
		cred.Label, snap.DailyBalance, reserve, snap.LongtermBal, resetAt.In(cstZone).Format("15:04 MST"),
	)
	return true, retrySec, reason
}

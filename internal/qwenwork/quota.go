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
	walletsPath     = "/api/v1/adapter/user/wallets"
	walletCacheTTL  = 60 * time.Second
	defaultDailyCap = 200.0
	defaultLongCap  = 500.0
)

var cstZone = time.FixedZone("CST", 8*3600)

// WalletSnapshot tracks an account's latest read-only credit breakdown for quota display
// and Daily Credit Protection decisions.
type WalletSnapshot struct {
	AccountKey     string    `json:"account_key"`
	Label          string    `json:"label"`
	Provider       string    `json:"provider"`
	PlanName       string    `json:"plan_name"`
	IsBiz          bool      `json:"is_biz"`
	RemainingTotal float64   `json:"remaining_total"`
	HasDaily       bool      `json:"has_daily"`
	DailyBalance   float64   `json:"daily_balance"`
	DailyResetAt   time.Time `json:"daily_reset_at,omitempty"`
	MonthlyBalance float64   `json:"monthly_balance"`
	MonthlyResetAt time.Time `json:"monthly_reset_at,omitempty"`
	LongtermBal    float64   `json:"longterm_balance"`
	LongtermExpAt  time.Time `json:"longterm_expires_at,omitempty"`
	Exceeded       bool      `json:"exceeded"`
	FetchedAt      time.Time `json:"fetched_at"`
}

type accountContextQuotaResp struct {
	Data struct {
		User struct {
			IsBiz bool `json:"is_biz"`
		} `json:"user"`
		Plan struct {
			Name            string  `json:"name"`
			NextRefreshDate *string `json:"next_refresh_date"`
			NextDueDate     *string `json:"next_due_date"`
		} `json:"plan"`
		Quota struct {
			Remaining *float64 `json:"remaining"`
			Total     *float64 `json:"total"`
			Used      *float64 `json:"used"`
			Exceeded  bool     `json:"exceeded"`
		} `json:"quota"`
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

// fetchWalletSnapshot performs read-only account-context + wallets queries and caches the result.
func (s *Service) fetchWalletSnapshot(callbackID string, cred ResolvedCredential, force bool) (WalletSnapshot, error) {
	acctKey := cred.accountKey()
	now := s.now()
	if !force {
		s.mu.Lock()
		if snap, ok := s.wallets[acctKey]; ok && now.Sub(snap.FetchedAt) < walletCacheTTL {
			s.mu.Unlock()
			return snap, nil
		}
		s.mu.Unlock()
	}

	ctxResp, err := s.doHTTP(callbackID, http.MethodGet, cred.Origin+accountContextPath, desktopHeaders(cred.Token), nil)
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

	snap := WalletSnapshot{
		AccountKey: acctKey,
		Label:      cred.Label,
		Provider:   cred.Provider,
		PlanName:   firstNonEmpty(ctxData.Data.Plan.Name, cred.PlanName, "Free"),
		IsBiz:      ctxData.Data.User.IsBiz || cred.IsBiz,
		Exceeded:   ctxData.Data.Quota.Exceeded,
		FetchedAt:  now,
	}
	if ctxData.Data.Quota.Remaining != nil {
		snap.RemainingTotal = *ctxData.Data.Quota.Remaining
	}

	// Personal accounts expose granular daily / monthly / long-term wallets.
	if !snap.IsBiz {
		if wResp, wErr := s.doHTTP(callbackID, http.MethodGet, cred.Origin+walletsPath, desktopHeaders(cred.Token), nil); wErr == nil && wResp.StatusCode == http.StatusOK {
			var wd walletsAPIResp
			if json.Unmarshal(wResp.Body, &wd) == nil {
				if wd.Data.DailyCredits.TotalBalance != nil {
					snap.HasDaily = true
					snap.DailyBalance = *wd.Data.DailyCredits.TotalBalance
				}
				if wd.Data.MonthlyCredits.TotalBalance != nil {
					snap.MonthlyBalance = *wd.Data.MonthlyCredits.TotalBalance
				}
				if wd.Data.LongtermCredits.TotalBalance != nil {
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

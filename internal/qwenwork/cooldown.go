package qwenwork

import (
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

const (
	cooldownRateLimitTolerance = 1
	cooldownRateLimitBase      = 30 * time.Second
	cooldownRateLimitMax       = 5 * time.Minute
	cooldownRetryAfterMin      = 10 * time.Second
	cooldownRetryAfterMax      = 5 * time.Minute
	cooldownJitterRatio        = 0.10
	cooldownOKReset            = 3
	cooldownStreakTTL          = 10 * time.Minute
	cooldownUnavailableTTL     = 6 * time.Hour
	cooldownQuotaExhaustedTTL  = 24 * time.Hour
	cooldownQuotaMinTTL        = 1 * time.Hour
	cooldownReasonRateLimit    = "rate_limit"
	cooldownReasonUnavail      = "unavailable"
	cooldownReasonQuota        = "quota_exhausted"
	cooldownAccountModel       = "*"
)

type modelCooldownEntry struct {
	AccountKey  string
	Model       string
	Reason      string
	Source      string
	Consecutive int
	OKStreak    int
	LastEventAt time.Time
	ExpiresAt   time.Time
}

// ModelCooldownView exposes active (account × model) cooldown entries for the management console.
type ModelCooldownView struct {
	AccountKey   string `json:"account_key"`
	Model        string `json:"model"`
	Reason       string `json:"reason"`
	Source       string `json:"source"`
	Consecutive  int    `json:"consecutive"`
	ExpiresAt    string `json:"expires_at"`
	RemainingSec int    `json:"remaining_sec"`
}

func cooldownKey(accountKey, model string) string {
	return strings.TrimSpace(accountKey) + "\x00" + strings.TrimSpace(model)
}

func (s *Service) nextRandFloat() float64 {
	if s.randFloat != nil {
		v := s.randFloat()
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return rand.Float64()
}

func (s *Service) recordModelRateLimit(accountKey, model string, retryAfterSec int) {
	s.recordModelRateLimitMode(accountKey, model, retryAfterSec, false)
}

func (s *Service) recordModelRateLimitImmediate(accountKey, model string, retryAfterSec int) {
	s.recordModelRateLimitMode(accountKey, model, retryAfterSec, true)
}

func (s *Service) recordModelRateLimitMode(accountKey, model string, retryAfterSec int, immediate bool) {
	key := cooldownKey(accountKey, model)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.cooldowns[key]
	if cur != nil && !cur.ExpiresAt.IsZero() && now.Before(cur.ExpiresAt) {
		// Already cooling: do not extend or stack the active window.
		return
	}
	consecutive := 1
	if cur != nil && cur.Reason == cooldownReasonRateLimit {
		anchor := cur.ExpiresAt
		if anchor.IsZero() {
			anchor = cur.LastEventAt
		}
		if !anchor.IsZero() && now.Before(anchor.Add(cooldownStreakTTL)) {
			consecutive = cur.Consecutive + 1
		}
	}
	entry := &modelCooldownEntry{
		AccountKey:  strings.TrimSpace(accountKey),
		Model:       strings.TrimSpace(model),
		Reason:      cooldownReasonRateLimit,
		Source:      "upstream",
		Consecutive: consecutive,
		OKStreak:    0,
		LastEventAt: now,
	}
	if !immediate && consecutive <= cooldownRateLimitTolerance {
		// Tolerate the first transient 429 without parking the model.
		s.cooldowns[key] = entry
		return
	}

	var bare time.Duration
	if retryAfterSec > 0 {
		bare = time.Duration(retryAfterSec) * time.Second
		if bare < cooldownRetryAfterMin {
			bare = cooldownRetryAfterMin
		}
		if bare > cooldownRetryAfterMax {
			bare = cooldownRetryAfterMax
		}
	} else {
		shift := consecutive - 1
		if shift > 6 {
			shift = 6
		}
		bare = cooldownRateLimitBase * time.Duration(1<<shift)
		if bare < cooldownRateLimitBase {
			bare = cooldownRateLimitBase
		}
		if bare > cooldownRateLimitMax {
			bare = cooldownRateLimitMax
		}
	}
	jittered := time.Duration(float64(bare) * (1.0 + s.nextRandFloat()*cooldownJitterRatio))
	entry.ExpiresAt = now.Add(jittered)
	s.cooldowns[key] = entry
}

func (s *Service) recordAccountQuotaCooldown(accountKey string, dur time.Duration) {
	if dur < cooldownQuotaMinTTL {
		dur = cooldownQuotaMinTTL
	}
	if dur > cooldownQuotaExhaustedTTL {
		dur = cooldownQuotaExhaustedTTL
	}
	key := cooldownKey(accountKey, cooldownAccountModel)
	now := s.now()
	exp := now.Add(dur)
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.cooldowns[key]; cur != nil && !cur.ExpiresAt.IsZero() && cur.ExpiresAt.After(exp) {
		// Keep a longer existing cooldown window.
		return
	}
	s.cooldowns[key] = &modelCooldownEntry{
		AccountKey:  strings.TrimSpace(accountKey),
		Model:       cooldownAccountModel,
		Reason:      cooldownReasonQuota,
		Source:      "upstream",
		Consecutive: 1,
		LastEventAt: now,
		ExpiresAt:   exp,
	}
}

func (s *Service) isAccountQuotaCooling(accountKey string) (bool, int) {
	cooling, rem, _ := s.isModelCooling(accountKey, cooldownAccountModel)
	return cooling, rem
}

func (s *Service) recordModelUnavailable(accountKey, model string) {
	key := cooldownKey(accountKey, model)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooldowns[key] = &modelCooldownEntry{
		AccountKey:  strings.TrimSpace(accountKey),
		Model:       strings.TrimSpace(model),
		Reason:      cooldownReasonUnavail,
		Source:      "upstream",
		Consecutive: 1,
		LastEventAt: now,
		ExpiresAt:   now.Add(cooldownUnavailableTTL),
	}
}

// recordModelSuccess requires cooldownOKReset consecutive successes before
// clearing a rate-limit streak so flapping models do not repeatedly bypass backoff.
func (s *Service) recordModelSuccess(accountKey, model string) {
	key := cooldownKey(accountKey, model)
	acctWideKey := cooldownKey(accountKey, cooldownAccountModel)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cooldowns, acctWideKey)
	cur := s.cooldowns[key]
	if cur == nil {
		return
	}
	if cur.Reason != cooldownReasonRateLimit {
		delete(s.cooldowns, key)
		return
	}
	if !cur.ExpiresAt.IsZero() && !now.Before(cur.ExpiresAt) {
		cur.ExpiresAt = time.Time{}
	}
	cur.OKStreak++
	cur.LastEventAt = now
	if cur.OKStreak >= cooldownOKReset {
		delete(s.cooldowns, key)
	}
}

func (s *Service) clearCooldownEntry(accountKey, model string) {
	if strings.TrimSpace(accountKey) == "" && strings.TrimSpace(model) == "" {
		s.clearAllCooldowns()
		return
	}
	key := cooldownKey(accountKey, model)
	s.mu.Lock()
	delete(s.cooldowns, key)
	s.mu.Unlock()
}

func (s *Service) clearAllCooldowns() {
	s.mu.Lock()
	s.cooldowns = map[string]*modelCooldownEntry{}
	s.mu.Unlock()
}

func (s *Service) isModelCooling(accountKey, model string) (bool, int, string) {
	key := cooldownKey(accountKey, model)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.cooldowns[key]
	if !ok || entry == nil {
		return false, 0, ""
	}
	if entry.ExpiresAt.IsZero() {
		if !entry.LastEventAt.IsZero() && !now.Before(entry.LastEventAt.Add(cooldownStreakTTL)) {
			delete(s.cooldowns, key)
		}
		return false, 0, ""
	}
	if !now.Before(entry.ExpiresAt) {
		if entry.Reason != cooldownReasonRateLimit || !now.Before(entry.ExpiresAt.Add(cooldownStreakTTL)) {
			delete(s.cooldowns, key)
		}
		return false, 0, ""
	}
	rem := int(math.Ceil(entry.ExpiresAt.Sub(now).Seconds()))
	if rem < 1 {
		rem = 1
	}
	return true, rem, entry.Reason
}

func (s *Service) filterCoolingCandidates(accountKey string, candidates []string) (active []string, minRetrySec int, allCooling bool) {
	if len(candidates) == 0 {
		return nil, 0, false
	}
	active = make([]string, 0, len(candidates))
	for _, cand := range candidates {
		cooling, rem, _ := s.isModelCooling(accountKey, cand)
		if cooling {
			if minRetrySec == 0 || rem < minRetrySec {
				minRetrySec = rem
			}
			continue
		}
		active = append(active, cand)
	}
	if len(active) == 0 {
		return nil, minRetrySec, true
	}
	return active, minRetrySec, false
}

func (s *Service) listActiveCooldowns() []ModelCooldownView {
	now := s.now()
	s.mu.Lock()
	out := make([]ModelCooldownView, 0, len(s.cooldowns))
	for k, e := range s.cooldowns {
		if e == nil {
			delete(s.cooldowns, k)
			continue
		}
		if e.ExpiresAt.IsZero() {
			if !e.LastEventAt.IsZero() && !now.Before(e.LastEventAt.Add(cooldownStreakTTL)) {
				delete(s.cooldowns, k)
			}
			continue
		}
		if !now.Before(e.ExpiresAt) {
			if e.Reason != cooldownReasonRateLimit || !now.Before(e.ExpiresAt.Add(cooldownStreakTTL)) {
				delete(s.cooldowns, k)
			}
			continue
		}
		rem := int(math.Ceil(e.ExpiresAt.Sub(now).Seconds()))
		if rem < 1 {
			rem = 1
		}
		out = append(out, ModelCooldownView{
			AccountKey:   e.AccountKey,
			Model:        e.Model,
			Reason:       e.Reason,
			Source:       e.Source,
			Consecutive:  e.Consecutive,
			ExpiresAt:    e.ExpiresAt.In(cstZone).Format("15:04:05 MST"),
			RemainingSec: rem,
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].RemainingSec != out[j].RemainingSec {
			return out[i].RemainingSec < out[j].RemainingSec
		}
		return out[i].AccountKey+out[i].Model < out[j].AccountKey+out[j].Model
	})
	return out
}

func isModelUnavailableError(status int, body []byte) bool {
	if status == 404 {
		return true
	}
	low := strings.ToLower(string(body))
	return strings.Contains(low, "model is not available for this user") ||
		strings.Contains(low, "model_not_found") ||
		strings.Contains(low, "unknown model") ||
		strings.Contains(low, "model not found")
}

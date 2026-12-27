package qwenwork

import (
	"math"
	"sort"
	"strings"
	"time"
)

const (
	cooldownRateLimitBase   = 60 * time.Second
	cooldownRateLimitMax    = 30 * time.Minute
	cooldownRetryAfterMax   = 2 * time.Hour
	cooldownUnavailableTTL  = 6 * time.Hour
	cooldownReasonRateLimit = "rate_limit"
	cooldownReasonUnavail   = "unavailable"
)

type modelCooldownEntry struct {
	AccountKey  string
	Model       string
	Reason      string
	Source      string
	Consecutive int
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

func (s *Service) recordModelRateLimit(accountKey, model string, retryAfterSec int) {
	key := cooldownKey(accountKey, model)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.cooldowns[key]
	consecutive := 1
	if cur != nil && now.Before(cur.ExpiresAt.Add(10*time.Minute)) && cur.Reason == cooldownReasonRateLimit {
		consecutive = cur.Consecutive + 1
	}
	shift := consecutive - 1
	if shift > 6 {
		shift = 6
	}
	dur := cooldownRateLimitBase * time.Duration(1<<shift)
	if dur > cooldownRateLimitMax {
		dur = cooldownRateLimitMax
	}
	if retryAfterSec > 0 {
		ra := time.Duration(retryAfterSec) * time.Second
		if ra > cooldownRetryAfterMax {
			ra = cooldownRetryAfterMax
		}
		if ra > dur {
			dur = ra
		}
	}
	s.cooldowns[key] = &modelCooldownEntry{
		AccountKey:  strings.TrimSpace(accountKey),
		Model:       strings.TrimSpace(model),
		Reason:      cooldownReasonRateLimit,
		Source:      "upstream",
		Consecutive: consecutive,
		ExpiresAt:   now.Add(dur),
	}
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
		ExpiresAt:   now.Add(cooldownUnavailableTTL),
	}
}

func (s *Service) clearModelCooldown(accountKey, model string) {
	key := cooldownKey(accountKey, model)
	s.mu.Lock()
	delete(s.cooldowns, key)
	s.mu.Unlock()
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
	if !now.Before(entry.ExpiresAt) {
		delete(s.cooldowns, key)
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
		if e == nil || !now.Before(e.ExpiresAt) {
			delete(s.cooldowns, k)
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

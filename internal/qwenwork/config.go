package qwenwork

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"gopkg.in/yaml.v3"
)

const runtimeConfigFileName = "cpa-qwenwork.config.json"

// YAMLConfig holds static settings declared under plugins.configs.cpa-qwenwork-intl in CPA config.yaml.
type YAMLConfig struct {
	ModelPrefix           string            `yaml:"model_prefix"`
	BaseURL               string            `yaml:"base_url"`
	AllowedHosts          []string          `yaml:"allowed_hosts"`
	ModelAliases          map[string]string `yaml:"model_aliases"`
	DisabledModels        []string          `yaml:"disabled_models"`
	DailyCreditProtection *bool             `yaml:"daily_credit_protection"`
	DailyCreditReserve    *float64          `yaml:"daily_credit_reserve"`
	FallbackEnabled       *bool             `yaml:"fallback_enabled"`
	FallbackModels        []string          `yaml:"fallback_models"`
	ModelEfforts          map[string]string `yaml:"model_efforts"`
}

// AccountPolicy allows overriding global strategy on a per-account basis.
type AccountPolicy struct {
	DailyCreditProtection *bool    `json:"daily_credit_protection,omitempty"`
	DailyCreditReserve    *float64 `json:"daily_credit_reserve,omitempty"`
	FallbackEnabled       *bool    `json:"fallback_enabled,omitempty"`
}

// RuntimeConfig holds live mutable settings configurable from the CPAMP panel and persisted to disk.
type RuntimeConfig struct {
	ModelPrefix           string                   `json:"model_prefix"`
	BaseURL               string                   `json:"base_url"`
	AllowedHosts          []string                 `json:"allowed_hosts"`
	ModelAliases          map[string]string        `json:"model_aliases"`
	DisabledModels        []string                 `json:"disabled_models"`
	DailyCreditProtection bool                     `json:"daily_credit_protection"`
	DailyCreditReserve    float64                  `json:"daily_credit_reserve"`
	FallbackEnabled       bool                     `json:"fallback_enabled"`
	FallbackModels        []string                 `json:"fallback_models"`
	ModelEfforts          map[string]string        `json:"model_efforts"`
	AccountOverrides      map[string]AccountPolicy `json:"account_overrides,omitempty"`
}

// DefaultRuntimeConfig returns sane defaults ready for immediate out-of-the-box usage.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		ModelPrefix:           "",
		BaseURL:               "",
		AllowedHosts:          []string{},
		ModelAliases:          map[string]string{},
		DisabledModels:        []string{},
		DailyCreditProtection: false,
		DailyCreditReserve:    1.0,
		FallbackEnabled:       false,
		FallbackModels:        []string{},
		ModelEfforts:          map[string]string{},
		AccountOverrides:      map[string]AccountPolicy{},
	}
}

func normalizeRuntimeConfig(cfg RuntimeConfig) RuntimeConfig {
	cfg.ModelPrefix = strings.Trim(strings.TrimSpace(cfg.ModelPrefix), "/")
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.AllowedHosts == nil {
		cfg.AllowedHosts = []string{}
	}
	cleanAliases := make(map[string]string, len(cfg.ModelAliases))
	for alias, target := range cfg.ModelAliases {
		a := strings.TrimSpace(alias)
		t := strings.TrimSpace(target)
		if isValidModelToken(a) && isValidModelToken(t) && a != t {
			cleanAliases[a] = t
		}
	}
	cfg.ModelAliases = cleanAliases

	seenDis := map[string]bool{}
	cleanDis := make([]string, 0, len(cfg.DisabledModels))
	for _, m := range cfg.DisabledModels {
		m = strings.TrimSpace(m)
		if isValidModelToken(m) && !seenDis[m] {
			seenDis[m] = true
			cleanDis = append(cleanDis, m)
		}
	}
	cfg.DisabledModels = cleanDis

	if cfg.DailyCreditReserve < 0 {
		cfg.DailyCreditReserve = 0
	}

	seenFB := map[string]bool{}
	cleanFB := make([]string, 0, len(cfg.FallbackModels))
	for _, m := range cfg.FallbackModels {
		m = strings.TrimSpace(m)
		if isValidModelToken(m) && !seenFB[m] {
			seenFB[m] = true
			cleanFB = append(cleanFB, m)
		}
	}
	cfg.FallbackModels = cleanFB

	cleanEfforts := make(map[string]string, len(cfg.ModelEfforts))
	for k, v := range cfg.ModelEfforts {
		k = strings.TrimSpace(k)
		v = strings.ToLower(strings.TrimSpace(v))
		if isValidModelToken(k) && isValidEffort(v) {
			cleanEfforts[k] = v
		}
	}
	cfg.ModelEfforts = cleanEfforts

	cleanOverrides := make(map[string]AccountPolicy, len(cfg.AccountOverrides))
	for k, ov := range cfg.AccountOverrides {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if ov.DailyCreditProtection == nil && ov.DailyCreditReserve == nil && ov.FallbackEnabled == nil {
			continue
		}
		cleanOverrides[k] = ov
	}
	cfg.AccountOverrides = cleanOverrides
	return cfg
}

func isValidModelToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == ':' || r == '@' || r == '/' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func isValidEffort(e string) bool {
	switch e {
	case "none", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func parseYAMLConfig(raw []byte) (RuntimeConfig, error) {
	cfg := DefaultRuntimeConfig()
	if len(raw) == 0 {
		return cfg, nil
	}
	var y YAMLConfig
	if err := yaml.Unmarshal(raw, &y); err != nil {
		return cfg, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: invalid config YAML", http.StatusBadRequest)
	}
	cfg.ModelPrefix = y.ModelPrefix
	cfg.BaseURL = y.BaseURL
	cfg.AllowedHosts = append([]string(nil), y.AllowedHosts...)
	if len(y.ModelAliases) > 0 {
		cfg.ModelAliases = y.ModelAliases
	}
	if len(y.DisabledModels) > 0 {
		cfg.DisabledModels = y.DisabledModels
	}
	if y.DailyCreditProtection != nil {
		cfg.DailyCreditProtection = *y.DailyCreditProtection
	}
	if y.DailyCreditReserve != nil {
		cfg.DailyCreditReserve = *y.DailyCreditReserve
	}
	if y.FallbackEnabled != nil {
		cfg.FallbackEnabled = *y.FallbackEnabled
	}
	if len(y.FallbackModels) > 0 {
		cfg.FallbackModels = y.FallbackModels
	}
	if len(y.ModelEfforts) > 0 {
		cfg.ModelEfforts = y.ModelEfforts
	}
	return normalizeRuntimeConfig(cfg), nil
}

func (s *Service) runtimeConfigPath() string {
	s.mu.Lock()
	dir := s.hostAuthDir
	s.mu.Unlock()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, runtimeConfigFileName)
}

func (s *Service) loadRuntimeConfigFromDisk() {
	p := s.runtimeConfigPath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var disk RuntimeConfig
	if json.Unmarshal(raw, &disk) != nil {
		return
	}
	disk = normalizeRuntimeConfig(disk)
	s.mu.Lock()
	s.cfg = disk
	s.policy.Allow = append([]string(nil), disk.AllowedHosts...)
	s.modelCache = map[string]cachedCatalog{}
	s.mu.Unlock()
}

func (s *Service) saveRuntimeConfig(cfg RuntimeConfig) error {
	cfg = normalizeRuntimeConfig(cfg)
	s.mu.Lock()
	s.cfg = cfg
	s.policy.Allow = append([]string(nil), cfg.AllowedHosts...)
	s.modelCache = map[string]cachedCatalog{}
	dir := s.hostAuthDir
	s.mu.Unlock()

	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(dir, runtimeConfigFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func (s *Service) getConfig() RuntimeConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.cfg
	cp.AllowedHosts = append([]string(nil), s.cfg.AllowedHosts...)
	cp.DisabledModels = append([]string(nil), s.cfg.DisabledModels...)
	cp.FallbackModels = append([]string(nil), s.cfg.FallbackModels...)
	cp.ModelAliases = make(map[string]string, len(s.cfg.ModelAliases))
	for k, v := range s.cfg.ModelAliases {
		cp.ModelAliases[k] = v
	}
	cp.ModelEfforts = make(map[string]string, len(s.cfg.ModelEfforts))
	for k, v := range s.cfg.ModelEfforts {
		cp.ModelEfforts[k] = v
	}
	cp.AccountOverrides = make(map[string]AccountPolicy, len(s.cfg.AccountOverrides))
	for k, v := range s.cfg.AccountOverrides {
		cp.AccountOverrides[k] = v
	}
	return cp
}

// effectiveDailyProtection resolves per-account daily credit protection overriding global defaults.
func (cfg RuntimeConfig) effectiveDailyProtection(accountKey string) (enabled bool, reserve float64) {
	enabled = cfg.DailyCreditProtection
	reserve = cfg.DailyCreditReserve
	if ov, ok := cfg.AccountOverrides[accountKey]; ok {
		if ov.DailyCreditProtection != nil {
			enabled = *ov.DailyCreditProtection
		}
		if ov.DailyCreditReserve != nil && *ov.DailyCreditReserve >= 0 {
			reserve = *ov.DailyCreditReserve
		}
	}
	return enabled, reserve
}

// effectiveFallbackEnabled resolves per-account fallback enablement overriding global defaults.
func (cfg RuntimeConfig) effectiveFallbackEnabled(accountKey string) bool {
	if ov, ok := cfg.AccountOverrides[accountKey]; ok && ov.FallbackEnabled != nil {
		return *ov.FallbackEnabled
	}
	return cfg.FallbackEnabled
}

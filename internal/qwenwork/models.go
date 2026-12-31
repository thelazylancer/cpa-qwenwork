package qwenwork

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	chatModesPath         = "/api/desktop/chat-modes"
	legacyModelsPath      = "/algo/api/v2/model/list?Encode=1"
	modelCatalogTTL       = 15 * time.Minute
	formatOpenAIChat      = "openai/chat-completions"
	formatAnthropic       = "anthropic/messages"
	formatOpenAIResponses = "openai/responses"
)

// ModelMeta describes a single QwenWork model discovered from upstream or static fallback.
type ModelMeta struct {
	ID              string         `json:"id"`
	DisplayName     string         `json:"display_name"`
	Description     string         `json:"description,omitempty"`
	Format          string         `json:"format"` // "openai/chat-completions" | "anthropic/messages" | "openai/responses"
	PriceFactor     float64        `json:"price_factor"`
	Free            bool           `json:"free"`
	Vision          bool           `json:"vision"`
	Reasoning       bool           `json:"reasoning"`
	ContextLength   int64          `json:"context_length"`
	MaxOutputTokens int64          `json:"max_output_tokens,omitempty"`
	ModelParams     map[string]any `json:"model_params,omitempty"`
	Badges          []string       `json:"badges,omitempty"`
	AliasOf         string         `json:"alias_of,omitempty"`
}

type cachedCatalog struct {
	Models    []ModelMeta
	FetchedAt time.Time
}

var staticCNModels = []ModelMeta{
	{ID: "deepseek-flash", DisplayName: "DeepSeek-V4.1-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen3.8-flash", DisplayName: "Qwen3.8-Flash", Format: formatOpenAIChat, PriceFactor: 0.1, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen4-max", DisplayName: "Qwen4-Max", Format: formatAnthropic, PriceFactor: 1.4, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen3.8-max", DisplayName: "Qwen3.8-Max", Format: formatOpenAIChat, PriceFactor: 1.9, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "minimax-m4", DisplayName: "MiniMax-M4", Format: formatAnthropic, PriceFactor: 0.72, Vision: true, Reasoning: true, ContextLength: 500000},
	{ID: "minimax-m3.1-flash", DisplayName: "MiniMax-M3.1-Flash", Format: formatAnthropic, PriceFactor: 0.8, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.4", DisplayName: "GLM-5.4", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.3", DisplayName: "GLM-5.3", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: false, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.3-flash", DisplayName: "GLM-5.3-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "kimi-k3.1-pro", DisplayName: "Kimi-K3.1-Pro", Format: formatOpenAIChat, PriceFactor: 2.6, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "kimi-k3.2-flash", DisplayName: "Kimi-K3.2-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "step-5", DisplayName: "Step-5", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "ling-3.1-flash", DisplayName: "Ling-3.1-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: false, Reasoning: true, ContextLength: 1000000},
	{ID: "deepseek-v4-pro", DisplayName: "DeepSeek-V4-Pro", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: false, Reasoning: true, ContextLength: 1000000},
}

var staticIntlModels = []ModelMeta{
	{ID: "deepseek-flash", DisplayName: "DeepSeek-V4.1-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen3.8-flash", DisplayName: "Qwen3.8-Flash", Format: formatOpenAIChat, PriceFactor: 0.1, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "gpt-6.1-sol", DisplayName: "GPT-6.1-Sol", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen4-max", DisplayName: "Qwen4-Max", Format: formatAnthropic, PriceFactor: 1.4, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "qwen3.8-max", DisplayName: "Qwen3.8-Max", Format: formatOpenAIChat, PriceFactor: 1.9, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "minimax-m4", DisplayName: "MiniMax-M4", Format: formatAnthropic, PriceFactor: 0.72, Vision: true, Reasoning: true, ContextLength: 500000},
	{ID: "minimax-m3.1-flash", DisplayName: "MiniMax-M3.1-Flash", Format: formatAnthropic, PriceFactor: 0.8, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.4", DisplayName: "GLM-5.4", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.3", DisplayName: "GLM-5.3", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: false, Reasoning: true, ContextLength: 1000000},
	{ID: "glm-5.3-flash", DisplayName: "GLM-5.3-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "kimi-k3.1-pro", DisplayName: "Kimi-K3.1-Pro", Format: formatOpenAIChat, PriceFactor: 2.6, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "kimi-k3.2-flash", DisplayName: "Kimi-K3.2-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "step-5", DisplayName: "Step-5", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: true, Reasoning: true, ContextLength: 1000000},
	{ID: "ling-3.1-flash", DisplayName: "Ling-3.1-Flash", Format: formatOpenAIChat, PriceFactor: 0.2, Vision: false, Reasoning: true, ContextLength: 1000000},
	{ID: "deepseek-v4-pro", DisplayName: "DeepSeek-V4-Pro", Format: formatOpenAIChat, PriceFactor: 1.0, Vision: false, Reasoning: true, ContextLength: 1000000},
}

func staticModelsForSite(site SiteProfile) []ModelMeta {
	if site.ProviderID == ProviderIntl {
		return append([]ModelMeta(nil), staticIntlModels...)
	}
	return append([]ModelMeta(nil), staticCNModels...)
}

type rawChatModeBadge struct {
	Kind   string            `json:"kind"`
	Labels map[string]string `json:"labels"`
}

type rawChatModeItem struct {
	Key                 string             `json:"key"`
	Enable              *bool              `json:"enable"`
	Format              string             `json:"format"`
	PriceFactor         *float64           `json:"price_factor"`
	ShowZeroPriceFactor bool               `json:"show_zero_price_factor"`
	IsVL                bool               `json:"is_vl"`
	Vision              bool               `json:"vision"`
	IsReasoning         bool               `json:"is_reasoning"`
	ThinkingConfig      *struct {
		Enabled bool `json:"enabled"`
	} `json:"thinking_config"`
	MaxInputTokens      int64              `json:"max_input_tokens"`
	MaxOutputTokens     int64              `json:"max_output_tokens"`
	ModelParams         map[string]any     `json:"model_params"`
	Badges              []rawChatModeBadge `json:"badges"`
	I18n                struct {
		DisplayName map[string]string `json:"display_name"`
		Description map[string]string `json:"description"`
	} `json:"i18n"`
}

func normalizeCatalogFormat(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", formatOpenAIChat, "openai", "chat-completions", "openai/chat":
		return formatOpenAIChat, true
	case formatAnthropic, "anthropic", "claude", "messages":
		return formatAnthropic, true
	case formatOpenAIResponses, "openai-responses", "openai-response", "responses":
		return formatOpenAIResponses, true
	default:
		return "", false
	}
}

// ParseChatModesCatalog parses /api/desktop/chat-modes (schema v2) into normalized ModelMeta entries.
func ParseChatModesCatalog(body []byte) []ModelMeta {
	return ParseChatModesCatalogForSite(body, SiteCN)
}

func mergeServerModelRaw(raw map[string]json.RawMessage) map[string]json.RawMessage {
	merged := make(map[string]json.RawMessage, len(raw))
	for _, nestedKey := range []string{"server_model", "serverModel"} {
		nb := bytes.TrimSpace(raw[nestedKey])
		if len(nb) > 0 && nb[0] == '{' {
			var sub map[string]json.RawMessage
			if json.Unmarshal(nb, &sub) == nil {
				for k, v := range sub {
					if len(bytes.TrimSpace(v)) > 0 && string(bytes.TrimSpace(v)) != "null" {
						merged[k] = v
					}
				}
			}
		}
	}
	for k, v := range raw {
		tv := bytes.TrimSpace(v)
		if len(tv) > 0 && string(tv) != "null" {
			merged[k] = v
		}
	}
	return merged
}

// ParseChatModesCatalogForSite parses /api/desktop/chat-modes (schema v2) with
// server_model merging, vision alias / thinking_config.enabled fallbacks, and
// site-specific capability overrides (e.g. intl deepseek-flash supports images).
func ParseChatModesCatalogForSite(body []byte, site SiteProfile) []ModelMeta {
	var env struct {
		Catalog []json.RawMessage `json:"catalog"`
	}
	if json.Unmarshal(body, &env) != nil || len(env.Catalog) == 0 {
		return nil
	}
	// Deduplicate by key; prefer frontier/specific display name over generic routing tier labels.
	order := make([]string, 0, len(env.Catalog))
	byKey := make(map[string]ModelMeta, len(env.Catalog))
	for _, entryRaw := range env.Catalog {
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(entryRaw, &rawMap) != nil || rawMap == nil {
			continue
		}
		mergedRaw, err := json.Marshal(mergeServerModelRaw(rawMap))
		if err != nil {
			continue
		}
		var it rawChatModeItem
		if json.Unmarshal(mergedRaw, &it) != nil {
			continue
		}
		key := strings.TrimSpace(it.Key)
		if key == "" || key == "auto" || key == "default" {
			continue
		}
		if it.Enable != nil && !*it.Enable {
			continue
		}
		fmtNorm, ok := normalizeCatalogFormat(it.Format)
		if !ok {
			continue
		}
		ctxLen := it.MaxInputTokens
		if ctxLen <= 0 {
			ctxLen = 131072
		}
		pf := 1.0
		if it.PriceFactor != nil {
			pf = *it.PriceFactor
		}
		isFree := it.ShowZeroPriceFactor || (it.PriceFactor != nil && *it.PriceFactor == 0)
		vision := it.IsVL || it.Vision
		if site.ProviderID == ProviderIntl && strings.EqualFold(key, "deepseek-flash") {
			vision = true
		}
		reasoning := it.IsReasoning || (it.ThinkingConfig != nil && it.ThinkingConfig.Enabled)
		name := firstNonEmpty(it.I18n.DisplayName["en"], it.I18n.DisplayName["zh"], key)
		desc := firstNonEmpty(it.I18n.Description["en"], it.I18n.Description["zh"])
		badges := make([]string, 0, len(it.Badges))
		for _, b := range it.Badges {
			if lbl := firstNonEmpty(b.Labels["en"], b.Labels["zh"], b.Kind); lbl != "" {
				badges = append(badges, lbl)
			}
		}
		var modelParams map[string]any
		if len(it.ModelParams) > 0 {
			modelParams = deepCopyValue(it.ModelParams).(map[string]any)
		}
		meta := ModelMeta{
			ID:              key,
			DisplayName:     name,
			Description:     strings.TrimSpace(desc),
			Format:          fmtNorm,
			PriceFactor:     pf,
			Free:            isFree,
			Vision:          vision,
			Reasoning:       reasoning,
			ContextLength:   ctxLen,
			MaxOutputTokens: it.MaxOutputTokens,
			ModelParams:     modelParams,
			Badges:          badges,
		}
		if existing, exists := byKey[key]; exists {
			// Replace generic tier name ("Standard"/"Pro"/"Flagship") with specific model name
			if isGenericTierLabel(existing.DisplayName) && !isGenericTierLabel(meta.DisplayName) {
				if meta.PriceFactor > existing.PriceFactor && existing.PriceFactor > 0 {
					meta.PriceFactor = existing.PriceFactor
				}
				byKey[key] = meta
			}
			continue
		}
		order = append(order, key)
		byKey[key] = meta
	}
	out := make([]ModelMeta, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out
}

func isGenericTierLabel(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "standard", "pro", "flagship", "标准", "高级", "旗舰":
		return true
	default:
		return false
	}
}

func parseLegacyModelList(body []byte) []ModelMeta {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil || len(raw) == 0 {
		return nil
	}
	sceneRaw := raw[cosyScene]
	if len(sceneRaw) == 0 && len(raw["data"]) > 0 {
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw["data"], &nested) == nil {
			sceneRaw = nested[cosyScene]
		}
	}
	if len(sceneRaw) == 0 {
		return nil
	}
	var entries []struct {
		Key            string   `json:"key"`
		DisplayName    string   `json:"display_name"`
		Name           string   `json:"name"`
		Description    string   `json:"description"`
		PriceFactor    *float64 `json:"price_factor"`
		IsVL           bool     `json:"is_vl"`
		IsReasoning    bool     `json:"is_reasoning"`
		MaxInputTokens int64    `json:"max_input_tokens"`
		ContextWindow  int64    `json:"context_window"`
	}
	if json.Unmarshal(sceneRaw, &entries) != nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]ModelMeta, 0, len(entries))
	for _, e := range entries {
		k := strings.TrimSpace(e.Key)
		if k == "" || k == "auto" || k == "default" || seen[k] {
			continue
		}
		seen[k] = true
		ctxLen := e.MaxInputTokens
		if ctxLen <= 0 {
			ctxLen = e.ContextWindow
		}
		if ctxLen <= 0 {
			ctxLen = 131072
		}
		pf := 1.0
		if e.PriceFactor != nil {
			pf = *e.PriceFactor
		}
		out = append(out, ModelMeta{
			ID:            k,
			DisplayName:   firstNonEmpty(e.DisplayName, e.Name, k),
			Description:   strings.TrimSpace(e.Description),
			Format:        formatOpenAIChat,
			PriceFactor:   pf,
			Free:          e.PriceFactor != nil && *e.PriceFactor == 0,
			Vision:        e.IsVL,
			Reasoning:     e.IsReasoning,
			ContextLength: ctxLen,
		})
	}
	return out
}

func mergeModelMetas(primary, secondary []ModelMeta) []ModelMeta {
	seen := map[string]bool{}
	out := make([]ModelMeta, 0, len(primary)+len(secondary))
	for _, m := range primary {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	for _, m := range secondary {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	return out
}

func (s *Service) discoverModels(callbackID string, cred ResolvedCredential) []ModelMeta {
	fallback := staticModelsForSite(cred.Site)
	if s.RPC == nil || strings.TrimSpace(callbackID) == "" {
		return fallback
	}
	key := cred.cacheKey()
	now := s.now()

	s.mu.Lock()
	if cached, ok := s.modelCache[key]; ok && now.Sub(cached.FetchedAt) < modelCatalogTTL && len(cached.Models) > 0 {
		out := append([]ModelMeta(nil), cached.Models...)
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	var primary []ModelMeta
	if resp, err := s.doHTTP(callbackID, http.MethodGet, cred.Origin+chatModesPath, desktopHeadersForSite(cred.Site, cred.Token), nil); err == nil && resp.StatusCode == http.StatusOK {
		primary = ParseChatModesCatalogForSite(resp.Body, cred.Site)
	}

	var secondary []ModelMeta
	if len(primary) == 0 {
		target := cred.Origin + legacyModelsPath
		if h, err := buildCosyHeaders(target, cred, "", now.Unix()); err == nil {
			if resp, err := s.doHTTP(callbackID, http.MethodGet, target, h, nil); err == nil && resp.StatusCode == http.StatusOK {
				secondary = parseLegacyModelList(resp.Body)
			}
		}
	}

	merged := mergeModelMetas(primary, secondary)
	if len(merged) == 0 {
		return fallback
	}

	s.mu.Lock()
	s.modelCache[key] = cachedCatalog{
		Models:    append([]ModelMeta(nil), merged...),
		FetchedAt: now,
	}
	for _, m := range merged {
		s.knownModels[cred.Provider+":"+m.ID] = m
	}
	s.mu.Unlock()
	return merged
}

func (s *Service) lookupModelMeta(provider, modelID string) ModelMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.knownModels[provider+":"+modelID]; ok {
		return m
	}
	for _, m := range staticIntlModels {
		if m.ID == modelID {
			return m
		}
	}
	for _, m := range staticCNModels {
		if m.ID == modelID {
			return m
		}
	}
	return ModelMeta{
		ID:            modelID,
		DisplayName:   modelID,
		Format:        formatOpenAIChat,
		Reasoning:     true,
		ContextLength: 131072,
	}
}

func (s *Service) lookupUpstreamFormat(provider, modelID string) string {
	meta := s.lookupModelMeta(provider, modelID)
	if meta.Format != "" {
		return meta.Format
	}
	return formatOpenAIChat
}

func applyAliases(defs []ModelMeta, aliases map[string]string) []ModelMeta {
	if len(aliases) == 0 {
		return defs
	}
	byID := make(map[string]ModelMeta, len(defs))
	for _, d := range defs {
		byID[d.ID] = d
	}
	out := append([]ModelMeta(nil), defs...)
	for alias, target := range aliases {
		if _, exists := byID[alias]; exists {
			continue
		}
		if base, ok := byID[target]; ok {
			copyMeta := base
			copyMeta.ID = alias
			copyMeta.AliasOf = target
			out = append(out, copyMeta)
			byID[alias] = copyMeta
		}
	}
	return out
}

func buildModelInfos(defs []ModelMeta, prefix, owner string) []pluginapi.ModelInfo {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	owner = firstNonEmpty(owner, ProviderCN)
	out := make([]pluginapi.ModelInfo, 0, len(defs))
	for _, m := range defs {
		id := m.ID
		if prefix != "" && m.AliasOf == "" {
			id = prefix + "/" + m.ID
		}
		mods := []string{"text"}
		if m.Vision {
			mods = append(mods, "image")
		}
		ctxLen := m.ContextLength
		if ctxLen <= 0 {
			ctxLen = 131072
		}
		outLimit := m.MaxOutputTokens
		if outLimit <= 0 {
			outLimit = 32768
		}
		out = append(out, pluginapi.ModelInfo{
			ID:                         id,
			Object:                     "model",
			OwnedBy:                    owner,
			Type:                       "chat",
			DisplayName:                firstNonEmpty(m.DisplayName, m.ID),
			Name:                       m.ID,
			Description:                m.Description,
			InputTokenLimit:            ctxLen,
			OutputTokenLimit:           outLimit,
			ContextLength:              ctxLen,
			MaxCompletionTokens:        outLimit,
			SupportedGenerationMethods: []string{"chat"},
			SupportedParameters:        []string{"temperature", "top_p", "max_tokens", "stream", "tools", "tool_choice"},
			SupportedInputModalities:   mods,
			SupportedOutputModalities:  []string{"text"},
		})
	}
	return out
}

func modelMatchesRule(m pluginapi.ModelInfo, rule string) bool {
	r := strings.TrimSpace(rule)
	if r == "" {
		return false
	}
	for _, cand := range []string{m.ID, m.Name} {
		if cand == "" {
			continue
		}
		if strings.EqualFold(cand, r) {
			return true
		}
		if matched, err := path.Match(strings.ToLower(r), strings.ToLower(cand)); err == nil && matched {
			return true
		}
	}
	return false
}

func modelMatchesAnyRule(m pluginapi.ModelInfo, rules []string) bool {
	for _, r := range rules {
		if modelMatchesRule(m, r) {
			return true
		}
	}
	return false
}

func (s *Service) modelsForAuth(req pluginapi.AuthModelRequest, callbackID string) (pluginapi.ModelResponse, error) {
	var doc CredentialFile
	if len(req.StorageJSON) > 0 {
		_ = json.Unmarshal(req.StorageJSON, &doc)
	}
	site := resolveSiteFromDoc(doc, req.AuthProvider)
	metadataDisabled, _ := req.Metadata["disabled"].(bool)
	if doc.Disabled || metadataDisabled {
		return pluginapi.ModelResponse{Provider: site.ProviderID, Models: []pluginapi.ModelInfo{}}, nil
	}

	defs := staticModelsForSite(site)
	if cred, err := s.resolveCredential(req.StorageJSON, site.ProviderID); err == nil {
		defs = s.discoverModels(callbackID, cred)
	}

	cfg := s.getConfig()
	defs = applyAliases(defs, cfg.ModelAliases)

	rules := make([]string, 0, len(cfg.DisabledModels)+len(doc.ExcludedModels)+8)
	rules = append(rules, cfg.DisabledModels...)
	rules = append(rules, req.Host.ExcludedModels[site.ProviderID]...)
	rules = append(rules, doc.ExcludedModels...)

	all := buildModelInfos(defs, cfg.ModelPrefix, site.ProviderID)
	filtered := make([]pluginapi.ModelInfo, 0, len(all))
	for _, m := range all {
		if !modelMatchesAnyRule(m, rules) {
			filtered = append(filtered, m)
		}
	}
	return pluginapi.ModelResponse{Provider: site.ProviderID, Models: filtered}, nil
}

// parseModelAndEffort strips optional prefix and "@<effort>" suffix, then resolves configured aliases.
func parseModelAndEffort(rawModel, prefix string, aliases map[string]string) (displayModel, upstreamModel, suffixEffort string) {
	m := strings.TrimSpace(rawModel)
	if prefix != "" && strings.HasPrefix(m, prefix+"/") {
		m = strings.TrimPrefix(m, prefix+"/")
	}
	if idx := strings.LastIndex(m, "@"); idx > 0 {
		cand := strings.ToLower(strings.TrimSpace(m[idx+1:]))
		if isValidEffort(cand) {
			suffixEffort = cand
			m = strings.TrimSpace(m[:idx])
		}
	}
	displayModel = m
	upstreamModel = m
	if target, ok := aliases[m]; ok && strings.TrimSpace(target) != "" {
		upstreamModel = strings.TrimSpace(target)
	}
	return displayModel, upstreamModel, suffixEffort
}

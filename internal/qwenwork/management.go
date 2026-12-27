package qwenwork

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed assets/icon.svg
var pluginIconSVG []byte

//go:embed assets/panel.html
var panelHTML []byte

var pluginLogoDataURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(pluginIconSVG)

const (
	routeStatus         = ManagementBasePath + "/status"
	routeDashboard      = ManagementBasePath + "/dashboard"
	routeSettings       = ManagementBasePath + "/settings"
	routeModels         = ManagementBasePath + "/models"
	routeWalletsRefresh = ManagementBasePath + "/wallets/refresh"
	routeAccountPatch   = ManagementBasePath + "/accounts/patch"
	routeLoginStart     = ManagementBasePath + "/login/start"
	routeLoginPoll      = ManagementBasePath + "/login/poll"
	routeLoginPAT       = ManagementBasePath + "/login/pat"
	routeAccountPing    = ManagementBasePath + "/accounts/ping"
	routeIdentities     = ManagementBasePath + "/accounts/identities"
	routeSwitchIdentity = ManagementBasePath + "/accounts/switch-identity"
	routeCooldownsClear = ManagementBasePath + "/cooldowns/clear"
	routeTransferExport = ManagementBasePath + "/transfer/export"
	routeTransferImport = ManagementBasePath + "/transfer/import"
	routePanel          = ResourceBasePath + "/panel"
	routeIcon           = ResourceBasePath + "/icon.svg"
)

func (s *Service) managementRoutes() map[string]any {
	return map[string]any{
		"routes": []map[string]any{
			{"method": "GET", "path": routeStatus},
			{"method": "GET", "path": routeDashboard},
			{"method": "GET", "path": routeSettings},
			{"method": "PUT", "path": routeSettings},
			{"method": "GET", "path": routeModels},
			{"method": "POST", "path": routeWalletsRefresh},
			{"method": "POST", "path": routeAccountPatch},
			{"method": "POST", "path": routeAccountPing},
			{"method": "POST", "path": routeIdentities},
			{"method": "POST", "path": routeSwitchIdentity},
			{"method": "POST", "path": routeCooldownsClear},
			{"method": "POST", "path": routeLoginStart},
			{"method": "GET", "path": routeLoginPoll},
			{"method": "POST", "path": routeLoginPAT},
			{"method": "POST", "path": routeTransferExport},
			{"method": "POST", "path": routeTransferImport},
		},
		"resources": []map[string]any{
			{
				"path":        "/panel",
				"menu":        "CPA QwenWork",
				"description": "QwenWork 双区多账号池、每日积分保护、模型开关与别名总控面板",
			},
			{
				"path":        "/icon.svg",
				"menu":        "",
				"description": "CPA QwenWork icon",
			},
		},
	}
}

func jsonResponse(status int, v any) pluginapi.ManagementResponse {
	b, _ := json.Marshal(v)
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":  {"application/json; charset=utf-8"},
			"Cache-Control": {"no-store"},
		},
		Body: b,
	}
}

func (s *Service) handleManagement(req pluginapi.ManagementRequest, callbackID string) (pluginapi.ManagementResponse, error) {
	switch req.Path {
	case routeIcon:
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":  {"image/svg+xml"},
				"Cache-Control": {"public, max-age=86400"},
			},
			Body: append([]byte(nil), pluginIconSVG...),
		}, nil

	case routePanel:
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":  {"text/html; charset=utf-8"},
				"Cache-Control": {"no-cache"},
			},
			Body: append([]byte(nil), panelHTML...),
		}, nil

	case routeStatus:
		return jsonResponse(http.StatusOK, map[string]any{
			"id":             PluginID,
			"name":           PluginName,
			"version":        s.version,
			"abi_version":    pluginabi.ABIVersion,
			"schema_version": pluginabi.SchemaVersion,
			"providers":      SupportedProviders(),
		}), nil

	case routeDashboard:
		return jsonResponse(http.StatusOK, s.buildDashboardSnapshot()), nil

	case routeModels:
		return jsonResponse(http.StatusOK, s.buildModelCatalogSnapshot()), nil

	case routeSettings:
		if req.Method == http.MethodGet {
			return jsonResponse(http.StatusOK, s.getConfig()), nil
		}
		if req.Method == http.MethodPut {
			var incoming RuntimeConfig
			if err := json.Unmarshal(req.Body, &incoming); err != nil {
				return jsonResponse(http.StatusBadRequest, map[string]string{"error": "invalid settings JSON"}), nil
			}
			if err := s.saveRuntimeConfig(incoming); err != nil {
				return jsonResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"status":   "ok",
				"settings": s.getConfig(),
			}), nil
		}
		return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil

	case routeWalletsRefresh:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		refreshed, failed, errs := s.refreshAllPoolWallets(callbackID)
		return jsonResponse(http.StatusOK, map[string]any{
			"status":    "ok",
			"refreshed": refreshed,
			"failed":    failed,
			"errors":    errs,
		}), nil

	case routeAccountPatch:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AuthIndex  string         `json:"auth_index"`
			AccountKey string         `json:"account_key"`
			Disabled   *bool          `json:"disabled"`
			Priority   *int           `json:"priority"`
			ProxyURL   *string        `json:"proxy_url"`
			Policy     *AccountPolicy `json:"policy"`
			ClearPol   bool           `json:"clear_policy"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "invalid patch JSON"}), nil
		}
		if body.AuthIndex != "" && (body.Disabled != nil || body.Priority != nil || body.ProxyURL != nil) {
			if err := s.patchHostAuthFields(body.AuthIndex, body.Disabled, body.Priority, body.ProxyURL); err != nil {
				return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()}), nil
			}
		}
		if body.AccountKey != "" && (body.Policy != nil || body.ClearPol) {
			cfg := s.getConfig()
			if cfg.AccountOverrides == nil {
				cfg.AccountOverrides = map[string]AccountPolicy{}
			}
			if body.ClearPol {
				delete(cfg.AccountOverrides, body.AccountKey)
			} else if body.Policy != nil {
				cfg.AccountOverrides[body.AccountKey] = *body.Policy
			}
			if err := s.saveRuntimeConfig(cfg); err != nil {
				return jsonResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
			}
		}
		return jsonResponse(http.StatusOK, map[string]any{"status": "ok"}), nil

	case routeLoginStart:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			Provider string `json:"provider"`
		}
		_ = json.Unmarshal(req.Body, &body)
		provider := firstNonEmpty(body.Provider, ProviderIntl)
		res, err := s.startLogin(pluginapi.AuthLoginStartRequest{Provider: provider})
		if err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": err.Error()}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"provider":   res.Provider,
			"state":      res.State,
			"url":        res.URL,
			"expires_at": res.ExpiresAt,
		}), nil

	case routeLoginPoll:
		if req.Method != http.MethodGet {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "GET required"}), nil
		}
		state := ""
		if vals := req.Query["state"]; len(vals) > 0 {
			state = strings.TrimSpace(vals[0])
		}
		if state == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "missing state query parameter"}), nil
		}
		res, err := s.pollLogin(pluginapi.AuthLoginPollRequest{State: state}, callbackID)
		if err != nil {
			return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()}), nil
		}
		if res.Status == pluginapi.AuthLoginStatusSuccess && len(res.Auth.StorageJSON) > 0 {
			if saveErr := s.hostSaveAuth(res.Auth.FileName, res.Auth.StorageJSON); saveErr != nil {
				return jsonResponse(http.StatusBadGateway, map[string]any{
					"status": "error",
					"error":  "login succeeded but host save failed: " + saveErr.Error(),
				}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"status":    "success",
				"provider":  res.Auth.Provider,
				"label":     res.Auth.Label,
				"file_name": res.Auth.FileName,
			}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"status":  string(res.Status),
			"message": res.Message,
		}), nil

	case routeLoginPAT:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			Provider      string `json:"provider"`
			PersonalToken string `json:"personal_token"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "invalid PAT JSON"}), nil
		}
		doc, fileName, err := s.exchangePersonalAccessToken(callbackID, body.Provider, body.PersonalToken)
		if err != nil {
			abiErr := asABIError(err)
			return jsonResponse(abiErr.HTTPStatus, map[string]string{"error": abiErr.Message}), nil
		}
		rawDoc, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return jsonResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()}), nil
		}
		if err := s.hostSaveAuth(fileName, rawDoc); err != nil {
			return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"status":    "success",
			"provider":  doc.Provider,
			"label":     doc.Label,
			"file_name": fileName,
		}), nil

	case routeAccountPing:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AuthIndex string `json:"auth_index"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil || strings.TrimSpace(body.AuthIndex) == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "auth_index required"}), nil
		}
		lat, status, detail, err := s.pingAccount(callbackID, strings.TrimSpace(body.AuthIndex))
		if err != nil {
			return jsonResponse(http.StatusOK, map[string]any{
				"ok":         false,
				"latency_ms": lat,
				"status":     status,
				"detail":     detail,
			}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"ok":         status >= 200 && status < 300,
			"latency_ms": lat,
			"status":     status,
			"detail":     detail,
		}), nil

	case routeIdentities:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AuthIndex string `json:"auth_index"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil || strings.TrimSpace(body.AuthIndex) == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "auth_index required"}), nil
		}
		rec, err := s.hostGetAuth(strings.TrimSpace(body.AuthIndex))
		if err != nil {
			return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()}), nil
		}
		cred, err := s.resolveCredential(rec.JSON, "")
		if err != nil {
			abiErr := asABIError(err)
			return jsonResponse(abiErr.HTTPStatus, map[string]string{"error": abiErr.Message}), nil
		}
		items, err := s.fetchAuthIdentities(callbackID, cred)
		if err != nil {
			abiErr := asABIError(err)
			return jsonResponse(abiErr.HTTPStatus, map[string]string{"error": abiErr.Message}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{"identities": items}), nil

	case routeSwitchIdentity:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AuthIndex string `json:"auth_index"`
			Target    string `json:"target"`
			OrgID     string `json:"org_id"`
			TeamID    string `json:"team_id"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil || strings.TrimSpace(body.AuthIndex) == "" {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "auth_index and target required"}), nil
		}
		doc, err := s.switchAuthIdentity(callbackID, strings.TrimSpace(body.AuthIndex), body.Target, body.OrgID, body.TeamID)
		if err != nil {
			abiErr := asABIError(err)
			return jsonResponse(abiErr.HTTPStatus, map[string]string{"error": abiErr.Message}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"status":          "ok",
			"is_biz":          doc.IsBiz,
			"organization_id": doc.OrganizationID,
			"team_id":         doc.TeamID,
			"plan_name":       doc.PlanName,
		}), nil

	case routeCooldownsClear:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AccountKey string `json:"account_key"`
			Model      string `json:"model"`
		}
		_ = json.Unmarshal(req.Body, &body)
		s.clearCooldownEntry(body.AccountKey, body.Model)
		return jsonResponse(http.StatusOK, map[string]any{"status": "ok"}), nil

	case routeTransferExport:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		var body struct {
			AuthIndices []string `json:"auth_indices"`
		}
		_ = json.Unmarshal(req.Body, &body)
		bundle, err := s.exportPoolBundle(body.AuthIndices)
		if err != nil {
			return jsonResponse(http.StatusBadGateway, map[string]string{"error": err.Error()}), nil
		}
		return jsonResponse(http.StatusOK, bundle), nil

	case routeTransferImport:
		if req.Method != http.MethodPost {
			return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "POST required"}), nil
		}
		imported, skipped, errs := s.importPoolBundle(req.Body)
		return jsonResponse(http.StatusOK, map[string]any{
			"status":   "ok",
			"imported": imported,
			"skipped":  skipped,
			"errors":   errs,
		}), nil

	default:
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (s *Service) buildDashboardSnapshot() map[string]any {
	cfg := s.getConfig()
	accounts, listErr := s.buildPoolAccounts()

	s.mu.Lock()
	wallets := make([]WalletSnapshot, 0, len(s.wallets))
	for _, w := range s.wallets {
		wallets = append(wallets, w)
	}
	stats := make([]AccountStats, 0, len(s.stats))
	var totalReq, totalOK int64
	for _, st := range s.stats {
		stats = append(stats, *st)
		totalReq += st.Requests
		totalOK += st.Successes
	}
	events := make([]UsageEvent, len(s.events))
	for i := range s.events {
		events[len(s.events)-1-i] = s.events[i]
	}
	s.mu.Unlock()

	sort.Slice(wallets, func(i, j int) bool { return wallets[i].Label < wallets[j].Label })
	sort.Slice(stats, func(i, j int) bool { return stats[i].Label < stats[j].Label })

	var sumDaily, sumLong, sumMonthly float64
	var activeCount, intlCount, cnCount int
	if listErr == nil && len(accounts) > 0 {
		for _, a := range accounts {
			if !a.Disabled {
				activeCount++
			}
			if a.Provider == ProviderIntl {
				intlCount++
			} else {
				cnCount++
			}
			sumDaily += a.DailyBalance
			sumLong += a.LongtermBal
			sumMonthly += a.MonthlyBalance
		}
	} else {
		for _, w := range wallets {
			sumDaily += w.DailyBalance
			sumLong += w.LongtermBal
			sumMonthly += w.MonthlyBalance
		}
	}

	return map[string]any{
		"version":         s.version,
		"server_time":     s.now().In(cstZone).Format("2006-01-02 15:04:05 MST"),
		"settings":        cfg,
		"account_count":   len(accounts),
		"active_count":    activeCount,
		"intl_count":      intlCount,
		"cn_count":        cnCount,
		"total_requests":  totalReq,
		"total_successes": totalOK,
		"sum_daily":       round2(sumDaily),
		"sum_monthly":     round2(sumMonthly),
		"sum_longterm":    round2(sumLong),
		"accounts":        accounts,
		"wallets":         wallets,
		"stats":           stats,
		"cooldowns":       s.listActiveCooldowns(),
		"recent_events":   events,
	}
}

func (s *Service) buildModelCatalogSnapshot() map[string]any {
	cfg := s.getConfig()
	s.mu.Lock()
	seen := map[string]ModelMeta{}
	for _, m := range staticIntlModels {
		seen[m.ID] = m
	}
	for _, m := range staticCNModels {
		if _, ok := seen[m.ID]; !ok {
			seen[m.ID] = m
		}
	}
	for _, m := range s.knownModels {
		seen[m.ID] = m
	}
	s.mu.Unlock()

	models := make([]ModelMeta, 0, len(seen))
	for _, m := range seen {
		models = append(models, m)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].PriceFactor != models[j].PriceFactor {
			return models[i].PriceFactor < models[j].PriceFactor
		}
		return models[i].ID < models[j].ID
	})
	return map[string]any{
		"models":          models,
		"disabled_models": cfg.DisabledModels,
		"model_aliases":   cfg.ModelAliases,
		"model_efforts":   cfg.ModelEfforts,
	}
}

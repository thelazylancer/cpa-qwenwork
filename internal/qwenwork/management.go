package qwenwork

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed assets/icon.svg
var pluginIconSVG []byte

//go:embed assets/panel.html
var panelHTML []byte

var pluginLogoDataURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(pluginIconSVG)

const (
	routeStatus    = ManagementBasePath + "/status"
	routeDashboard = ManagementBasePath + "/dashboard"
	routeSettings  = ManagementBasePath + "/settings"
	routeModels    = ManagementBasePath + "/models"
	routePanel     = ResourceBasePath + "/panel"
	routeIcon      = ResourceBasePath + "/icon.svg"
)

func (s *Service) managementRoutes() map[string]any {
	return map[string]any{
		"routes": []map[string]any{
			{"method": "GET", "path": routeStatus},
			{"method": "GET", "path": routeDashboard},
			{"method": "GET", "path": routeSettings},
			{"method": "PUT", "path": routeSettings},
			{"method": "GET", "path": routeModels},
		},
		"resources": []map[string]any{
			{
				"path":        "/panel",
				"menu":        "CPA QwenWork",
				"description": "QwenWork 双区账号额度、每日积分保护、模型开关与别名管理面板",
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

func (s *Service) handleManagement(req pluginapi.ManagementRequest, _ string) (pluginapi.ManagementResponse, error) {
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

	default:
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

func (s *Service) buildDashboardSnapshot() map[string]any {
	cfg := s.getConfig()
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

	var sumDaily, sumLong float64
	for _, w := range wallets {
		sumDaily += w.DailyBalance
		sumLong += w.LongtermBal
	}

	return map[string]any{
		"version":         s.version,
		"server_time":     s.now().In(cstZone).Format("2006-01-02 15:04:05 MST"),
		"settings":        cfg,
		"total_requests":  totalReq,
		"total_successes": totalOK,
		"sum_daily":       round2(sumDaily),
		"sum_longterm":    round2(sumLong),
		"wallets":         wallets,
		"stats":           stats,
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

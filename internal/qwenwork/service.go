package qwenwork

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxRecentEvents = 100

// AccountStats tracks live request counters per QwenWork account.
type AccountStats struct {
	AccountKey string `json:"account_key"`
	Label      string `json:"label"`
	Provider   string `json:"provider"`
	Requests   int64  `json:"requests"`
	Successes  int64  `json:"successes"`
	Failures   int64  `json:"failures"`
	LastModel  string `json:"last_model,omitempty"`
	LastStatus string `json:"last_status,omitempty"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

// UsageEvent captures a single request outcome for the CPAMP panel live feed.
type UsageEvent struct {
	Time          string `json:"time"`
	AccountLabel  string `json:"account_label"`
	Provider      string `json:"provider"`
	Requested     string `json:"requested_model"`
	UpstreamModel string `json:"upstream_model"`
	Success       bool   `json:"success"`
	Detail        string `json:"detail"`
}

// Service implements all CPA v8 plugin capabilities for QwenWork CN & International.
type Service struct {
	mu          sync.Mutex
	refreshMu   sync.Mutex
	sessionMu   sync.Mutex
	wg          sync.WaitGroup
	ctx         context.Context
	cancel      context.CancelFunc
	version     string
	cfg         RuntimeConfig
	diskLoaded  bool
	RPC         RPC
	policy      HostPolicy
	Now                 func() time.Time
	randFloat           func() float64
	walletRefreshJitter func() time.Duration
	hostAuthDir         string
	stopping    bool

	streams        map[string]bool
	logins         map[string]*loginSession
	sessions       map[string]*sessionTicket
	sessionFlights map[string]*sessionFlight
	walletFlights  map[string]*walletFlight
	modelCache     map[string]cachedCatalog
	knownModels    map[string]ModelMeta
	spent          map[string]spentRefresh
	wallets        map[string]WalletSnapshot
	cooldowns      map[string]*modelCooldownEntry
	refNames       map[string]bool
	refLess        map[string]bool
	stats          map[string]*AccountStats
	events         []UsageEvent
}

// NewService constructs a ready-to-use QwenWork plugin service.
func NewService(rpc RPC, version string) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		ctx:            ctx,
		cancel:         cancel,
		version:        firstNonEmpty(version, "0.1.0"),
		cfg:            DefaultRuntimeConfig(),
		RPC:            rpc,
		policy:         HostPolicy{},
		streams:        map[string]bool{},
		logins:         map[string]*loginSession{},
		sessions:       map[string]*sessionTicket{},
		sessionFlights: map[string]*sessionFlight{},
		walletFlights:  map[string]*walletFlight{},
		modelCache:     map[string]cachedCatalog{},
		knownModels:    map[string]ModelMeta{},
		spent:          map[string]spentRefresh{},
		wallets:        map[string]WalletSnapshot{},
		cooldowns:      map[string]*modelCooldownEntry{},
		refNames:       map[string]bool{},
		refLess:        map[string]bool{},
		stats:          map[string]*AccountStats{},
		events:         make([]UsageEvent, 0, maxRecentEvents),
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) setHostAuthDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	s.mu.Lock()
	firstTime := s.hostAuthDir == "" && !s.diskLoaded
	s.hostAuthDir = dir
	if firstTime {
		s.diskLoaded = true
	}
	s.mu.Unlock()
	if firstTime {
		s.loadRuntimeConfigFromDisk()
	}
}

func (s *Service) recordEvent(cred ResolvedCredential, requested, upstream string, ok bool, detail string) {
	nowStr := s.now().In(cstZone).Format("15:04:05")
	key := cred.accountKey()
	s.mu.Lock()
	defer s.mu.Unlock()
	st, exists := s.stats[key]
	if !exists {
		st = &AccountStats{
			AccountKey: key,
			Label:      cred.Label,
			Provider:   cred.Provider,
		}
		s.stats[key] = st
	}
	st.Label = cred.Label
	st.Requests++
	if ok {
		st.Successes++
	} else {
		st.Failures++
	}
	st.LastModel = upstream
	st.LastStatus = detail
	st.LastUsedAt = nowStr

	ev := UsageEvent{
		Time:          nowStr,
		AccountLabel:  cred.Label,
		Provider:      cred.Provider,
		Requested:     requested,
		UpstreamModel: upstream,
		Success:       ok,
		Detail:        detail,
	}
	if len(s.events) >= maxRecentEvents {
		copy(s.events, s.events[1:])
		s.events[len(s.events)-1] = ev
	} else {
		s.events = append(s.events, ev)
	}
}

// Shutdown cleanly closes active streams and resets runtime state.
func (s *Service) Shutdown() {
	s.mu.Lock()
	s.stopping = true
	cancel := s.cancel
	active := make([]string, 0, len(s.streams))
	for id := range s.streams {
		active = append(active, id)
	}
	s.streams = map[string]bool{}
	s.logins = map[string]*loginSession{}
	for _, fl := range s.sessionFlights {
		fl.invalidated = true
	}
	s.sessions = map[string]*sessionTicket{}
	s.sessionFlights = map[string]*sessionFlight{}
	s.modelCache = map[string]cachedCatalog{}
	s.spent = map[string]spentRefresh{}
	s.cooldowns = map[string]*modelCooldownEntry{}
	s.refNames = map[string]bool{}
	s.refLess = map[string]bool{}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, id := range active {
		s.closeUpstreamStream(id)
	}
	s.wg.Wait()

	s.mu.Lock()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.stopping = false
	s.mu.Unlock()
}

func (s *Service) registration() map[string]any {
	return map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{
			Name:             PluginName,
			Version:          s.version,
			Author:           PluginAuthor,
			GitHubRepository: PluginGitHubRepo,
			Logo:             pluginLogoDataURI,
			ConfigFields: []pluginapi.ConfigField{
				{Name: "model_prefix", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional prefix for exposed model IDs (e.g. qwenwork)."},
				{Name: "base_url", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional trusted HTTPS MaaS base URL override."},
				{Name: "daily_credit_protection", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Protect long-term credits by pausing account when daily credits hit reserve."},
				{Name: "allowed_hosts", Type: pluginapi.ConfigFieldTypeArray, Description: "Additional trusted HTTPS upstream hostnames."},
			},
		},
		"capabilities": map[string]any{
			"auth_provider":           true,
			"model_provider":          true,
			"executor":                true,
			"executor_model_scope":    pluginapi.ExecutorModelScopeOAuth,
			"executor_input_formats":  []string{"openai", "claude", "openai-response"},
			"executor_output_formats": []string{"openai", "claude", "openai-response"},
			"quota_provider":          true,
			"management_api":          true,
		},
	}
}

// HandleMethod processes a raw C ABI JSON-RPC request and returns a serialized pluginabi.Envelope.
func (s *Service) HandleMethod(method string, payload []byte) ([]byte, bool) {
	v, err := s.Dispatch(method, payload)
	if err != nil {
		raw, _ := json.Marshal(pluginabi.Envelope{OK: false, Error: asABIError(err)})
		return raw, true
	}
	raw, _ := json.Marshal(v)
	out, _ := json.Marshal(pluginabi.Envelope{OK: true, Result: raw})
	return out, false
}

// Dispatch routes a CPA v8 RPC method to the corresponding plugin handler.
func (s *Service) Dispatch(method string, b []byte) (any, error) {
	decode := func(v any) error {
		raw := b
		if len(raw) == 0 {
			raw = []byte("{}")
		}
		if json.Unmarshal(raw, v) != nil {
			return fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: invalid RPC JSON", http.StatusBadRequest)
		}
		return nil
	}

	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var r struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		cfg, err := parseYAMLConfig(r.ConfigYAML)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.cfg = cfg
		s.diskLoaded = false
		s.policy.Allow = append([]string(nil), cfg.AllowedHosts...)
		for _, fl := range s.sessionFlights {
			fl.invalidated = true
		}
		s.sessions = map[string]*sessionTicket{}
		s.sessionFlights = map[string]*sessionFlight{}
		s.modelCache = map[string]cachedCatalog{}
		hasDir := s.hostAuthDir != ""
		s.mu.Unlock()
		if hasDir {
			s.loadRuntimeConfigFromDisk()
		}
		return s.registration(), nil

	case pluginabi.MethodPluginQuiesce, pluginabi.MethodPluginShutdown:
		s.Shutdown()
		return map[string]any{}, nil

	case pluginabi.MethodAuthIdentifier:
		ids := SupportedProviders()
		return map[string]any{
			"identifier":           ProviderCN,
			"identifiers":          ids,
			"credential_providers": ids,
			"entries": []pluginapi.AuthProviderEntry{
				{Identifier: ProviderCN, Name: ProviderCNName, Logo: pluginLogoDataURI},
				{Identifier: ProviderIntl, Name: ProviderIntlName, Logo: pluginLogoDataURI},
			},
		}, nil

	case pluginabi.MethodExecutorIdentifier, pluginabi.MethodQuotaIdentifier:
		ids := SupportedProviders()
		return map[string]any{
			"identifier":           ProviderCN,
			"identifiers":          ids,
			"credential_providers": ids,
		}, nil

	case pluginabi.MethodAuthLoginStart:
		var r struct {
			pluginapi.AuthLoginStartRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.startLogin(r.AuthLoginStartRequest)

	case pluginabi.MethodAuthLoginPoll:
		var r struct {
			pluginapi.AuthLoginPollRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.pollLogin(r.AuthLoginPollRequest, r.Callback)

	case pluginabi.MethodAuthParse:
		var r pluginapi.AuthParseRequest
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.parseAuth(r)

	case pluginabi.MethodAuthRefresh:
		var r struct {
			pluginapi.AuthRefreshRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.refreshAuth(r.AuthRefreshRequest, r.Callback)

	case pluginabi.MethodModelStatic:
		return pluginapi.ModelResponse{Provider: ProviderCN, Models: []pluginapi.ModelInfo{}}, nil

	case pluginabi.MethodModelForAuth:
		var r struct {
			pluginapi.AuthModelRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.modelsForAuth(r.AuthModelRequest, r.Callback)

	case pluginabi.MethodExecutorExecute:
		var r executorRPCRequest
		if err := decode(&r); err != nil {
			return nil, err
		}
		return s.execute(r)

	case pluginabi.MethodExecutorExecuteStream:
		var r executorRPCRequest
		if err := decode(&r); err != nil {
			return nil, err
		}
		return s.executeStream(r)

	case pluginabi.MethodExecutorCountTokens:
		return map[string]any{"tokens": 0}, nil

	case pluginabi.MethodQuotaDescribe:
		return pluginapi.QuotaDescribeResponse{
			SupportedProviders: SupportedProviders(),
			DisplayName:        PluginName,
			SupportsReset:      false,
		}, nil

	case pluginabi.MethodQuotaFetch:
		var r struct {
			pluginapi.QuotaFetchRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		s.setHostAuthDir(r.Host.AuthDir)
		return s.fetchQuota(r.QuotaFetchRequest, r.Callback)

	case pluginabi.MethodQuotaReset:
		return pluginapi.QuotaResetResponse{
			Success: false,
			Message: "QwenWork credits reset on QwenWork's daily/monthly schedule",
		}, nil

	case pluginabi.MethodManagementRegister:
		return s.managementRoutes(), nil

	case pluginabi.MethodManagementHandle:
		var r struct {
			pluginapi.ManagementRequest
			Callback string `json:"host_callback_id"`
		}
		if err := decode(&r); err != nil {
			return nil, err
		}
		return s.handleManagement(r.ManagementRequest, r.Callback)

	default:
		return nil, fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: unsupported operation "+method, http.StatusNotImplemented)
	}
}

package qwenwork

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	PluginID         = "cpa-qwenwork-intl"
	PluginName       = "CPA QwenWork"
	PluginAuthor     = "thelazylancer"
	PluginGitHubRepo = "https://github.com/thelazylancer/cpa-qwenwork"

	ProviderCN       = "qwenwork"
	ProviderCNName   = "QwenWork (CN)"
	ProviderIntl     = "qwenwork-intl"
	ProviderIntlName = "QwenWork Intl"

	OriginCN   = "https://gateway.qwenwork.cn"
	OriginIntl = "https://gateway.qwenwork.ai"

	ClientIDCN      = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"
	RedirectURICN   = "qwenwork-cn://"
	ClientIDIntl    = "cc65e5fc-05bd-4f5d-a4e8-0df19aa3d75a"
	RedirectURIIntl = "qwenwork://"

	ClientVersion  = "2.10.2"
	ReleaseVersion = "2.10.2-26123102"
	ClientBuild    = "26123102"
	UserAgentApp   = "qoderwork/2.10.2"

	IntlClientVersion  = "2.1.0"
	IntlReleaseVersion = "2.1.0-26120204"
	IntlClientBuild    = "26120204"
	IntlUserAgentApp   = "qoderwork/2.1.0"

	ClientPlatform = "win32"
	ClientArch     = "x64"

	MaasEngineUserAgent    = "ai-sdk/provider-utils/4.0.33 runtime/node.js/v22.14.0"
	AnthropicVersionHeader = "2023-06-01"

	RefreshLeadSeconds = 600

	ManagementBasePath = "/v0/management/plugins/" + PluginID
	ResourceBasePath   = "/v0/resource/plugins/" + PluginID
)

// RPC invokes a host callback method exposed by CLIProxyAPI.
type RPC func(method string, payload any) (json.RawMessage, error)

// SiteProfile describes a QwenWork regional deployment (CN or International).
type SiteProfile struct {
	ID             string
	Label          string
	ProviderID     string
	ProviderName   string
	Origin         string
	DeviceClientID string
	DeviceRedirect string
	ClientVersion  string
	ReleaseVersion string
	ClientBuild    string
	UserAgentApp   string
	ClientPlatform string
	ClientArch     string
	Language       string
}

var (
	SiteCN = SiteProfile{
		ID:             "cn",
		Label:          "CN",
		ProviderID:     ProviderCN,
		ProviderName:   ProviderCNName,
		Origin:         OriginCN,
		DeviceClientID: ClientIDCN,
		DeviceRedirect: RedirectURICN,
		ClientVersion:  ClientVersion,
		ReleaseVersion: ReleaseVersion,
		ClientBuild:    ClientBuild,
		UserAgentApp:   UserAgentApp,
		ClientPlatform: ClientPlatform,
		ClientArch:     ClientArch,
		Language:       "zh-CN",
	}
	SiteIntl = SiteProfile{
		ID:             "intl",
		Label:          "Global",
		ProviderID:     ProviderIntl,
		ProviderName:   ProviderIntlName,
		Origin:         OriginIntl,
		DeviceClientID: ClientIDIntl,
		DeviceRedirect: RedirectURIIntl,
		ClientVersion:  IntlClientVersion,
		ReleaseVersion: IntlReleaseVersion,
		ClientBuild:    IntlClientBuild,
		UserAgentApp:   IntlUserAgentApp,
		ClientPlatform: ClientPlatform,
		ClientArch:     ClientArch,
		Language:       "en-US",
	}
)

// SupportedProviders returns all OAuth provider identifiers registered by this plugin.
func SupportedProviders() []string {
	return []string{ProviderCN, ProviderIntl}
}

// SiteForProvider resolves a SiteProfile from a CPA provider identifier.
func SiteForProvider(id string) (SiteProfile, bool) {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case ProviderCN, "cn":
		return SiteCN, true
	case ProviderIntl, "intl", "global":
		return SiteIntl, true
	default:
		return SiteProfile{}, false
	}
}

// SiteForOrigin resolves a SiteProfile from an upstream gateway URL.
func SiteForOrigin(origin string) (SiteProfile, bool) {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Hostname() == "" {
		return SiteProfile{}, false
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "gateway.qwenwork.ai" || strings.HasSuffix(host, ".qwenwork.ai"):
		return SiteIntl, true
	case host == "gateway.qwenwork.cn" || strings.HasSuffix(host, ".qwenwork.cn"):
		return SiteCN, true
	default:
		return SiteProfile{}, false
	}
}

// HostPolicy validates upstream gateway and MaaS base URLs against SSRF and untrusted hosts.
type HostPolicy struct {
	Allow    []string
	LookupIP func(ctx context.Context, host string) ([]net.IP, error)
}

func isOfficialQwenWorkHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	officialSuffixes := []string{
		"qwenwork.cn",
		"qwenwork.ai",
		"dashscope.aliyuncs.com",
		"dashscope-intl.aliyuncs.com",
	}
	for _, suf := range officialSuffixes {
		if h == suf || strings.HasSuffix(h, "."+suf) {
			return true
		}
	}
	return false
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

// ValidateHTTPSBase ensures a URL uses HTTPS, matches trusted hosts, and rejects private/loopback IPs.
func (p HostPolicy) ValidateHTTPSBase(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: upstream URL must be valid HTTPS", http.StatusBadRequest)
	}
	if u.User != nil {
		return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: upstream URL must not contain userinfo", http.StatusBadRequest)
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: IP literals are not allowed as upstream host", http.StatusBadRequest)
	}
	allowed := isOfficialQwenWorkHost(host)
	if !allowed {
		for _, extra := range p.Allow {
			if strings.EqualFold(strings.TrimSpace(extra), host) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: untrusted upstream host: "+host, http.StatusForbidden)
	}
	if p.LookupIP != nil {
		ips, err := p.LookupIP(ctx, host)
		if err == nil {
			for _, ip := range ips {
				if isPrivateOrLocalIP(ip) {
					return "", fault(pluginabi.ErrorCodeRequestScoped, "cpa-qwenwork: upstream host resolved to private IP", http.StatusForbidden)
				}
			}
		}
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

func fault(code, msg string, status int) *pluginabi.Error {
	return &pluginabi.Error{Code: code, Message: msg, HTTPStatus: status}
}

func asABIError(err error) *pluginabi.Error {
	if err == nil {
		return nil
	}
	var abiErr *pluginabi.Error
	if errors.As(err, &abiErr) && abiErr != nil {
		return abiErr
	}
	return &pluginabi.Error{
		Code:       "upstream_error",
		Message:    err.Error(),
		HTTPStatus: http.StatusBadGateway,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (s *Service) doHTTP(callbackID, method, target string, headers http.Header, body []byte) (pluginapi.HTTPResponse, error) {
	var out pluginapi.HTTPResponse
	if s.RPC == nil {
		return out, fault("transport_error", "cpa-qwenwork: host HTTP callback unavailable", http.StatusServiceUnavailable)
	}
	raw, err := s.RPC(pluginabi.MethodHostHTTPDo, map[string]any{
		"host_callback_id": callbackID,
		"request": pluginapi.HTTPRequest{
			Method:  method,
			URL:     target,
			Headers: headers,
			Body:    body,
		},
	})
	if err != nil {
		return out, classifyTransportError(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fault("upstream_error", "cpa-qwenwork: invalid host HTTP response", http.StatusBadGateway)
	}
	return out, nil
}

func classifyTransportError(err error) *pluginabi.Error {
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "context canceled"),
		strings.Contains(text, "client closed"),
		strings.Contains(text, "client disconnected"),
		strings.Contains(text, "broken pipe"),
		strings.Contains(text, "connection reset"):
		return fault("client_closed", "cpa-qwenwork: caller closed request", 499)
	case strings.Contains(text, "deadline exceeded"),
		strings.Contains(text, "timeout"),
		strings.Contains(text, "timed out"):
		return &pluginabi.Error{
			Code:       "upstream_timeout",
			Message:    "cpa-qwenwork: upstream request timed out",
			HTTPStatus: http.StatusGatewayTimeout,
			Retryable:  true,
		}
	default:
		return &pluginabi.Error{
			Code:       "transport_error",
			Message:    "cpa-qwenwork: upstream transport error: " + err.Error(),
			HTTPStatus: http.StatusBadGateway,
			Retryable:  true,
		}
	}
}

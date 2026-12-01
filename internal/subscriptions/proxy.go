package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"localclash/internal/mihomoapi"

	"gopkg.in/yaml.v3"
)

// Discover the running core's ports rather than assuming that a newly rendered
// config has already been loaded. The subscription request itself checks whether
// this proxy can forward traffic; controller readiness alone is not sufficient.
func discoverSubscriptionProxy(ctx context.Context, configPath string, stage func(string, map[string]any) func(error, map[string]any)) *url.URL {
	finish := stage("select_subscription_proxy", map[string]any{"config": configPath})
	client, err := mihomoapi.NewFromConfig(configPath)
	if err != nil {
		finish(nil, map[string]any{"route": "default", "reason": "mihomo_config_unavailable"})
		return nil
	}
	controllerHTTP := subscriptionHTTPClient()
	defer controllerHTTP.CloseIdleConnections()
	// This local controller lookup must not depend on the environment proxy that
	// remains available to the original subscription transport.
	controllerHTTP.Transport.(*http.Transport).Proxy = nil
	client.HTTPClient = controllerHTTP
	response, err := client.Request(ctx, mihomoapi.RequestOptions{Path: "/configs"})
	if err != nil {
		finish(nil, map[string]any{
			"route": "default", "reason": "mihomo_controller_unavailable",
			"cause": safeTransportError(err, Source{URI: "http://" + client.Controller + "/configs"}),
		})
		return nil
	}
	var config struct {
		MixedPort      int      `json:"mixed-port"`
		HTTPPort       int      `json:"port"`
		AllowLAN       bool     `json:"allow-lan"`
		BindAddress    string   `json:"bind-address"`
		Authentication []string `json:"authentication"`
	}
	data, err := json.Marshal(response.JSON)
	if err != nil || json.Unmarshal(data, &config) != nil {
		finish(nil, map[string]any{"route": "default", "reason": "mihomo_proxy_config_invalid"})
		return nil
	}
	port := config.MixedPort
	if port == 0 {
		port = config.HTTPPort
	}
	if port <= 0 || port > 65535 {
		finish(nil, map[string]any{"route": "default", "reason": "mihomo_http_proxy_disabled"})
		return nil
	}
	host := "127.0.0.1"
	if config.AllowLAN {
		switch config.BindAddress {
		case "", "*", "0.0.0.0", "::":
		default:
			host = config.BindAddress
		}
	}
	proxyURL := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port))}
	if len(config.Authentication) > 0 {
		// /configs exposes usernames, not passwords. Only use credentials from
		// this workspace's config that match an active proxy user.
		var local struct {
			Authentication []string `yaml:"authentication"`
		}
		if data, err := os.ReadFile(configPath); err == nil && yaml.Unmarshal(data, &local) == nil {
			for _, credential := range local.Authentication {
				if username, password, ok := strings.Cut(credential, ":"); ok && slices.Contains(config.Authentication, username) {
					proxyURL.User = url.UserPassword(username, password)
					break
				}
			}
		}
	}
	finish(nil, map[string]any{"route": "mihomo_proxy", "proxy": "http://" + proxyURL.Host})
	return proxyURL
}

// Each source owns one transport. Once the preferred path fails, all subsequent
// redirects and Range recovery requests for that source use the original path.
type subscriptionProxyTransport struct {
	preferred     *http.Transport
	fallback      *http.Transport
	source        Source
	stage         func(string, map[string]any) func(error, map[string]any)
	usingFallback bool
}

func (t *subscriptionProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.usingFallback {
		return t.fallback.RoundTrip(req)
	}
	finish := t.stage("subscription_request_route", mergeStageFields(sourceStageFields(t.source), map[string]any{"route": "mihomo_proxy"}))
	response, err := t.preferred.RoundTrip(req.Clone(req.Context()))
	if req.Context().Err() != nil {
		finish(req.Context().Err(), nil)
		return response, err
	}
	proxyFailure := err != nil
	if response != nil {
		switch response.StatusCode {
		case http.StatusProxyAuthRequired, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			proxyFailure = true
		}
	}
	if !proxyFailure {
		finish(nil, map[string]any{"status_code": response.StatusCode})
		return response, nil
	}
	cause := ""
	if err != nil {
		cause = safeTransportError(err, t.source)
	} else {
		cause = fmt.Sprintf("HTTP %d", response.StatusCode)
	}
	if response != nil {
		_ = response.Body.Close()
	}
	t.usingFallback = true
	finish(nil, map[string]any{"route": "default", "fallback": true, "proxy_error": cause})
	response, err = t.fallback.RoundTrip(req)
	if err != nil {
		return response, fmt.Errorf("mihomo proxy unavailable (%s); default transport failed: %w", cause, err)
	}
	return response, nil
}

func (t *subscriptionProxyTransport) CloseIdleConnections() {
	t.preferred.CloseIdleConnections()
	t.fallback.CloseIdleConnections()
}

func subscriptionConnectionRoute(client *http.Client) string {
	if transport, ok := client.Transport.(*subscriptionProxyTransport); ok && !transport.usingFallback {
		return "mihomo_proxy"
	}
	return "default"
}

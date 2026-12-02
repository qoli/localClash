package mihomoapi

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// HTTPProxy resolves the active HTTP listener and its matching local credentials.
func (c *Client) HTTPProxy(ctx context.Context, configPath string) (*url.URL, string, error) {
	response, err := c.Request(ctx, RequestOptions{Path: "/configs"})
	if err != nil {
		return nil, "mihomo_controller_unavailable", err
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
		return nil, "mihomo_proxy_config_invalid", nil
	}
	port := config.MixedPort
	if port == 0 {
		port = config.HTTPPort
	}
	if port <= 0 || port > 65535 {
		return nil, "mihomo_http_proxy_disabled", nil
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
	return proxyURL, "", nil
}

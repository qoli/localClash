package configrender

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"

	"localclash/internal/runtimeprofile"
)

// Resolve the client's gateway from netifd's live LAN addresses. The router's
// default route points at its WAN upstream and cannot identify its LAN DNS.
func resolveRouterLANDNS(profile runtimeprofile.Profile) ([]string, error) {
	data, err := exec.Command("ubus", "call", "network.interface.lan", "status").Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("read OpenWrt LAN gateway: ubus network.interface.lan status: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("read OpenWrt LAN gateway: %w", err)
	}
	nameservers, err := lanDNSNameservers(data)
	if err != nil {
		return nil, err
	}
	dns := profile.Mihomo["dns"].(map[string]any)
	policy := dns["nameserver-policy"].(map[string]any)
	for key, value := range policy {
		var resolved []any
		for _, server := range value.([]any) {
			if server == runtimeprofile.LANGatewayDNSPlaceholder {
				for _, nameserver := range nameservers {
					resolved = append(resolved, nameserver)
				}
			} else {
				resolved = append(resolved, server)
			}
		}
		policy[key] = resolved
	}
	return nameservers, nil
}

func lanDNSNameservers(data []byte) ([]string, error) {
	var status struct {
		Up        bool `json:"up"`
		Addresses []struct {
			Address string `json:"address"`
		} `json:"ipv4-address"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, fmt.Errorf("parse OpenWrt LAN gateway status: %w", err)
	}
	if !status.Up {
		return nil, fmt.Errorf("OpenWrt LAN interface is not up; cannot resolve the LAN DNS gateway")
	}
	var nameservers []string
	seen := map[netip.Addr]bool{}
	for _, entry := range status.Addresses {
		address, err := netip.ParseAddr(entry.Address)
		if err != nil || !address.Is4() || address.IsUnspecified() || address.IsMulticast() {
			return nil, fmt.Errorf("OpenWrt LAN interface has invalid IPv4 gateway %q", entry.Address)
		}
		if !seen[address] {
			nameservers = append(nameservers, address.String()+"#DIRECT")
			seen[address] = true
		}
	}
	if len(nameservers) == 0 {
		return nil, fmt.Errorf("OpenWrt LAN interface has no active IPv4 gateway for local DNS")
	}
	return nameservers, nil
}

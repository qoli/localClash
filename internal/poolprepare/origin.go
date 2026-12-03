package poolprepare

import (
	"context"
	"errors"
	"time"

	"localclash/internal/proxyprobe"
	"localclash/internal/stunprobe"
)

var mainlandOriginServers = []string{
	"stun.chat.bilibili.com:3478",
	"stun.225284.xyz:3478",
}

// Observe the NAT mapping through isolated DIRECT UDP tunnels, never an interface address.
func probeOriginIP(ctx context.Context, proxies []map[string]any, opts Options) (stunprobe.Result, error) {
	names := make([]string, len(mainlandOriginServers))
	for index := range names {
		names[index] = "DIRECT"
	}
	session, err := proxyprobe.Start(ctx, proxies, names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "pool-origin-probe-",
		PacketTargets: mainlandOriginServers,
	})
	if err != nil {
		return stunprobe.Result{}, err
	}
	defer session.Close()
	result, err := stunprobe.Observe(ctx, mainlandOriginServers, 5*time.Second, session.DialPacketContext)
	return result, errors.Join(err, session.Err())
}

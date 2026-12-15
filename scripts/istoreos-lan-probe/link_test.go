package main

import (
	"context"
	"net"
	"testing"

	"github.com/metacubex/gvisor/pkg/tcpip"
	"github.com/metacubex/gvisor/pkg/tcpip/network/ipv4"
	"github.com/metacubex/gvisor/pkg/tcpip/stack"
)

func TestMissingSocketStopsProbe(t *testing.T) {
	t.Chdir(t.TempDir())
	called := false
	err := lan(t.Context(), "absent.sock", func(context.Context, *stack.Stack) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatal("probe attempted to run without the guest LAN socket")
	}
}

func TestClientRoutesUseOnlyTheGuestLAN(t *testing.T) {
	t.Chdir(t.TempDir())
	server, err := net.Listen("unix", "nic.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	err = lan(t.Context(), "nic.sock", func(_ context.Context, s *stack.Stack) error {
		if len(s.NICInfo()) != 1 || len(s.GetRouteTable()) != 2 {
			t.Error("expected exactly one client NIC, one connected route and one default")
		}
		for _, dst := range []string{"192.168.101.1", "223.5.5.5", "1.1.1.1", "192.0.2.1"} {
			route, e := s.FindRoute(0, tcpip.Address{}, ipv4Address(net.ParseIP(dst)), ipv4.ProtocolNumber, false)
			if e != nil {
				t.Errorf("destination %s is unreachable: %s", dst, e)
				continue
			}
			if route.NICID() != 1 || route.LocalAddress().String() != "192.168.101.50" {
				t.Errorf("wrong LAN source for %s", dst)
			}
			if dst != "192.168.101.1" && route.NextHop().String() != "192.168.101.1" {
				t.Errorf("route to %s would bypass the guest", dst)
			}
			route.Release()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

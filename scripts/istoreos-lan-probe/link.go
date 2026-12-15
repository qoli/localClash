// This program runs as an unprivileged native iMac process. Its only
// host-network connection is to the private QEMU Ethernet stream.
package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"

	"github.com/metacubex/gvisor/pkg/buffer"
	"github.com/metacubex/gvisor/pkg/tcpip"
	"github.com/metacubex/gvisor/pkg/tcpip/header"
	"github.com/metacubex/gvisor/pkg/tcpip/link/channel"
	"github.com/metacubex/gvisor/pkg/tcpip/link/ethernet"
	"github.com/metacubex/gvisor/pkg/tcpip/network/arp"
	"github.com/metacubex/gvisor/pkg/tcpip/network/ipv4"
	"github.com/metacubex/gvisor/pkg/tcpip/stack"
	"github.com/metacubex/gvisor/pkg/tcpip/transport/tcp"
	"github.com/metacubex/gvisor/pkg/tcpip/transport/udp"
)

const (
	clientMAC = "\x02\x16\x3e\x1a\xb3\x50"
	routerMAC = "\x02\x16\x3e\x1a\xb3\x21"
	routerIP  = "192.168.101.1"
	clientIP  = "192.168.101.50"
)

func ipv4Address(ip net.IP) tcpip.Address {
	return tcpip.AddrFrom4Slice(ip.To4())
}

func lan(ctx context.Context, socket string, run func(context.Context, *stack.Stack) error) error {
	wire, err := net.Dial("unix", socket)
	if err != nil {
		return err
	}
	defer wire.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	defer s.Destroy()
	link := channel.New(128, 1500+header.EthernetMinimumSize, clientMAC)
	if e := s.CreateNIC(1, ethernet.New(link)); e != nil {
		return fmt.Errorf("create LAN NIC: %s", e)
	}
	addr := tcpip.AddressWithPrefix{Address: ipv4Address(net.ParseIP(clientIP)), PrefixLen: 24}
	if e := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: addr}, stack.AddressProperties{}); e != nil {
		return fmt.Errorf("set LAN address: %s", e)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: addr.Subnet(), NIC: 1},
		{Destination: header.IPv4EmptySubnet, Gateway: ipv4Address(net.ParseIP(routerIP)), NIC: 1},
	})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		defer cancel()
		for {
			var n uint32
			if binary.Read(wire, binary.BigEndian, &n) != nil || n < 14 || n > 65535 {
				return
			}
			frame := make([]byte, n)
			if _, err := io.ReadFull(wire, frame); err != nil {
				return
			}
			// Ignore management traffic and any reply from the slirp backend.
			eth := header.Ethernet(frame)
			if eth.SourceAddress() != routerMAC ||
				(eth.DestinationAddress() != clientMAC && eth.DestinationAddress() != header.EthernetBroadcastAddress) {
				continue
			}
			packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
			link.InjectInbound(0, packet)
			packet.DecRef()
		}
	}()
	go func() {
		defer workers.Done()
		defer cancel()
		for {
			packet := link.ReadContext(ctx)
			if packet == nil {
				return
			}
			view := packet.ToView()
			packet.DecRef()
			frame := binary.BigEndian.AppendUint32(nil, uint32(view.Size()))
			frame = append(frame, view.AsSlice()...)
			view.Release()
			if _, err := wire.Write(frame); err != nil {
				return
			}
		}
	}()
	err = run(ctx, s)
	cancel()
	wire.Close()
	workers.Wait()
	return err
}

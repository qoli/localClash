package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/metacubex/gvisor/pkg/tcpip"
	"github.com/metacubex/gvisor/pkg/tcpip/adapters/gonet"
	"github.com/metacubex/gvisor/pkg/tcpip/network/ipv4"
	"github.com/metacubex/gvisor/pkg/tcpip/stack"
	"golang.org/x/net/dns/dnsmessage"
)

func lookup(ctx context.Context, s *stack.Stack, host string, server net.IP, transport string) (net.IP, error) {
	dest := tcpip.FullAddress{NIC: 1, Addr: ipv4Address(server), Port: 53}
	var conn net.Conn
	var err error
	if transport == "tcp" {
		conn, err = gonet.DialContextTCP(ctx, s, dest, ipv4.ProtocolNumber)
	} else {
		conn, err = gonet.DialUDP(s, nil, &dest, ipv4.ProtocolNumber)
	}
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	var id [2]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	q := dnsmessage.Question{Name: dnsmessage.MustNewName(host + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true}, Questions: []dnsmessage.Question{q}}
	wire, err := query.Pack()
	if err != nil {
		return nil, err
	}
	if transport == "tcp" {
		wire = append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...)
	}
	if _, err := conn.Write(wire); err != nil {
		return nil, err
	}
	var buf []byte
	if transport == "tcp" {
		var length uint16
		if err := binary.Read(conn, binary.BigEndian, &length); err != nil {
			return nil, err
		}
		buf = make([]byte, length)
		_, err = io.ReadFull(conn, buf)
	} else {
		buf = make([]byte, 4096)
		var n int
		n, err = conn.Read(buf)
		buf = buf[:n]
	}
	if err != nil {
		return nil, err
	}
	var answer dnsmessage.Message
	if err := answer.Unpack(buf); err != nil {
		return nil, err
	}
	if !answer.Response || answer.ID != query.ID || answer.RCode != dnsmessage.RCodeSuccess ||
		answer.Truncated || len(answer.Questions) != 1 || answer.Questions[0] != q {
		return nil, fmt.Errorf("invalid DNS response (rcode %v)", answer.RCode)
	}
	for _, rr := range answer.Answers {
		if a, ok := rr.Body.(*dnsmessage.AResource); ok {
			return net.IP(a.A[:]), nil
		}
	}
	return nil, fmt.Errorf("no IPv4 answer for %s", host)
}

func https(ctx context.Context, s *stack.Stack, ip net.IP, host, path string, hold time.Duration) error {
	addr := tcpip.FullAddress{NIC: 1, Addr: ipv4Address(ip), Port: 443}
	raw, err := gonet.DialContextTCP(ctx, s, addr, ipv4.ProtocolNumber)
	if err != nil {
		return err
	}
	defer raw.Close()
	deadline, _ := ctx.Deadline()
	raw.SetDeadline(deadline)
	conn := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	if err := conn.HandshakeContext(ctx); err != nil {
		return err
	}
	defer conn.Close()
	fmt.Printf("tls_verified=true source=%s target=%s\n", raw.LocalAddr(), host)
	// Keep the exact socket visible long enough for a separate controller observer.
	if hold > 0 {
		select {
		case <-time.After(hold):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	req, err := http.NewRequest("GET", "https://"+host+path, nil)
	if err != nil {
		return err
	}
	req.Close = true
	req.Header.Set("Cache-Control", "no-cache")
	if err := req.Write(conn); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil {
		return err
	}
	fmt.Printf("http_status=%d bytes=%d\n", resp.StatusCode, len(body))
	if resp.StatusCode == 204 && len(body) == 0 && host == "www.gstatic.com" {
		return nil
	}
	if resp.StatusCode == 200 && len(body) < 8193 {
		switch host {
		case "223.5.5.5":
			var result struct{ Answer []struct{ Data string } }
			if json.Unmarshal(body, &result) == nil {
				for _, a := range result.Answer {
					if a.Data == "1.1.1.1" || a.Data == "1.0.0.1" {
						return nil
					}
				}
			}
		case "www.cloudflare.com":
			for _, line := range strings.Split(string(body), "\n") {
				if ip, ok := strings.CutPrefix(line, "ip="); ok && net.ParseIP(ip) != nil {
					fmt.Printf("egress_sha256=%x\n", sha256.Sum256([]byte(ip)))
					return nil
				}
			}
		}
	}
	return fmt.Errorf("unexpected response from %s", host)
}

func main() {
	socket := flag.String("socket", ".runtime/istoreos-qemu/lan-client.sock", "private QEMU stream on the iMac")
	probe := flag.String("probe", "dns", "dns, control, gstatic or trace")
	dns := flag.String("dns", routerIP, "guest DNS or public IPv4 resolver")
	transport := flag.String("transport", "udp", "DNS transport (udp or tcp)")
	timeout := flag.Duration("timeout", 15*time.Second, "whole request deadline")
	hold := flag.Duration("hold", 0, "pause after TLS handshake for independent observation")
	flag.Parse()
	server := net.ParseIP(*dns).To4()
	if server == nil || (*transport != "udp" && *transport != "tcp") || *timeout <= 0 || *hold < 0 || *hold >= *timeout {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	fmt.Printf("probe=%s client=%s gateway=%s dns=%s/%s\n", *probe, clientIP, routerIP, server, *transport)
	err := lan(ctx, *socket, func(ctx context.Context, s *stack.Stack) error {
		var host, path string
		switch *probe {
		case "control":
			return https(ctx, s, net.ParseIP("223.5.5.5"), "223.5.5.5", "/resolve?name=one.one.one.one&type=A", *hold)
		case "dns":
			host = "one.one.one.one"
		case "gstatic":
			host, path = "www.gstatic.com", "/generate_204"
		case "trace":
			host, path = "www.cloudflare.com", "/cdn-cgi/trace"
		default:
			return fmt.Errorf("unknown probe %q", *probe)
		}
		ip, err := lookup(ctx, s, host, server, *transport)
		if err != nil {
			return fmt.Errorf("DNS: %w", err)
		}
		fmt.Printf("answer=%s\n", ip)
		if *probe == "dns" {
			if ip.String() != "1.1.1.1" && ip.String() != "1.0.0.1" {
				return fmt.Errorf("unexpected DNS answer")
			}
			return nil
		}
		return https(ctx, s, ip, host, path, *hold)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("response_verified=true")
}

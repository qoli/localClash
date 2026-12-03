// Package stunprobe observes NAT mappings using independent STUN Binding requests.
package stunprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/pion/stun/v3"
)

type Mapping struct {
	Address   netip.Addr
	Port      int
	Attribute string
}

type Attempt struct {
	Server     string `json:"server"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	Selected   bool   `json:"selected,omitempty"`
	Canceled   bool   `json:"canceled,omitempty"`
}

type Result struct {
	Mapping
	Server   string
	Attempts []Attempt
}

// Observe races independent providers; a failed provider does not block the others.
// It retains attempts canceled after selecting the first valid response.
func Observe(ctx context.Context, servers []string, timeout time.Duration, dial func(context.Context, int) (net.Conn, error)) (Result, error) {
	if len(servers) == 0 {
		return Result{}, errors.New("no STUN providers configured")
	}
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type completed struct {
		index   int
		mapping Mapping
		attempt Attempt
		err     error
	}
	completedProbes := make(chan completed, len(servers))
	for index, server := range servers {
		go func() {
			started := time.Now()
			result := completed{index: index, attempt: Attempt{Server: server}}
			conn, err := dial(probeCtx, index)
			if err == nil {
				result.mapping, err = Exchange(probeCtx, conn, timeout)
				_ = conn.Close()
			}
			result.err = err
			result.attempt.DurationMS = time.Since(started).Milliseconds()
			if err != nil {
				result.attempt.Error = err.Error()
				result.attempt.Canceled = errors.Is(err, context.Canceled)
			}
			completedProbes <- result
		}()
	}
	result := Result{Attempts: make([]Attempt, len(servers))}
	var failures []error
	for range servers {
		completed := <-completedProbes
		if completed.err == nil && !result.Address.IsValid() {
			result.Mapping = completed.mapping
			result.Server = completed.attempt.Server
			completed.attempt.Selected = true
			cancel()
		}
		result.Attempts[completed.index] = completed.attempt
		if completed.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", completed.attempt.Server, completed.err))
		}
	}
	if result.Address.IsValid() {
		return result, nil
	}
	return result, fmt.Errorf("all STUN providers failed: %w", errors.Join(failures...))
}

// Exchange uses the server's observation as-is, without classifying address ranges.
func Exchange(ctx context.Context, conn net.Conn, timeout time.Duration) (Mapping, error) {
	if err := ctx.Err(); err != nil {
		return Mapping{}, err
	}
	request, err := stun.Build(stun.TransactionID, stun.BindingRequest)
	if err != nil {
		return Mapping{}, err
	}
	deadline := time.Now().Add(timeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return Mapping{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err := conn.Write(request.Raw); err != nil {
		return Mapping{}, fmt.Errorf("send STUN binding: %w", err)
	}
	buffer := make([]byte, 65536)
	n, err := conn.Read(buffer)
	if err != nil {
		if ctx.Err() != nil {
			return Mapping{}, ctx.Err()
		}
		return Mapping{}, fmt.Errorf("read STUN binding: %w", err)
	}
	return parseBindingResponse(buffer[:n], request.TransactionID)
}

func parseBindingResponse(raw []byte, transactionID [stun.TransactionIDSize]byte) (Mapping, error) {
	message := &stun.Message{Raw: append([]byte(nil), raw...)}
	if err := message.Decode(); err != nil {
		return Mapping{}, fmt.Errorf("decode STUN response: %w", err)
	}
	if message.TransactionID != transactionID || message.Type != stun.BindingSuccess {
		return Mapping{}, errors.New("STUN response transaction or type does not match")
	}
	if message.Contains(stun.AttrFingerprint) {
		if err := stun.Fingerprint.Check(message); err != nil {
			return Mapping{}, fmt.Errorf("STUN response fingerprint: %w", err)
		}
	}
	var ip net.IP
	var port int
	attribute := "xor_mapped_address"
	if message.Contains(stun.AttrXORMappedAddress) {
		var mapped stun.XORMappedAddress
		if err := mapped.GetFrom(message); err != nil {
			return Mapping{}, fmt.Errorf("read STUN XOR-MAPPED-ADDRESS: %w", err)
		}
		ip, port = mapped.IP, mapped.Port
	} else {
		// Some mainland providers implement the original STUN address encoding.
		var mapped stun.MappedAddress
		if err := mapped.GetFrom(message); err != nil {
			return Mapping{}, fmt.Errorf("read STUN MAPPED-ADDRESS: %w", err)
		}
		ip, port, attribute = mapped.IP, mapped.Port, "mapped_address"
	}
	address, err := netip.ParseAddr(ip.String())
	if err != nil {
		return Mapping{}, fmt.Errorf("decode STUN mapped address: %w", err)
	}
	return Mapping{Address: address.Unmap(), Port: port, Attribute: attribute}, nil
}

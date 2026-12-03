package stunprobe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/pion/stun/v3"
)

func TestBindingResponseUsesObservedMappingWithoutRangeHeuristics(t *testing.T) {
	for _, address := range []string{"203.0.113.7", "2001:db8::7", "100.64.1.7", "192.168.1.7"} {
		t.Run(address, func(t *testing.T) {
			request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
			response := stun.MustBuild(request, stun.BindingSuccess,
				&stun.XORMappedAddress{IP: net.ParseIP(address), Port: 45678}, stun.Fingerprint)
			mapping, err := parseBindingResponse(response.Raw, request.TransactionID)
			if err != nil || mapping.Address != netip.MustParseAddr(address) || mapping.Port != 45678 {
				t.Fatalf("mapping = %+v, %v", mapping, err)
			}
		})
	}
}

func TestBindingResponseRejectsUnrelatedAndInvalidPackets(t *testing.T) {
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	mapped := &stun.XORMappedAddress{IP: net.ParseIP("203.0.113.7"), Port: 45678}
	badFingerprint := stun.MustBuild(request, stun.BindingSuccess, mapped, stun.Fingerprint)
	badFingerprint.Raw[len(badFingerprint.Raw)-1] ^= 1
	for name, raw := range map[string][]byte{
		"truncated":      {0, 1, 2},
		"wrong_tx":       stun.MustBuild(stun.TransactionID, stun.BindingSuccess, mapped).Raw,
		"wrong_type":     stun.MustBuild(request, stun.BindingError).Raw,
		"missing_mapped": stun.MustBuild(request, stun.BindingSuccess).Raw,
		"bad_checksum":   badFingerprint.Raw,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseBindingResponse(raw, request.TransactionID); err == nil {
				t.Fatal("invalid STUN response accepted")
			}
		})
	}
}

func TestBindingResponseSupportsOriginalMappedEncoding(t *testing.T) {
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	response := stun.MustBuild(request, stun.BindingSuccess,
		&stun.MappedAddress{IP: net.ParseIP("203.0.113.8"), Port: 45679})
	mapping, err := parseBindingResponse(response.Raw, request.TransactionID)
	if err != nil || mapping.Attribute != "mapped_address" || mapping.Address.String() != "203.0.113.8" || mapping.Port != 45679 {
		t.Fatalf("original STUN mapping = %+v, %v", mapping, err)
	}
	if err := (&stun.XORMappedAddress{IP: net.ParseIP("203.0.113.9"), Port: 45680}).AddTo(response); err != nil {
		t.Fatal(err)
	}
	mapping, err = parseBindingResponse(response.Raw, request.TransactionID)
	if err != nil || mapping.Attribute != "xor_mapped_address" || mapping.Address.String() != "203.0.113.9" {
		t.Fatalf("XOR mapping preferred over original encoding = %+v, %v", mapping, err)
	}
}

func TestObserveSurvivesFailedProviderAndCancelsStalledProvider(t *testing.T) {
	stalled := make(chan struct{})
	result, err := Observe(t.Context(), []string{"failed", "stalled", "working"}, time.Second,
		func(ctx context.Context, index int) (net.Conn, error) {
			switch index {
			case 0:
				return nil, errors.New("unreachable provider")
			case 1:
				close(stalled)
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				<-stalled
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					buffer := make([]byte, 1024)
					n, err := server.Read(buffer)
					if err != nil {
						return
					}
					request := &stun.Message{Raw: buffer[:n]}
					if request.Decode() != nil {
						return
					}
					response := stun.MustBuild(request, stun.BindingSuccess,
						&stun.XORMappedAddress{IP: net.ParseIP("203.0.113.7"), Port: 45678})
					_, _ = server.Write(response.Raw)
				}()
				return client, nil
			}
		})
	if err != nil || result.Server != "working" || result.Address.String() != "203.0.113.7" {
		t.Fatalf("observation = %+v, %v", result, err)
	}
	if !strings.Contains(result.Attempts[0].Error, "unreachable") || !result.Attempts[1].Canceled || !result.Attempts[2].Selected {
		t.Fatalf("provider evidence = %+v", result.Attempts)
	}
}

func TestObserveReportsEveryFailedProvider(t *testing.T) {
	result, err := Observe(t.Context(), []string{"one", "two"}, time.Second,
		func(context.Context, int) (net.Conn, error) { return nil, errors.New("offline") })
	if err == nil || !strings.Contains(err.Error(), "one: offline") || !strings.Contains(err.Error(), "two: offline") || result.Address.IsValid() {
		t.Fatalf("failed observation = %+v, %v", result, err)
	}
	if len(result.Attempts) != 2 || result.Attempts[0].Selected || result.Attempts[1].Selected {
		t.Fatalf("failed provider evidence = %+v", result.Attempts)
	}
}

func TestExchangeCancellationInterruptsBlockedRead(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		buffer := make([]byte, 1024)
		_, _ = server.Read(buffer)
		cancel()
	}()
	if _, err := Exchange(ctx, client, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled binding = %v", err)
	}
}

func TestExchangeDeadlineBoundsUnresponsiveProvider(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		buffer := make([]byte, 1024)
		_, _ = server.Read(buffer)
	}()
	_, err := Exchange(t.Context(), client, 20*time.Millisecond)
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("unresponsive binding = %v", err)
	}
}

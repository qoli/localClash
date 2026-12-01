package poolprepare

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

func qualifySMTPWithProbe(ctx context.Context, input poolcontract.Input, names []string, opts Options,
	probe func(context.Context, poolcontract.Input, []string, int, Options) (smtpBatchResult, error)) (capability.Result, error) {
	definition, err := definitionFor(poolcontract.SMTPCapability, opts)
	if err != nil {
		return capability.Result{}, err
	}
	definition.Prefilter = smtpPrefilter{probe: probe}
	return runPrefilter(ctx, ProbeRequest{Input: input, Names: names, Options: opts}, definition)
}

func TestSMTPQualificationFallsBackToAllBelowEight(t *testing.T) {
	var proxies []map[string]any
	var names []string
	position := make(map[string]int)
	for i := range proxyprobe.BatchSize + 3 {
		name := fmt.Sprintf("smtp-%03d", i)
		names = append(names, name)
		position[name] = i
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".example"})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	for _, enhanced := range []bool{false, true} {
		for _, passed := range []int{0, 7, 8, len(names)} {
			t.Run(fmt.Sprintf("enhanced=%t/passed=%d", enhanced, passed), func(t *testing.T) {
				probe := func(_ context.Context, _ poolcontract.Input, selected []string, needed int, _ Options) (smtpBatchResult, error) {
					var measured smtpBatchResult
					for _, name := range selected {
						measured.probed++
						if position[name] < passed {
							measured.qualified = append(measured.qualified, name)
						}
						if len(measured.qualified) == needed {
							break
						}
					}
					return measured, nil
				}
				result, err := qualifySMTPWithProbe(t.Context(), input, names, Options{EnhancedFilter: enhanced}, probe)
				if err != nil {
					t.Fatal(err)
				}
				want, retained := names[:passed], 0
				if passed < 8 {
					want, retained = names, len(names)-passed
				} else {
					want = want[:min(len(want), poolcontract.QualifiedLimit)]
				}
				if !slices.Equal(result.Qualified, want) || result.QualifiedCount != len(want) {
					t.Fatalf("published %d exits, want %d", result.QualifiedCount, len(want))
				}
				probed, observed := len(names), passed
				if passed >= poolcontract.QualifiedLimit {
					probed, observed = poolcontract.QualifiedLimit, poolcontract.QualifiedLimit
				}
				if result.Probed != probed || result.UnprobedCount != len(names)-probed || result.ObservedQualifiedCount != observed ||
					result.UnavailableCount != probed-observed || result.RetainedCount != retained {
					t.Fatalf("incorrect observed/admitted counts: %+v", result)
				}
				quality := result.SMTPQuality
				if quality == nil || quality.Probed != probed || quality.Passed != observed || quality.UsedAllFallback != (passed < 8) {
					t.Fatalf("incorrect SMTP qualification evidence: %+v", quality)
				}
			})
		}
	}
}

func TestSMTPQualificationCarriesRemainingTargetAcrossBatches(t *testing.T) {
	var proxies []map[string]any
	var names []string
	for i := range 2*proxyprobe.BatchSize + 3 {
		name := fmt.Sprintf("smtp-%04d", i)
		names = append(names, name)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".example"})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	var targets []int
	probe := func(_ context.Context, _ poolcontract.Input, selected []string, needed int, _ Options) (smtpBatchResult, error) {
		targets = append(targets, needed)
		if len(targets) == 1 {
			return smtpBatchResult{qualified: selected[:49], probed: len(selected)}, nil
		}
		return smtpBatchResult{qualified: selected[:1], probed: 1}, nil
	}
	result, err := qualifySMTPWithProbe(t.Context(), input, names, Options{}, probe)
	if err != nil || !slices.Equal(targets, []int{50, 1}) || result.QualifiedCount != 50 ||
		result.Probed != proxyprobe.BatchSize+1 || result.UnprobedCount != len(names)-result.Probed ||
		result.UnavailableCount != proxyprobe.BatchSize-49 {
		t.Fatalf("targets=%v result=%+v error=%v", targets, result, err)
	}
}

func TestSMTPAllFallbackRestoresAliasesAndExcludesDialerHelpers(t *testing.T) {
	input, err := poolcontract.NewInput([]map[string]any{
		{"name": "relay", "type": "ss", "server": "relay.example"},
		{"name": "exit", "type": "ss", "server": "exit.example", "dialer-proxy": "relay"},
		{"name": "alias", "type": "ss", "server": "exit.example", "dialer-proxy": "relay"},
	})
	if err != nil {
		t.Fatal(err)
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		t.Fatal(err)
	}
	probe := func(_ context.Context, _ poolcontract.Input, selected []string, _ int, _ Options) (smtpBatchResult, error) {
		if !slices.Equal(selected, []string{"exit"}) {
			t.Fatalf("probed %v, want one distinct non-helper exit", selected)
		}
		return smtpBatchResult{probed: len(selected)}, nil
	}
	result, err := qualifySMTPWithProbe(t.Context(), input, names, Options{}, probe)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"exit", "alias"}
	if !slices.Equal(result.Qualified, want) || result.Probed != 1 || result.DeduplicatedCount != 1 ||
		result.ObservedQualifiedCount != 0 || result.RetainedCount != 2 || result.UnavailableCount != 1 {
		t.Fatalf("fallback lost an exit or hid failed probes: %+v", result)
	}
	pool, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	data, published, err := poolcontract.ResultProviderData(pool, input, result)
	if err != nil || !slices.Equal(published, want) {
		t.Fatalf("published %v, error %v, want %v", published, err, want)
	}
	path := filepath.Join(t.TempDir(), "smtp.yaml")
	if err := poolcontract.WriteFile(path, data); err != nil {
		t.Fatal(err)
	}
	definitions, err := poolcontract.ReadProviderProxies(path)
	if err != nil || len(definitions) != 2 || definitions[1]["dialer-proxy"] != "relay" {
		t.Fatalf("published definitions lost the dialer reference: %v, %v", definitions, err)
	}
}

func TestSMTPQualificationDoesNotHideProbeFailureOrCancellation(t *testing.T) {
	input, err := poolcontract.NewInput([]map[string]any{{"name": "exit", "type": "ss", "server": "exit.example"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []error{errors.New("isolated core failed"), context.Canceled} {
		probe := func(context.Context, poolcontract.Input, []string, int, Options) (smtpBatchResult, error) {
			return smtpBatchResult{}, failure
		}
		result, err := qualifySMTPWithProbe(t.Context(), input, []string{"exit"}, Options{}, probe)
		if !errors.Is(err, failure) || len(result.Qualified) != 0 {
			t.Fatalf("probe failure became admitted exits: %+v, %v", result, err)
		}
	}
}

func TestSMTPRequiresGreetingSTARTTLSAndVerifiedCertificate(t *testing.T) {
	certificateServer := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificateServer.Close()
	trustedTLS := certificateServer.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	trustedTLS.ServerName = "example.com"
	for _, mode := range []string{"success", "reject greeting", "no STARTTLS", "untrusted certificate"} {
		t.Run(mode, func(t *testing.T) {
			commands := make(chan []string, 1)
			dial := func(context.Context, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					var received []string
					defer func() { commands <- received }()
					if mode == "reject greeting" {
						fmt.Fprint(server, "554 unavailable\r\n")
						return
					}
					fmt.Fprint(server, "220 smtp.example ready\r\n")
					reader := bufio.NewReader(server)
					for {
						line, err := reader.ReadString('\n')
						if err != nil {
							return
						}
						command := strings.TrimSpace(line)
						received = append(received, command)
						switch command {
						case "EHLO localhost":
							if len(received) == 1 && mode != "no STARTTLS" {
								fmt.Fprint(server, "250-smtp.example\r\n250 STARTTLS\r\n")
							} else {
								fmt.Fprint(server, "250 smtp.example\r\n")
							}
						case "STARTTLS":
							fmt.Fprint(server, "220 begin TLS\r\n")
							encrypted := tls.Server(server, certificateServer.TLS)
							if err := encrypted.Handshake(); err != nil {
								return
							}
							server = encrypted
							reader = bufio.NewReader(server)
						case "QUIT":
							fmt.Fprint(server, "221 bye\r\n")
							return
						default:
							t.Errorf("unexpected SMTP command %q", command)
							return
						}
					}
				}()
				return client, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			config := trustedTLS
			if mode == "untrusted certificate" {
				config = nil
			}
			err := probeSMTP(ctx, dial, "example.com:587", config)
			if (err == nil) != (mode == "success") {
				t.Fatalf("SMTP %s = %v", mode, err)
			}
			got := <-commands
			if mode == "success" && !reflect.DeepEqual(got, []string{"EHLO localhost", "STARTTLS", "EHLO localhost", "QUIT"}) {
				t.Fatalf("SMTP commands = %v", got)
			}
		})
	}
}

func TestSMTPStalledGreetingHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	connected := make(chan struct{})
	dial := func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			close(connected)
			io.Copy(io.Discard, server)
		}()
		return client, nil
	}
	done := make(chan error, 1)
	go func() { done <- probeSMTP(ctx, dial, smtpProbeAddress, nil) }()
	<-connected
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled SMTP probe succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("SMTP greeting kept waiting after cancellation")
	}
}

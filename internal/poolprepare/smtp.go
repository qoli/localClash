package poolprepare

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"slices"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

const smtpProbeAddress = "smtp.gmail.com:587"
const smtpProbeTimeout = 10 * time.Second

type smtpPrefilter struct {
	probe func(context.Context, poolcontract.Input, []string, int, Options) (smtpBatchResult, error)
}

type smtpBatchResult struct {
	qualified []string
	probed    int
}

// Measure SMTP independently of HTTP reachability and admission policy.
func (filter smtpPrefilter) Probe(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
	input, names, opts := request.Input, request.Names, request.Options
	result := capability.Result{Profile: poolcontract.SMTPCapability, Candidates: len(names), SMTPQuality: &capability.SMTPQuality{}}
	candidates, _, _, err := autoCandidates(input.Proxies, names, nil, nil)
	if err != nil {
		return ProbeReport{}, err
	}
	result.DeduplicatedCount = len(names) - len(candidates)
	var qualified []string
	for batch := range slices.Chunk(candidates, proxyprobe.BatchSize) {
		remaining := 0
		if request.Policy.QualifiedLimit > 0 {
			remaining = max(request.Policy.QualifiedLimit, request.Policy.Minimum) - len(qualified)
			if remaining <= 0 {
				break
			}
		}
		selected := make([]string, len(batch))
		for i, candidate := range batch {
			selected[i] = candidate.name
		}
		measured, err := filter.probe(ctx, input, selected, remaining, opts)
		if err != nil {
			return ProbeReport{}, err
		}
		result.Probed += measured.probed
		qualified = append(qualified, measured.qualified...)
	}
	result.UnprobedCount = len(candidates) - result.Probed
	result.ObservedQualifiedCount = len(qualified)
	result.UnavailableCount = result.Probed - result.ObservedQualifiedCount
	result.SMTPQuality.Probed = result.Probed
	result.SMTPQuality.Passed = result.ObservedQualifiedCount
	return ProbeReport{Stages: []ProbeStage{{ID: StageSMTP, Qualified: qualified, Measurements: result}}}, ctx.Err()
}

func smtpBatch(ctx context.Context, input poolcontract.Input, names []string, needed int, opts Options) (smtpBatchResult, error) {
	session, err := proxyprobe.Start(ctx, proxyprobe.RequiredDefinitions(input.Proxies, names), names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "smtp-pool-",
	})
	if err != nil {
		return smtpBatchResult{}, err
	}
	defer session.Close()

	passed := make([]bool, len(names))
	batch := proxyprobe.RunUntilQualified(ctx, len(names), opts.Concurrency, needed, func(ctx context.Context, i int) bool {
		probeCtx, cancel := context.WithTimeout(ctx, smtpProbeTimeout)
		defer cancel()
		passed[i] = probeSMTP(probeCtx, func(ctx context.Context, address string) (net.Conn, error) {
			return session.DialContext(ctx, i, address)
		}, smtpProbeAddress, nil) == nil
		return passed[i]
	})
	if err := errors.Join(ctx.Err(), session.Err()); err != nil {
		return smtpBatchResult{}, err
	}
	result := smtpBatchResult{probed: len(batch.Completed)}
	for i, ok := range passed {
		if ok {
			result.qualified = append(result.qualified, names[i])
		}
	}
	return result, nil
}

func probeSMTP(ctx context.Context, dial func(context.Context, string) (net.Conn, error), address string, tlsConfig *tls.Config) error {
	conn, err := dial(ctx, address)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("SMTP greeting: %w", err)
	}
	defer client.Close()
	if err := client.Hello("localhost"); err != nil {
		return fmt.Errorf("SMTP EHLO: %w", err)
	}
	if available, _ := client.Extension("STARTTLS"); !available {
		return errors.New("SMTP STARTTLS is unavailable")
	}
	if tlsConfig == nil {
		tlsConfig = &tls.Config{ServerName: host}
	}
	// StartTLS verifies the certificate and repeats EHLO over the encrypted tunnel.
	if err := client.StartTLS(tlsConfig); err != nil {
		return fmt.Errorf("SMTP STARTTLS: %w", err)
	}
	// The verified TLS EHLO completes the support check. QUIT is session cleanup.
	_ = client.Quit()
	return nil
}

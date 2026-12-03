package poolprepare

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"time"
)

const smtpProbeAddress = "smtp.gmail.com:587"
const smtpProbeTimeout = 10 * time.Second

type smtpTest struct{ definition TestDefinition }

func (test smtpTest) Definition() TestDefinition { return test.definition }
func (test smtpTest) Order(_ context.Context, candidates []Candidate) ([]Candidate, error) {
	return OrderByEvidence(candidates), nil
}
func (test smtpTest) Probe(ctx context.Context, candidate Candidate, transport ProbeTransport) (ProbeResult, error) {
	err := probeSMTP(ctx, func(ctx context.Context, address string) (net.Conn, error) {
		return transport.DialContext(ctx, candidate, address)
	}, smtpProbeAddress, nil)
	result := ProbeResult{Verdict: Passed}
	if err != nil {
		result.Verdict, result.Reason = Failed, err.Error()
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

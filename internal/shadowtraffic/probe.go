package shadowtraffic

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"localclash/internal/proxyprobe"
)

type profile struct {
	name, path string
	verify     func(*http.Response, []byte) bool
}

const (
	gitHost = "github.com"
	rawHost = "raw.githubusercontent.com"
)

// No user-supplied URL, path, headers, query, cookies or redirects.
var profiles = map[string]profile{
	gitHost: {"git-v2-refs-v2", "/octocat/Hello-World.git/info/refs?service=git-upload-pack", func(resp *http.Response, b []byte) bool {
		// GitHub may precede the protocol v2 announcement with the
		// smart HTTP service pkt-line and a flush packet.
		b = bytes.TrimPrefix(b, []byte("001e# service=git-upload-pack\n0000"))
		return resp.Header.Get("Content-Type") == "application/x-git-upload-pack-advertisement" && bytes.HasPrefix(b, []byte("000eversion 2\n")) && bytes.HasSuffix(b, []byte("0000"))
	}},
	rawHost: {"git-copying-v1", "/git/git/2b8f67cf026274450a444a363100d33b45040298/COPYING", func(_ *http.Response, b []byte) bool {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:]) == "5b2198d1645f767585e8a88ac0499b04472164c0d2da22e75ecf97ef443ab32e"
	}},
}

type tunnel interface {
	DialContext(context.Context, int, string) (net.Conn, error)
}

// Count the encrypted stream after CONNECT, including failed handshakes.
// The limit excludes proxy encapsulation and bytes still in flight.
type metered struct {
	net.Conn
	used int64
}

var errBudget = errors.New("shadow TLS byte limit")

func (c *metered) Read(b []byte) (int, error) {
	if c.used >= maxTransfer {
		return 0, errBudget
	}
	n, err := c.Conn.Read(b[:min(int64(len(b)), maxTransfer-c.used)])
	c.used += int64(n)
	return n, err
}
func (c *metered) Write(b []byte) (int, error) {
	if int64(len(b)) > maxTransfer-c.used {
		return 0, errBudget
	}
	n, err := c.Conn.Write(b)
	c.used += int64(n)
	return n, err
}

func probe(ctx context.Context, t tunnel, index int, host string, cfg *tls.Config) (r Result) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	start := time.Now()
	defer func() {
		r.At = time.Now().UTC()
		r.ElapsedMS = r.At.Sub(start).Milliseconds()
		if ctx.Err() == context.DeadlineExceeded {
			r.Outcome = "timeout"
		} else if ctx.Err() != nil {
			r.Outcome = "canceled"
		}
	}()
	p, ok := profiles[host]
	if !ok {
		r.Outcome = "denied"
		return
	}
	r.Outcome = "connect"
	conn, err := t.DialContext(ctx, index, net.JoinHostPort(host, "443"))
	if err != nil {
		return
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	r.ConnectMS = time.Since(start).Milliseconds()
	m := &metered{Conn: conn}
	defer func() { r.Bytes = m.used }()
	conf := cfg.Clone()
	conf.ServerName = host
	conf.NextProtos = []string{"http/1.1"}
	c := tls.Client(m, conf)
	r.Outcome = "tls"
	if c.HandshakeContext(ctx) != nil {
		return
	}
	r.TLSMS = time.Since(start).Milliseconds() - r.ConnectMS
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+p.path, nil)
	if err != nil {
		return
	}
	req.Close = true
	req.Header.Set("User-Agent", "localClash-shadow/1")
	req.Header.Set("Accept-Encoding", "identity")
	if host == gitHost {
		req.Header.Set("Git-Protocol", "version=2")
	}
	r.Outcome = "request"
	if req.Write(c) != nil {
		return
	}
	br := bufio.NewReader(c)
	r.Outcome = "first_byte"
	if _, err := br.Peek(1); err != nil {
		return
	}
	r.FirstByteMS = time.Since(start).Milliseconds()
	r.Outcome = "headers"
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return
	}
	r.Status = resp.StatusCode
	// Close the socket instead of draining unwanted or oversized replies.
	if resp.StatusCode != http.StatusOK {
		r.Outcome = "http"
		return
	}
	r.Outcome = "body"
	const limit = 32 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	r.BodyBytes = len(b)
	if err != nil || len(b) > limit || !p.verify(resp, b) {
		return
	}
	r.Outcome = "ok"
	return
}

func execute(ctx context.Context, core, dir string, jobs []job) ([]Result, error) {
	names := make([]string, len(jobs))
	defs := make([]map[string]any, len(jobs))
	for i, j := range jobs {
		names[i] = "shadow-exit-" + strconv.Itoa(i)
		defs[i] = maps.Clone(j.exit.Definition)
		defs[i]["name"] = names[i]
	}
	session, err := proxyprobe.Start(ctx, defs, names, proxyprobe.Options{CorePath: core, RuntimeParent: dir, RejectUnmatched: true})
	if err != nil {
		return nil, errors.New("could not start isolated shadow core")
	}
	defer session.Close()
	results := make([]Result, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = probe(ctx, session, i, j.host, &tls.Config{MinVersion: tls.VersionTLS12})
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if session.Err() != nil {
		return nil, errors.New("shadow core unavailable during measurement")
	}
	return results, nil
}

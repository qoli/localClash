package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartobserve"
)

type liveStatus struct {
	smartobserve.LiveStats
	smartobserve.DeveloperStatus
	LastSuccess *time.Time `json:"last_successful_publish"`
	Publication string     `json:"publication_state"`
	Revision    uint64     `json:"accepted_revision"`
}

func readCollector(dir, route string, out any) error {
	path, err := smartobserve.LiveSocket(dir, false)
	if err != nil {
		return err
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	client := http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("http://collector/" + route)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("collector %s unavailable: %s", route, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func collectLive(parent context.Context, config, dir, archive, mode string, period time.Duration) error {
	listener, release, err := smartobserve.ListenLive(dir)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithCancel(parent)
	live := smartobserve.NewLiveWindow(smartobserve.LiveBudget)
	dev := smartobserve.NewDeveloper(dir, archive)
	var mu sync.Mutex
	status := liveStatus{Publication: "warming"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := status
		mu.Unlock()
		s.LiveStats = live.Stats(time.Now())
		s.DeveloperStatus = dev.Status()
		if mode == "off" {
			s.State = "disabled"
			s.Publication = "disabled"
		} else if s.Publication != "published" && s.Publication != "warming" || s.LastSuccess != nil && time.Since(*s.LastSuccess) > 2*period {
			s.State = "degraded"
		}
		json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("GET /rewards", func(w http.ResponseWriter, r *http.Request) {
		a, err := live.Advice(time.Now(), nil)
		if err != nil {
			http.Error(w, "advice unavailable", 503)
			return
		}
		json.NewEncoder(w).Encode(a)
	})
	server := http.Server{Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 4096}
	failures := make(chan error, 1)
	go func() { failures <- server.Serve(listener) }()
	var wg sync.WaitGroup
	start := func(run func()) { wg.Add(1); go func() { defer wg.Done(); run() }() }
	defer func() { cancel(); server.Close(); wg.Wait() }()
	start(func() { live.WatchServices(ctx, dir, period) })
	start(func() { dev.Run(ctx, period) })
	start(func() { logarchive.Feed(ctx, config, func(r logarchive.Record) { live.Add(r); dev.Offer(r) }) })
	wake := make(chan struct{}, 1)
	if mode != "off" {
		publisher := &smartobserve.RewardPublisher{Mode: mode, PolicyHome: filepath.Dir(config), Live: live, Diagnostics: dev.Enabled}
		start(func() {
			publisher.Run(ctx, dir, config, wake, func(s smartobserve.PublishStatus) {
				mu.Lock()
				status.LastSuccess = s.LastSuccess
				status.Publication = s.State
				status.Revision = s.Revision
				mu.Unlock()
				if !dev.Enabled() {
					return
				}
				send := func(prefix string, v any) {
					if data, err := json.Marshal(v); err == nil {
						dev.Offer(logarchive.Record{Kind: "log", ReceivedAt: time.Now().UTC(), Level: "info", Message: prefix + string(data)})
					}
				}
				if s.Manifest != nil {
					send(smartobserve.DecisionManifestPrefix, s.Manifest)
				}
				for _, row := range s.Decisions {
					send(smartobserve.DecisionPrefix, row)
				}
			})
		})
		wake <- struct{}{}
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-ticker.C:
			if mode == "off" {
				live.Stats(time.Now())
				continue
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
}

package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

type inventory struct {
	proxies     map[string]map[string]any
	weights     []map[string]any
	weightError error
	reads       []string
}

func (i *inventory) ReadJSON(_ context.Context, path string, v any) error {
	i.reads = append(i.reads, path)
	var doc any
	if path == "/proxies" {
		doc = map[string]any{"proxies": i.proxies}
	} else if path == "/group/"+url.PathEscape(poolcontract.FullGroup)+"/weights" {
		if i.weightError != nil {
			return i.weightError
		}
		doc = map[string]any{"weights": i.weights}
	} else {
		return fmt.Errorf("unexpected controller request: %s", path)
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func automaticInventory(t *testing.T, now time.Time, n int) (poolcontract.Input, *inventory) {
	t.Helper()
	reader := &inventory{proxies: map[string]map[string]any{
		poolcontract.AutomaticGroup: {"type": "Smart", "fallbackGroup": poolcontract.FullGroup, "fallbackOn": poolcontract.FallbackOn()},
	}}
	names := make([]string, n)
	defs := make([]map[string]any, 0, n)
	for i := range names {
		name := fmt.Sprintf("exit-%04d", i)
		names[i] = name
		defs = append(defs, map[string]any{"name": name, "type": "ss", "server": "example.com", "port": 1000 + i})
		reader.proxies[name] = map[string]any{"name": name, "type": "Shadowsocks", "alive": true}
		reader.setHealth(name, now, true, 50)
	}
	reader.proxies[poolcontract.FullGroup] = map[string]any{"type": "Smart", "all": names}
	input, err := poolcontract.NewInput(defs)
	if err != nil {
		t.Fatal(err)
	}
	return input, reader
}

func (i *inventory) setHealth(name string, now time.Time, alive bool, delays ...uint16) {
	h := URLHistory{Alive: alive}
	for j, d := range delays {
		h.History = append(h.History, DelayObservation{Time: now.Add(time.Duration(j-len(delays)) * time.Minute), Delay: d})
	}
	i.proxies[name]["extra"] = map[string]URLHistory{poolcontract.HealthCheckURL: h}
}

func TestAutomaticRanksTwoThousandExitsWithoutProbes(t *testing.T) {
	now := time.Now()
	input, reader := automaticInventory(t, now, 2000)
	for i := range input.Proxies {
		name := input.Proxies[i]["name"].(string)
		if i < 663 {
			reader.setHealth(name, now, true, uint16(700-i))
		} else {
			reader.setHealth(name, now, false, 0)
		}
	}
	reader.weightError = errors.New("weight store warming up")
	got, err := SelectAutomatic(t.Context(), input, reader, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Eligible != 663 || len(got.Names) != 200 || len(reader.reads) != 2 {
		t.Fatalf("eligible=%d selected=%d reads=%v", got.Eligible, len(got.Names), reader.reads)
	}
	for i, name := range got.Names {
		if want := fmt.Sprintf("exit-%04d", 662-i); name != want {
			t.Fatalf("rank %d got %s want %s", i, name, want)
		}
	}
}

func TestAutomaticUsesURLHistoryAliasesAndStableCutoff(t *testing.T) {
	now := time.Now()
	in, r := automaticInventory(t, now, 11)
	in.Proxies[1]["port"] = in.Proxies[0]["port"]
	r.setHealth("exit-0000", now, false, 0)
	r.setHealth("exit-0001", now, true, 51, 1000, 51)
	r.setHealth("exit-0002", now, true, 50)
	r.setHealth("exit-0003", now, true, 0, 2)
	r.setHealth("exit-0004", now, true, 4, 0)
	r.setHealth("exit-0005", now.Add(-4*time.Minute), true, 1)
	r.setHealth("exit-0006", now, false, 2)
	r.proxies["exit-0007"]["extra"] = map[string]any{"https://another.test/": URLHistory{Alive: true}}
	r.setHealth("exit-0008", now.Add(2*time.Minute), true, 1)
	r.weights = []map[string]any{{"name": "exit-0009", "weight": 2}, {"name": "exit-0010", "weight": 5}}
	r.proxies["exit-0001"]["alive"] = false // unrelated generic health is not an admission veto
	in.Proxies = append(in.Proxies, map[string]any{"name": "helper", "type": "http", "server": "helper.test"})
	in.Proxies[2]["dialer-proxy"] = "helper"
	got, err := SelectAutomatic(t.Context(), in, r, []string{"exit-0001"}, now)
	want := []string{"exit-0001", "exit-0010", "exit-0009", "exit-0002", "exit-0003"}
	if err != nil || got.Eligible != len(want) || !slices.Equal(got.Names, want) {
		t.Fatalf("ranked = %+v, err = %v", got, err)
	}
}

func TestAutomaticRequiresConfirmedEmptyAndCompleteSnapshot(t *testing.T) {
	now := time.Now()
	in, r := automaticInventory(t, now, 2)
	r.setHealth("exit-0000", now, false, 0)
	delete(r.proxies["exit-0001"], "extra")
	if _, err := SelectAutomatic(t.Context(), in, r, nil, now); !errors.Is(err, ErrNoHealthHistory) {
		t.Fatalf("partial history error: %v", err)
	}
	r.setHealth("exit-0001", now, false, 30, 0)
	if got, err := SelectAutomatic(t.Context(), in, r, nil, now); err != nil || len(got.Names) != 0 {
		t.Fatalf("confirmed empty: %+v %v", got, err)
	}
	for name, mutate := range map[string]func(*inventory){
		"missing member":       func(r *inventory) { delete(r.proxies, "exit-0001") },
		"wrong group":          func(r *inventory) { r.proxies[poolcontract.FullGroup]["all"] = []string{"exit-0000", "exit-0000"} },
		"ignored by old Smart": func(r *inventory) { delete(r.proxies[poolcontract.AutomaticGroup], "fallbackGroup") },
		"wrong trigger":        func(r *inventory) { r.proxies[poolcontract.AutomaticGroup]["fallbackOn"] = []string{"dial-failed"} },
	} {
		t.Run(name, func(t *testing.T) {
			in, r := automaticInventory(t, now, 2)
			mutate(r)
			if _, err := SelectAutomatic(t.Context(), in, r, nil, now); err == nil {
				t.Fatal("incomplete snapshot accepted")
			}
		})
	}
}

package smartobserve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"localclash/internal/logarchive"
)

// Dev storage is a lossy diagnostic subscriber. Only its worker touches
// files, and the scoring producer never waits on a file or a Dev queue.
type Developer struct {
	dir, archive string
	records      chan logarchive.Record
	enabled      atomic.Bool
	drops        atomic.Uint64
	mu           sync.Mutex
	state        DeveloperStatus
}

type DeveloperStatus struct {
	Effective bool   `json:"developer_effective"`
	Used      int64  `json:"developer_used_bytes"`
	Dropped   uint64 `json:"developer_dropped_records"`
	Error     string `json:"developer_error,omitempty"`
}

func NewDeveloper(dir, archive string) *Developer {
	return &Developer{dir: dir, archive: archive, records: make(chan logarchive.Record, 1024)}
}
func (d *Developer) Enabled() bool { return d.enabled.Load() }
func (d *Developer) Offer(r logarchive.Record) {
	if !d.Enabled() {
		return
	}
	if len(r.Message) > 32<<10 {
		d.drops.Add(1)
		return
	}
	select {
	case d.records <- r:
	default:
		d.drops.Add(1)
	}
}
func (d *Developer) Status() DeveloperStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.state
	s.Effective = d.Enabled()
	s.Dropped = d.drops.Load()
	return s
}
func (d *Developer) update(used int64, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if used >= 0 {
		d.state.Used = used
	}
	d.state.Error = ""
	if err != nil {
		d.state.Error = "developer storage unavailable or over capacity"
	}
}

// With Dev off, expire existing evidence under its original reservations.
// Never create an empty store, roll up new summaries, or shrink the catalog.
func expireDeveloper(dir string, now time.Time) error {
	if _, err := os.Stat(filepath.Join(dir, "storage-layout.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	details, err := filepath.Glob(filepath.Join(dir, "bounded", "details", "*.db"))
	if err != nil {
		return err
	}
	summaries, err := filepath.Glob(filepath.Join(dir, "bounded", "summaries", "*", "*.json.gz"))
	if err != nil {
		return err
	}
	if len(details)+len(summaries) == 0 {
		return nil
	}
	unlock, err := lockStore(dir, true)
	if err != nil {
		return err
	}
	defer unlock()
	if err := readLayout(dir); err != nil {
		return err
	}
	p := StoragePolicy{SchemaVersion: 1, DeveloperRaw: true, NormalBudget: DefaultStorageBudget, expireOnly: true}
	return maintainRoot(dir, filepath.Join(dir, "bounded"), p, now, &StorageStatus{})
}

func (d *Developer) Run(ctx context.Context, interval time.Duration) {
	var writer *logarchive.DevArchive
	stop := func() {
		d.enabled.Store(false)
		if writer != nil {
			if err := writer.Close(); err != nil {
				d.update(-1, err)
			}
			writer = nil
		}
		for len(d.records) > 0 {
			<-d.records
			d.drops.Add(1)
		}
	}
	defer stop()
	var nextMaintenance time.Time
	var reported uint64
	refresh := func(now time.Time) error {
		p, err := ReadStoragePolicy(d.dir)
		if err != nil {
			return err
		}
		if !p.DeveloperRaw && d.Enabled() {
			stop()
			nextMaintenance = time.Time{}
		}
		if !p.DeveloperRaw && writer != nil {
			if err := writer.Prune(now); err != nil {
				return err
			}
		}
		if now.Before(nextMaintenance) && p.DeveloperRaw == d.Enabled() {
			return nil
		}
		nextMaintenance = now.Add(interval)
		if !p.DeveloperRaw {
			nextMaintenance = now.Add(5 * time.Minute)
		}
		// Keep headroom for metadata, atomic replacement and temporary files.
		// Historical policy files can specify a smaller observation reservation.
		requested := p.DeveloperRaw
		p.DeveloperRaw = true
		budget := p.ArchiveBudget() - (2 << 20)
		if writer == nil {
			if _, err := os.Stat(d.archive); err == nil || requested {
				writer, err = logarchive.OpenDev(d.archive, now, budget)
				if err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if writer != nil {
			if err := writer.Prune(now); err != nil {
				return err
			}
		}
		a, err := storageBytes(d.archive)
		if err != nil {
			return err
		}
		b, err := storageBytes(d.dir)
		if err != nil {
			return err
		}
		d.update(a+b, nil)
		if !requested {
			return expireDeveloper(d.dir, now)
		}
		if writer == nil || a+b > DeveloperStorageBudget || b > p.Budget()-p.ArchiveBudget()+(1<<20) {
			return errors.New("developer storage full")
		}
		if err := PrepareStorage(d.dir, now); err != nil {
			return err
		}
		if _, err := MaintainStorage(d.dir, now); err != nil {
			return err
		}
		if _, err := Collect(d.dir, d.archive, now); err != nil {
			return err
		}
		if !d.enabled.Swap(true) {
			d.Offer(logarchive.Record{Kind: "gap", ReceivedAt: now, Reason: "developer_capture_started"})
		}
		return nil
	}
	tick := time.NewTicker(min(interval, time.Second))
	defer tick.Stop()
	check := func() {
		if err := refresh(time.Now()); err != nil {
			stop()
			d.update(-1, err)
		}
	}
	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check()
		case r := <-d.records:
			if writer == nil || !d.Enabled() {
				d.drops.Add(1)
				continue
			}
			batch := []logarchive.Record{r}
			if lost := d.drops.Load(); lost > reported {
				batch = append(batch, logarchive.Record{Kind: "gap", ReceivedAt: time.Now().UTC(), Reason: "developer_queue_loss", Count: lost - reported})
				reported = lost
			}
			for n := min(127, len(d.records)); n > 0; n-- {
				batch = append(batch, <-d.records)
			}
			if err := writer.Append(batch); err != nil {
				d.drops.Add(uint64(len(batch)))
				stop()
				d.update(-1, err)
			}
		}
	}
}

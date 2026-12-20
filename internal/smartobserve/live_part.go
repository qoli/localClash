package smartobserve

import "time"

// All cells in a batch normally share one clock per sequence. Keep distinct
// conflicting clocks so completeRewardBatch can still reject the whole batch.
type liveClock struct {
	sequence  uint64
	start, at time.Time
	duration  string
}

type liveTick struct {
	clock                    *liveClock
	first, last, connections uint64
	upload, download         int64
}

type livePart struct {
	header Event
	ticks  []liveTick
}

// pack takes ownership of a newly parsed event. Charge the retained fields,
// not the discarded JSON or the temporary windows created during scoring.
func (b *liveBatch) pack(e Event) (livePart, int64) {
	t := e.Traffic
	ticks := make([]liveTick, len(t.Windows))
	// Retain only the traffic fields used by the scoring and deduplication paths.
	e = Event{
		ID: e.ID, At: e.At, ReceivedAt: e.ReceivedAt, CoreVersion: e.CoreVersion,
		Destination: e.Destination, SourceIP: e.SourceIP, Network: e.Network,
		AddressFamily: e.AddressFamily, Traffic: t,
	}
	cost := int64(2048 + len(e.Destination) + len(e.SourceIP) + len(e.CoreVersion) + len(e.Network) + len(e.AddressFamily))
	cost += int64(len(t.RuntimeID) + len(t.ConfigurationID) + len(t.EndpointID) + cap(t.Chains)*16 + len(ticks)*48)
	for _, hop := range t.Chains {
		cost += int64(len(hop))
	}
	for i, v := range t.Windows {
		clock := b.clocks[v.Sequence]
		if clock == nil || clock.duration != v.Duration || !clock.start.Equal(v.Start) || !clock.at.Equal(v.At) {
			clock = &liveClock{v.Sequence, v.Start, v.At, v.Duration}
			b.clocks[v.Sequence] = clock
			cost += int64(160 + len(v.Duration))
		}
		ticks[i] = liveTick{clock, v.FirstFlow, v.LastFlow, v.Connections, v.Upload, v.Download}
	}
	t.Windows = nil
	return livePart{e, ticks}, cost
}

func (p livePart) expand() Event {
	e := p.header
	t := *e.Traffic
	t.Windows = make([]TrafficWindow, len(p.ticks))
	for i, v := range p.ticks {
		c := v.clock
		t.Windows[i] = TrafficWindow{
			Sequence: c.sequence, Start: c.start, At: c.at, Duration: c.duration,
			FirstFlow: v.first, LastFlow: v.last, Connections: v.connections,
			Upload: v.upload, Download: v.download,
		}
	}
	e.Traffic = &t
	return e
}

func (b *liveBatch) expand() []Event {
	parts := make([]Event, 0, len(b.parts))
	for _, p := range b.parts {
		parts = append(parts, p.expand())
	}
	return parts
}

package smartobserve

import (
	"reflect"
	"testing"
)

func TestCompressedDetailIsLosslessAndRejectsCorruption(t *testing.T) {
	at := timestamp(t, "2026-12-09T10:00:30.123456789+08:00")
	event := storedTraffic(t, at, 1, 0, 1, "exit", 1, 20_000_000)
	raw, err := encodeStoredEvent(event, false)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := encodeStoredEvent(event, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(compressed) >= len(raw)/2 {
		t.Fatal("repeated traffic clocks were not compacted")
	}
	for _, data := range [][]byte{raw, compressed} {
		var decoded Event
		if err := decodeStoredEvent(data, &decoded); err != nil || !reflect.DeepEqual(event, decoded) {
			t.Fatalf("lossy detail encoding: %v", err)
		}
	}
	compressed[len(compressed)-8] ^= 1
	var decoded Event
	if err := decodeStoredEvent(compressed, &decoded); err == nil {
		t.Fatal("corrupted compressed detail was accepted")
	}
}

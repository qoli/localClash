package smartobserve

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"sync"
)

var eventWriters = sync.Pool{New: func() any { writer, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed); return writer }}

// Legacy values stay JSON. Layout-2 detail compresses repeated clocks and
// identities; decoding restores the exact Event, including original times.
func encodeStoredEvent(e Event, compressed bool) ([]byte, error) {
	data, err := json.Marshal(e)
	if err != nil || !compressed {
		return data, err
	}
	var buffer bytes.Buffer
	writer := eventWriters.Get().(*gzip.Writer)
	writer.Reset(&buffer)
	_, err = writer.Write(data)
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	eventWriters.Put(writer)
	return buffer.Bytes(), err
}

func decodeStoredEvent(data []byte, e *Event) error {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		decoded, err := io.ReadAll(reader)
		if closeErr := reader.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		data = decoded
	}
	return json.Unmarshal(data, e)
}

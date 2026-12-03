package mihomoapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadJSONRequiresCompleteLargeSnapshots(t *testing.T) {
	for _, mode := range []string{"complete", "truncated", "extra_value", "unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			payload := strings.Repeat("x", DefaultMaxBytes+100)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("missing auth")
				}
				if mode == "unauthorized" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if mode == "truncated" {
					w.Write([]byte(`{"payload":"` + payload))
					return
				}
				json.NewEncoder(w).Encode(map[string]string{"payload": payload})
				if mode == "extra_value" {
					w.Write([]byte(`{}`))
				}
			}))
			defer server.Close()
			client, _ := New(server.URL, "fixture")
			var value struct{ Payload string }
			err := client.ReadJSON(t.Context(), "/proxies", &value)
			if mode == "complete" {
				if err != nil || value.Payload != payload {
					t.Fatalf("large snapshot was truncated: %d, %v", len(value.Payload), err)
				}
			} else if err == nil {
				t.Fatal("incomplete/failed source was accepted")
			}
		})
	}
}

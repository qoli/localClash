package subdownload

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"localclash/internal/subscriptions"
)

func TestDownloadUsesDefaultUserAgent(t *testing.T) {
	var gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.UserAgent()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxies:\n  - name: test\n    type: ss\n"))
	}))
	defer server.Close()

	output := filepath.Join(t.TempDir(), "subscription.gob")
	result, err := Download(context.Background(), Options{
		URL:        server.URL,
		OutputPath: output,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotUA != subscriptions.DefaultUserAgent {
		t.Fatalf("User-Agent = %q, want %q", gotUA, subscriptions.DefaultUserAgent)
	}
	if result.BytesWritten == 0 {
		t.Fatal("expected non-empty download")
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRejectsEmptyResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, err := Download(context.Background(), Options{
		URL:        server.URL,
		OutputPath: filepath.Join(t.TempDir(), "subscription.gob"),
	})
	if err == nil {
		t.Fatal("expected empty response error")
	}
}

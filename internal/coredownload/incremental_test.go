package coredownload

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"localclash/internal/updateproof"
)

func TestMetaIncrementalChecksArchiveAndLocalIdentity(t *testing.T) {
	var zip bytes.Buffer
	gz := gzip.NewWriter(&zip)
	if _, err := gz.Write([]byte("candidate")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := smartSHA(zip.Bytes())
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/archive" {
			downloads.Add(1)
			w.Write(zip.Bytes())
			return
		}
		fmt.Fprintf(w, `{"tag_name":"v1.19.24","assets":[{"name":"mihomo-linux-amd64-v1-v1.19.24.gz","browser_download_url":"http://%s/archive","digest":"sha256:%s"}]}`, r.Host, sum)
	}))
	defer server.Close()
	t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", server.URL)
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	dir := t.TempDir()
	installed := filepath.Join(dir, "installed")
	if err := os.WriteFile(installed, []byte("candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	proof := updateproof.Receipt{Source: sum, Local: updateproof.File(installed)}
	if err := proof.Save(installed + ".release.json"); err != nil {
		t.Fatal(err)
	}
	opts := Options{Flavor: FlavorMeta, Target: TargetRouter, TargetArch: "amd64", InstalledPath: installed, OutputPath: filepath.Join(dir, "staged"), Force: true}
	r, err := Download(t.Context(), opts)
	if err != nil || !r[0].Current || downloads.Load() != 0 {
		t.Fatalf("identical %+v %v", r, err)
	}
	if err := os.WriteFile(installed, []byte("different"), 0700); err != nil {
		t.Fatal(err)
	}
	r, err = Download(t.Context(), opts)
	if err != nil || r[0].Current || downloads.Load() != 1 || updateproof.File(opts.OutputPath) != proof.Local {
		t.Fatalf("repair %+v %v", r, err)
	}
	if err := downloadAsset(t.Context(), server.URL+"/archive", "a.gz", filepath.Join(dir, "bad"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("bad archive digest accepted")
	}
}

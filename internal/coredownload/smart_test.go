package coredownload

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"localclash/internal/updatehttp"
)

type smartFixture struct {
	catalog  smartCatalog
	release  release
	binary   []byte
	archive  []byte
	files    map[string][]byte
	requests []string
}

func newSmartFixture(t *testing.T) *smartFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/smart-catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &smartFixture{binary: []byte("verified Smart core payload\n")}
	if err := json.Unmarshal(data, &f.catalog); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(f.binary); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.archive = buf.Bytes()
	base := f.catalog.Cores["linux-arm64"]
	for _, target := range []string{"amd64-v3", "amd64-v1-go123", "amd64-v1", "arm64", "mips-hardfloat", "mips-softfloat", "mipsle-hardfloat", "mipsle-softfloat"} {
		core := base
		core.Target.ID, core.Target.Output = "linux-"+target, target
		core.Archive = smartFile{File: "mihomo-linux-" + target + "-" + core.Version + ".gz", SHA256: smartSHA(f.archive), Bytes: int64(len(f.archive))}
		core.Binary = smartFile{File: "mihomo", SHA256: smartSHA(f.binary), Bytes: int64(len(f.binary))}
		f.catalog.Cores[core.Target.ID] = core
	}
	return f
}

func smartSHA(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (f *smartFixture) serve(t *testing.T) {
	t.Helper()
	catalog, err := json.Marshal(f.catalog)
	if err != nil {
		t.Fatal(err)
	}
	f.files = map[string][]byte{"catalog.json": catalog}
	for _, core := range f.catalog.Cores {
		f.files[core.Archive.File] = f.archive
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests = append(f.requests, r.URL.Path)
		switch {
		case r.URL.Path == "/repos/"+smartRepository+"/releases":
			json.NewEncoder(w).Encode([]map[string]any{
				{"tag_name": "older-stable", "published_at": "2026-12-03T12:00:00Z"},
				{"tag_name": "draft", "draft": true},
				{"tag_name": f.release.TagName, "prerelease": f.release.Prerelease, "published_at": "2026-12-04T23:51:35Z"},
			})
		case r.URL.Path == "/repos/"+smartRepository+"/releases/tags/"+f.release.TagName:
			json.NewEncoder(w).Encode(f.release)
		case strings.HasPrefix(r.URL.Path, "/assets/"):
			if data, ok := f.files[strings.TrimPrefix(r.URL.Path, "/assets/")]; ok {
				w.Write(data)
			} else {
				http.NotFound(w, r)
			}
		default:
			t.Errorf("unexpected Smart request: %s", r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	f.release = release{TagName: "smart-test", Prerelease: true}
	for name, data := range f.files {
		f.release.Assets = append(f.release.Assets, asset{Name: name, BrowserDownloadURL: server.URL + "/assets/" + name,
			Size: int64(len(data)), Digest: "sha256:" + smartSHA(data)})
	}
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", server.URL)
}

func TestSmartDownloadUsesMaintenanceCatalog(t *testing.T) {
	for _, tt := range []struct{ arch, want string }{
		{"x86_64", "amd64-v1"}, {"aarch64", "arm64"}, {"mips", "mips-softfloat"}, {"mipsle", "mipsle-softfloat"}, {"unsupported", ""},
	} {
		t.Run(tt.arch, func(t *testing.T) {
			f := newSmartFixture(t)
			f.serve(t)
			results, err := Download(context.Background(), Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: tt.arch,
				Repo: "example/meta", SmartBranch: "other", DryRun: true})
			if tt.want == "" {
				if err == nil || !strings.Contains(err.Error(), "no core for exact target") {
					t.Fatalf("missing target error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := results[0]
			if got.Version != "smart-test" || got.AssetName != f.catalog.Cores["linux-"+tt.want].Archive.File ||
				got.Provenance.Repository != smartRepository || !got.Provenance.Prerelease || got.Provenance.BinarySHA != smartSHA(f.binary) {
				t.Fatalf("Smart selection = %+v, provenance=%+v", got, got.Provenance)
			}
			if want := []string{"/repos/" + smartRepository + "/releases", "/repos/" + smartRepository + "/releases/tags/smart-test", "/assets/catalog.json"}; !reflect.DeepEqual(f.requests, want) {
				t.Fatalf("dry-run requests = %v, want %v", f.requests, want)
			}
		})
	}
}

func TestSmartDownloadExactReleaseVerifiesAndReplaces(t *testing.T) {
	f := newSmartFixture(t)
	f.serve(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "lc-mihomo-smart")
	if err := os.WriteFile(path, []byte("old core"), 0o755); err != nil {
		t.Fatal(err)
	}
	results, err := Download(context.Background(), Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: "amd64",
		Version: "smart-test", OutputPath: path, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if !bytes.Equal(data, f.binary) || info.Mode().Perm() != 0o755 || results[0].Provenance.BinarySHA != smartSHA(data) {
		t.Fatalf("downloaded payload or mode mismatch: %q, %v", data, info.Mode())
	}
	if f.requests[0] != "/repos/"+smartRepository+"/releases/tags/smart-test" {
		t.Fatalf("explicit release requests = %v", f.requests)
	}
	assertSmartFiles(t, dir)
}

func TestSmartDownloadIntegrityFailuresPreserveCurrentCore(t *testing.T) {
	for _, kind := range []string{"catalog", "archive", "binary", "binary-size", "archive-metadata", "missing-digest", "missing-catalog", "incomplete", "wrong-target", "wrong-version", "invalid-identity"} {
		t.Run(kind, func(t *testing.T) {
			f := newSmartFixture(t)
			core := f.catalog.Cores["linux-amd64-v1"]
			switch kind {
			case "binary":
				core.Binary.SHA256 = strings.Repeat("0", 64)
			case "binary-size":
				core.Binary.Bytes--
			case "archive-metadata":
				core.Archive.SHA256 = strings.Repeat("0", 64)
			case "incomplete":
				f.catalog.Status = "selected-artifacts"
			case "wrong-target":
				core.Target.Output = "amd64-v3"
			case "wrong-version":
				core.Version = "old-version"
			case "invalid-identity":
				f.catalog.Identity.UpstreamCommit = "d7"
			}
			f.catalog.Cores["linux-amd64-v1"] = core
			f.serve(t)
			switch kind {
			case "catalog":
				f.files["catalog.json"] = []byte("tampered catalog")
			case "archive":
				f.files[core.Archive.File] = []byte("tampered archive")
			case "missing-digest":
				for i := range f.release.Assets {
					if f.release.Assets[i].Name == "catalog.json" {
						f.release.Assets[i].Digest = ""
					}
				}
			case "missing-catalog":
				f.release.Assets = nil
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "lc-mihomo-smart")
			const old = "existing executable must survive"
			if err := os.WriteFile(path, []byte(old), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := Download(context.Background(), Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: "amd64", OutputPath: path, Force: true})
			wantError := map[string]string{
				"catalog": "integrity failed", "archive": "integrity failed", "binary": "integrity failed", "binary-size": "integrity failed",
				"archive-metadata": "catalog/release checksum mismatch", "missing-digest": "requires URL, size and SHA256 digest",
				"missing-catalog": "is missing catalog.json", "incomplete": "requires a complete schema-1 catalog",
				"wrong-target": "core identity mismatch", "wrong-version": "core identity mismatch", "invalid-identity": "invalid source/build identity",
			}[kind]
			if err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("invalid Smart release error = %v, want %q", err, wantError)
			}
			if got, _ := os.ReadFile(path); string(got) != old {
				t.Fatalf("failure replaced existing executable: %q", got)
			}
			for _, request := range f.requests {
				if strings.Contains(request, "/tags/") && request != "/repos/"+smartRepository+"/releases/tags/smart-test" || strings.Contains(request, "mihomo-Alpha") {
					t.Fatalf("failed new release selected another source: %v", f.requests)
				}
			}
			assertSmartFiles(t, dir)
		})
	}
}

func assertSmartFiles(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name() != "lc-mihomo-smart" {
		t.Fatalf("unexpected download files after completion: %v", files)
	}
}

func TestSmartProxyBodyFailure(t *testing.T) {
	for _, mode := range []string{"interrupted", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			f := newSmartFixture(t)
			f.serve(t)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodConnect {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				name := filepath.Base(r.URL.Path)
				data := f.files[name]
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				if name == "catalog.json" {
					w.Write(data)
				} else if mode == "interrupted" {
					w.Write([]byte("partial"))
				} else {
					w.Write(bytes.Repeat([]byte("x"), len(data)))
				}
			}))
			defer proxy.Close()
			controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"mixed-port":%d}`, proxy.Listener.Addr().(*net.TCPAddr).Port)
			}))
			defer controller.Close()
			dir := t.TempDir()
			config := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(config, []byte("external-controller: "+controller.Listener.Addr().String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, closeIdle, err := updatehttp.Prefer(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			defer closeIdle()
			dest := filepath.Join(dir, "lc-mihomo-smart")
			_, err = Download(ctx, Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: "amd64", Version: "smart-test", OutputPath: dest, Force: true})
			if mode == "corrupt" {
				if err == nil || !strings.Contains(err.Error(), "integrity failed") || len(f.requests) != 1 {
					t.Fatalf("expected terminal integrity error, got %v, requests %v", err, f.requests)
				}
				return
			}
			got, readErr := os.ReadFile(dest)
			if err != nil || readErr != nil || !bytes.Equal(got, f.binary) || len(f.requests) != 2 {
				t.Fatalf("failed to restart partial archive on normal route: %v, %v, requests %v", err, readErr, f.requests)
			}
		})
	}
}

func TestSmartCurrentSkipsArchiveOnlyForMatchingExecutable(t *testing.T) {
	f := newSmartFixture(t)
	f.serve(t)
	installed := filepath.Join(t.TempDir(), "installed")
	output := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(installed, f.binary, 0755); err != nil {
		t.Fatal(err)
	}
	opts := Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: "amd64", InstalledPath: installed, OutputPath: output, Force: true}
	result, err := Download(t.Context(), opts)
	if err != nil || !result[0].Current || result[0].Provenance == nil || len(f.requests) != 3 {
		t.Fatalf("no-op: %+v %v %v", result, err, f.requests)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("no-op wrote candidate")
	}
	if err := os.WriteFile(installed, []byte("changed"), 0755); err != nil {
		t.Fatal(err)
	}
	result, err = Download(t.Context(), opts)
	if err != nil || result[0].Current || len(f.requests) != 7 {
		t.Fatalf("repair: %+v %v %v", result, err, f.requests)
	}
}

func TestSmartRetryRechecksCatalogAndCandidate(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		t.Run(fmt.Sprint(tamper), func(t *testing.T) {
			f := newSmartFixture(t)
			f.serve(t)
			candidate := filepath.Join(t.TempDir(), "retry")
			payload := f.binary
			if tamper {
				payload = []byte("stale")
			}
			if err := os.WriteFile(candidate, payload, 0700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(t.TempDir(), "selected")
			results, err := Download(t.Context(), Options{Flavor: FlavorSmart, Target: TargetRouter, TargetArch: "amd64", RetryPath: candidate, OutputPath: output, Force: true})
			if err != nil || results[0].Reused == tamper {
				t.Fatalf("retry %+v, %v", results, err)
			}
			got, err := os.ReadFile(output)
			if err != nil || !bytes.Equal(got, f.binary) {
				t.Fatalf("stale candidate: %v", err)
			}
			if (!tamper && len(f.requests) != 3) || (tamper && len(f.requests) != 4) {
				t.Fatalf("requests %v", f.requests)
			}
		})
	}
}

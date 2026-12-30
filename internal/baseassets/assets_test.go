package baseassets

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"localclash/internal/poolcontract"
)

func TestExtractIncompleteAssetPreservesExistingFile(t *testing.T) {
	dir := t.TempDir()
	const name = "ASN.mmdb"
	target := filepath.Join(dir, name)
	old := []byte("existing database used by the running runtime")
	if err := os.WriteFile(target, old, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 128}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("incomplete")); err != nil {
		t.Fatal(err)
	}
	// End the compressed stream before the declared tar entry is complete.
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "incomplete.tar.gz")
	if err := os.WriteFile(path, archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := extractTarGz(path, dir)
	if err == nil || len(files) != 0 {
		t.Fatalf("extraction = %v, %v, want incomplete entry failure", files, err)
	}
	after, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !bytes.Equal(got, old) {
		t.Fatal("failed extraction replaced or modified the existing database")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files leaked: entries=%v error=%v", entries, err)
	}
}

func TestReplaceAssetPreservesOpenReader(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ASN.mmdb")
	old := []byte("existing database used by the running runtime")
	if err := os.WriteFile(target, old, 0o644); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := replaceAsset(target, 0o640, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("existing reader = %q, %v, want unchanged database", got, err)
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != "new" {
		t.Fatalf("new reader = %q, %v", got, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("replacement mode: info=%v error=%v", info, err)
	}
}

func TestInstallDownloadsAndExtractsBaseAssets(t *testing.T) {
	archive := testArchive(t)
	sum := sha256.Sum256(archive)
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			fmt.Fprintf(w, `{"version":"v-test","base_assets":{"filename":"assets.tar.gz","url":"%s/assets.tar.gz","sha256":"%s"}}`, "http://"+r.Host, hex.EncodeToString(sum[:]))
		case "/assets.tar.gz":
			downloads.Add(1)
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	result, err := Install(context.Background(), Options{
		ManifestURL: server.URL + "/manifest.json",
		OutputDir:   dir,
	})
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if result.Version != "v-test" || result.Extracted == 0 {
		t.Fatalf("result = %+v", result)
	}
	status := Status(dir)
	if !status.Installed {
		t.Fatalf("status = %+v, want installed", status)
	}
	if status.DefaultPatchCount != 1 || !status.DefaultPatchesInstalled {
		t.Fatalf("default patch status = count %d installed %v, want 1/true", status.DefaultPatchCount, status.DefaultPatchesInstalled)
	}

	manifestPath := filepath.Join(t.TempDir(), "release.json")
	manifestData := fmt.Sprintf(`{"version":"v-test","base_assets":{"filename":"assets.tar.gz","url":"%s/assets.tar.gz","sha256":"%x"}}`, server.URL, sum)
	if err := os.WriteFile(manifestPath, []byte(manifestData), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{ManifestPath: manifestPath, OutputDir: dir, Force: true}
	current, err := Install(context.Background(), opts)
	if err != nil || !current.AlreadyReady || downloads.Load() != 1 {
		t.Fatalf("current install = %+v, downloads=%d, err=%v", current, downloads.Load(), err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".runtime", "mihomo", "ASN.mmdb"), []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	repaired, err := Install(context.Background(), opts)
	if err != nil || repaired.AlreadyReady || downloads.Load() != 2 {
		t.Fatalf("repair install = %+v, downloads=%d, err=%v", repaired, downloads.Load(), err)
	}
}

func TestStatusReportsMissingJSONAssets(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "policy-templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy-templates", "minimal.yaml"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	status := Status(dir)
	if status.Installed {
		t.Fatalf("status = %+v, want missing json assets", status)
	}
	if len(status.Missing) == 0 || status.Missing[0] != filepath.Join("policy-templates", "localclash-default.json") {
		t.Fatalf("missing = %+v", status.Missing)
	}
}

func TestStatusRequiresTheEntireInheritedCatalog(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "legacy.tar.gz")
	if err := os.WriteFile(archive, testArchive(t), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractTarGz(archive, dir); err != nil {
		t.Fatal(err)
	}
	// A real upgrade can leave the old fragment directory in place.
	templates := filepath.Join(dir, "policy-templates")
	if err := os.Remove(filepath.Join(templates, "localclash-default.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(templates, os.DirFS("../../policy-templates")); err != nil {
		t.Fatal(err)
	}
	if got := Status(dir); !got.DefaultPatchesInstalled || got.DefaultPatchCount != 35 {
		t.Fatalf("inherited template not ready: %+v", got)
	}
	for _, name := range []string{"minimal.json", "pools/smtp.json", "groups/ai.json", "groups/netflix.json"} {
		path := filepath.Join(templates, name)
		if err := os.Rename(path, path+".bak"); err != nil {
			t.Fatal(err)
		}
		got := Status(dir)
		if got.Installed || got.DefaultPatchesInstalled || !reflect.DeepEqual(got.Missing, []string{filepath.Join("policy-templates", name)}) {
			t.Errorf("missing %s: %+v", name, got)
		}
		if err := os.Rename(path+".bak", path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDownloadCandidatesUsesDefaultGitHubReleaseMirrors(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", "")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json")
	want := []string{
		"https://gh-proxy.com/https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
		"https://gh-proxy.org/https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
		"https://ghproxy.vip/https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
		"https://ghfast.top/https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
		"https://proxy.vvvv.ee/https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
		"https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
	assertNoOldDefaultMirrors(t, got)
}

func TestDownloadCandidatesCanDisableMirrors(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", "https://mirror.example/https://github.com")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "direct")

	got := downloadCandidates("https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json")
	want := []string{"https://github.com/qoli/localClash/releases/latest/download/localclash-release-manifest.json"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
}

func testArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"policy-templates/localclash-default.json":      `{"patches":[{"path":"localclash-default.d/00.json"}]}`,
		"policy-templates/localclash-default.d/00.json": `{"id":"p","config":{}}`,
		"rule-sources/v2fly-dlc.json":                   `{"version":1}`,
		".runtime/mihomo/Country.mmdb":                  "country",
		".runtime/mihomo/geoip.dat":                     "geoip",
		".runtime/mihomo/geosite.dat":                   "geosite",
		".runtime/mihomo/ASN.mmdb":                      "asn",
	}
	worker := poolcontract.WorkerPath(".")
	files[worker] = "pool worker"
	for name, body := range files {
		mode := int64(0o644)
		if name == worker {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertNoOldDefaultMirrors(t *testing.T, candidates []string) {
	t.Helper()
	for _, candidate := range candidates {
		for _, oldMirror := range []string{"gh.llkk.cc", "v1.ax", "ghp.xptvhelper.link", "ghproxy.imciel.com", "gitproxy.mrhjx.cn", "gh.jasonzeng.dev", "gh.monlor.com", "gh.noki.icu"} {
			if strings.Contains(candidate, oldMirror) {
				t.Fatalf("candidate %q contains old mirror %q", candidate, oldMirror)
			}
		}
	}
}

func TestBadArchiveFallsThroughBeforeCommit(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	t.Setenv("LOCALCLASH_MIRROR_CACHE_DIR", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch strings.Split(r.URL.Path, "/")[1] {
		case "blocked":
			w.WriteHeader(403)
		case "limited":
			w.WriteHeader(429)
		case "corrupt":
			fmt.Fprint(w, "<html>blocked</html>")
		default:
			fmt.Fprint(w, "valid")
		}
	}))
	defer server.Close()
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", server.URL+"/blocked "+server.URL+"/limited "+server.URL+"/corrupt "+server.URL+"/good")
	const origin = "https://github.com/test/release"
	path := filepath.Join(t.TempDir(), "asset")
	for _, want := range []int32{4, 5} {
		if err := downloadFile(t.Context(), origin, path, fmt.Sprintf("%x", sha256.Sum256([]byte("valid")))); err != nil {
			t.Fatal(err)
		}
		if requests.Load() != want {
			t.Fatalf("expected %d requests, got %d", want, requests.Load())
		}
	}
}

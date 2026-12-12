package coredownload

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestSelectAssetPrefersDefaultVariant(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-darwin-arm64-go124-v1.19.24.gz"},
		{Name: "mihomo-darwin-arm64-v1.19.24.gz", BrowserDownloadURL: "https://example.test/darwin-arm64"},
	}

	got, err := selectAsset(assets, "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got.BrowserDownloadURL != "https://example.test/darwin-arm64" {
		t.Fatalf("selected %q, want default darwin arm64 asset", got.Name)
	}
}

func TestSelectAssetUsesConservativeLinuxAMD64V1(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-linux-amd64-v3-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v3"},
		{Name: "mihomo-linux-amd64-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64"},
		{Name: "mihomo-linux-amd64-compatible-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-compatible"},
		{Name: "mihomo-linux-amd64-v1-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v1"},
	}

	got, err := selectAsset(assets, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got.BrowserDownloadURL != "https://example.test/linux-amd64-v1" {
		t.Fatalf("selected %q, want conservative linux amd64-v1 asset", got.Name)
	}
}

func TestSelectAssetNormalizesX8664ToLinuxAMD64V1(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-linux-amd64-v3-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v3"},
		{Name: "mihomo-linux-amd64-v1-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v1"},
	}

	got, err := selectAssetForTarget(assets, "linux", "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	if got.Target != "amd64-v1" {
		t.Fatalf("target = %q, want amd64-v1", got.Target)
	}
	if got.DetectedArch != "x86_64" {
		t.Fatalf("detected arch = %q, want x86_64", got.DetectedArch)
	}
	if got.Asset.BrowserDownloadURL != "https://example.test/linux-amd64-v1" {
		t.Fatalf("selected %q, want linux amd64-v1 asset", got.Asset.Name)
	}
}

func TestSelectAssetRequiresExactLinuxAMD64V1Token(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-linux-amd64-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64"},
		{Name: "mihomo-linux-amd64-compatible-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-compatible"},
		{Name: "mihomo-linux-amd64-v2-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v2"},
		{Name: "mihomo-linux-amd64-v3-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v3"},
	}

	_, err := selectAsset(assets, "linux", "amd64")
	if err == nil {
		t.Fatal("expected missing amd64-v1 asset to fail")
	}
	if !strings.Contains(err.Error(), `exact target "amd64-v1"`) {
		t.Fatalf("error = %q, want exact target amd64-v1", err)
	}
}

func TestSelectAssetChoosesLinuxAMD64V1WhenV3AppearsFirst(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-linux-amd64-v3-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v3"},
		{Name: "mihomo-linux-amd64-v1-v1.19.25.gz", BrowserDownloadURL: "https://example.test/linux-amd64-v1"},
	}

	got, err := selectAsset(assets, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got.BrowserDownloadURL != "https://example.test/linux-amd64-v1" {
		t.Fatalf("selected %q, want linux amd64-v1 asset", got.Name)
	}
}

func TestSelectAssetNormalizesAarch64(t *testing.T) {
	assets := []asset{
		{Name: "mihomo-linux-arm64-v1.19.24.gz", BrowserDownloadURL: "https://example.test/linux-arm64"},
	}

	got, err := selectAsset(assets, "linux", "aarch64")
	if err != nil {
		t.Fatal(err)
	}
	if got.BrowserDownloadURL != "https://example.test/linux-arm64" {
		t.Fatalf("selected %q, want linux arm64 asset", got.Name)
	}
}

func TestSelectAssetKeepsNonX86LinuxTargets(t *testing.T) {
	tests := []struct {
		name       string
		targetArch string
		assetName  string
	}{
		{name: "arm64", targetArch: "arm64", assetName: "mihomo-linux-arm64-v1.19.25.gz"},
		{name: "mips64", targetArch: "mips64", assetName: "mihomo-linux-mips64-v1.19.25.gz"},
		{name: "riscv64", targetArch: "riscv64", assetName: "mihomo-linux-riscv64-v1.19.25.gz"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectAssetForTarget([]asset{{Name: tt.assetName, BrowserDownloadURL: "https://example.test/" + tt.targetArch}}, "linux", tt.targetArch)
			if err != nil {
				t.Fatal(err)
			}
			if got.Target != tt.targetArch {
				t.Fatalf("target = %q, want %q", got.Target, tt.targetArch)
			}
			if got.Asset.Name != tt.assetName {
				t.Fatalf("selected %q, want %q", got.Asset.Name, tt.assetName)
			}
		})
	}
}

func TestNormalizeOptionsUsesCurrentPlatformDefaults(t *testing.T) {
	got := normalizeOptions(Options{})
	if got.TargetOS == "" {
		t.Fatal("TargetOS should default to runtime OS")
	}
	if got.TargetArch == "" {
		t.Fatal("TargetArch should default to runtime arch")
	}
	if got.OutputDir != "bin" {
		t.Fatalf("OutputDir = %q, want bin", got.OutputDir)
	}
	if got.Flavor != FlavorMeta {
		t.Fatalf("Flavor = %q, want meta", got.Flavor)
	}
	if got.Target != TargetHost {
		t.Fatalf("Target = %q, want host", got.Target)
	}
}

func TestNormalizeOptionsUsesWindowsExeDefault(t *testing.T) {
	got := normalizeOptions(Options{TargetOS: "Windows", TargetArch: "amd64", Flavor: FlavorMeta})
	want := filepath.Join("bin", "windows-amd64", "lc-mihomo-meta.exe")
	if path := outputPath(got, FlavorMeta); path != want {
		t.Fatalf("OutputPath = %q, want %q", path, want)
	}
}

func TestOutputPathUsesPlatformFlavorNames(t *testing.T) {
	opts := normalizeOptions(Options{TargetOS: "linux", TargetArch: "arm64"})
	if got := outputPath(opts, FlavorMeta); got != filepath.Join("bin", "linux-arm64", "lc-mihomo-meta") {
		t.Fatalf("meta output path = %q", got)
	}
	if got := outputPath(opts, FlavorSmart); got != filepath.Join("bin", "linux-arm64", "lc-mihomo-smart") {
		t.Fatalf("smart output path = %q", got)
	}
}

func TestEffectiveFlavorsDefaultsHostToMetaOnly(t *testing.T) {
	opts := normalizeOptions(Options{Target: TargetHost, TargetOS: "darwin", TargetArch: "arm64"})
	got := effectiveFlavors(opts)
	if len(got) != 1 || got[0] != FlavorMeta {
		t.Fatalf("flavors = %+v, want host meta only", got)
	}
}

func TestEffectiveFlavorsDefaultsRouterToMetaOnly(t *testing.T) {
	opts := normalizeOptions(Options{Target: TargetRouter, TargetArch: "arm64"})
	got := effectiveFlavors(opts)
	if opts.TargetOS != "linux" {
		t.Fatalf("router OS = %q, want linux", opts.TargetOS)
	}
	if len(got) != 1 || got[0] != FlavorMeta {
		t.Fatalf("flavors = %+v, want router meta only", got)
	}
}

func TestEffectiveFlavorsExplicitAllDownloadsBothRouterCores(t *testing.T) {
	got := effectiveFlavors(normalizeOptions(Options{Target: TargetRouter, Flavor: FlavorAll}))
	if !reflect.DeepEqual(got, []string{FlavorMeta, FlavorSmart}) {
		t.Fatalf("explicit all = %v", got)
	}
}

func TestOpenClashCoreAssetNameRejectsNonLinuxSmart(t *testing.T) {
	if _, err := openClashCoreAssetName("darwin", "arm64"); err == nil {
		t.Fatal("expected non-linux smart core error")
	}
}

func TestOpenClashCoreAssetNameUsesLinuxArm64(t *testing.T) {
	got, err := openClashCoreAssetName("linux", "aarch64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "clash-linux-arm64.tar.gz" {
		t.Fatalf("asset = %q, want clash-linux-arm64.tar.gz", got)
	}
}

func TestRouterMetaLinuxAMD64UsesGitHubReleaseSelection(t *testing.T) {
	opts := normalizeOptions(Options{Target: TargetRouter, TargetArch: "x86_64", Flavor: FlavorMeta, Version: "latest", Repo: "MetaCubeX/mihomo"})
	if shouldUseOpenClashMeta(opts) {
		t.Fatal("router meta linux amd64 should use exact GitHub amd64-v1 release selection, not OpenClash amd64 asset")
	}
}

func TestRouterMetaNonX86KeepsOpenClashSelection(t *testing.T) {
	opts := normalizeOptions(Options{Target: TargetRouter, TargetArch: "arm64", Flavor: FlavorMeta, Version: "latest", Repo: "MetaCubeX/mihomo"})
	if !shouldUseOpenClashMeta(opts) {
		t.Fatal("router meta non-x86 target should keep existing OpenClash selection")
	}
}

func TestValidateRejectsHostSmartOnNonLinux(t *testing.T) {
	opts := normalizeOptions(Options{Flavor: FlavorSmart, TargetOS: "darwin", TargetArch: "arm64"})
	if err := opts.validate(); err == nil {
		t.Fatal("expected non-linux smart validation error")
	}
}

func TestDefaultHostOutputPathIncludesCurrentPlatform(t *testing.T) {
	opts := normalizeOptions(Options{})
	want := filepath.Join("bin", runtime.GOOS+"-"+runtime.GOARCH, "lc-mihomo-meta")
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	if got := outputPath(opts, FlavorMeta); got != want {
		t.Fatalf("host output path = %q, want %q", got, want)
	}
}

func TestDownloadCandidatesUsesDefaultGitHubReleaseMirrors(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", "")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz")
	want := []string{
		"https://gh-proxy.com/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://gh-proxy.org/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://ghproxy.vip/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://ghfast.top/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://proxy.vvvv.ee/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
	assertNoOldDefaultMirrors(t, got)
}

func TestDownloadCandidatesUsesDefaultGitHubAPIMirrors(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", "")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://api.github.com/repos/MetaCubeX/mihomo/releases/latest")
	want := []string{
		"https://gh-proxy.com/https://api.github.com/repos/MetaCubeX/mihomo/releases/latest",
		"https://gh-proxy.org/https://api.github.com/repos/MetaCubeX/mihomo/releases/latest",
		"https://proxy.vvvv.ee/https://api.github.com/repos/MetaCubeX/mihomo/releases/latest",
		"https://v4.gh-proxy.org/https://api.github.com/repos/MetaCubeX/mihomo/releases/latest",
		"https://api.github.com/repos/MetaCubeX/mihomo/releases/latest",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
	assertNoOldDefaultMirrors(t, got)
}

func TestDownloadCandidatesMirrorsGitHubReleaseBeforeDirect(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", "https://mirror.example/https://github.com")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz")
	want := []string{
		"https://mirror.example/https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
		"https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
}

func TestDownloadCandidatesCanDisableMirrors(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", "https://mirror.example/https://github.com")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "direct")

	got := downloadCandidates("https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz")
	want := []string{"https://github.com/MetaCubeX/mihomo/releases/download/v1/mihomo.gz"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
}

func TestRawMirrorCandidatesUseDefaultMirrorsAndJsdelivr(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RAW_MIRRORS", "")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version")
	want := []string{
		"https://gh-proxy.com/https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
		"https://gh-proxy.org/https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
		"https://ghproxy.vip/https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
		"https://fastly.jsdelivr.net/gh/vernesong/OpenClash@core/master/core_version",
		"https://proxy.vvvv.ee/https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
		"https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
	assertNoOldDefaultMirrors(t, got)
}

func TestRawMirrorCandidatesIncludeJsdelivrShape(t *testing.T) {
	t.Setenv("LOCALCLASH_GITHUB_RAW_MIRRORS", "https://fastly.jsdelivr.net/gh")
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")

	got := downloadCandidates("https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version")
	want := []string{
		"https://fastly.jsdelivr.net/gh/vernesong/OpenClash@core/master/core_version",
		"https://raw.githubusercontent.com/vernesong/OpenClash/core/master/core_version",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %#v, want %#v", got, want)
	}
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

func TestOpenClashVersionRejectsBadMetadata(t *testing.T) {
	for _, body := range []string{"pass", "<html>blocked</html>", "403 Forbidden", "not-a-version", "alpha-gbc76c13", "v1.19.34"} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, body) }))
			defer srv.Close()
			got, err := fetchOpenClashCoreVersionURL(t.Context(), srv.URL, FlavorMeta)
			valid := body == "alpha-gbc76c13" || body == "v1.19.34"
			if valid != (err == nil) || (valid && got != body) {
				t.Fatalf("got %q err=%v", got, err)
			}
		})
	}
}

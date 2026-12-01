package coredownload

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const smartRepository = "qoli/mihomo-smart-maintenance"

// SmartProvenance records the published source and build identity alongside the
// existing update result; the selected core still uses the managed binary path.
type SmartProvenance struct {
	Repository       string `json:"repository"`
	Prerelease       bool   `json:"prerelease"`
	CoreVersion      string `json:"core_version"`
	UpstreamCommit   string `json:"upstream_commit"`
	PatchManifestSHA string `json:"patch_manifest_sha256"`
	SourceTree       string `json:"source_tree"`
	BuildSourceTree  string `json:"build_source_tree"`
	RecipeSHA        string `json:"recipe_sha256"`
	CatalogSHA       string `json:"catalog_sha256"`
	ArchiveSHA       string `json:"archive_sha256"`
	BinarySHA        string `json:"binary_sha256"`
}

type smartFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type smartCatalog struct {
	SchemaVersion  int      `json:"schema_version"`
	Status         string   `json:"status"`
	MissingTargets []string `json:"missing_targets"`
	Identity       struct {
		UpstreamCommit string `json:"upstream_commit"`
		ManifestSHA    string `json:"manifest_sha256"`
		SourceTree     string `json:"source_tree"`
	} `json:"identity"`
	Recipe struct {
		SHA256 string `json:"sha256"`
	} `json:"recipe"`
	BuildSourceTree string `json:"build_source_tree"`
	Cores           map[string]struct {
		Archive smartFile `json:"archive"`
		Binary  smartFile `json:"binary"`
		Version string    `json:"version"`
		Target  struct {
			ID     string `json:"id"`
			GOOS   string `json:"goos"`
			Output string `json:"output"`
		} `json:"target"`
	} `json:"cores"`
}

func downloadSmart(ctx context.Context, opts Options) (Result, error) {
	version := opts.Version
	if opts.Flavor == FlavorAll {
		// --version historically selected only Meta in an all-flavor download.
		version = "latest"
	}
	rel, err := fetchSmartRelease(ctx, version)
	if err != nil {
		return Result{}, err
	}
	catalogAsset, err := namedSmartAsset(rel, "catalog.json")
	if err != nil {
		return Result{}, err
	}
	var data bytes.Buffer
	if err := copySmartAsset(ctx, catalogAsset, &data); err != nil {
		return Result{}, fmt.Errorf("Smart catalog: %w", err)
	}
	var catalog smartCatalog
	if err := json.Unmarshal(data.Bytes(), &catalog); err != nil {
		return Result{}, fmt.Errorf("Smart catalog: %w", err)
	}
	if catalog.SchemaVersion != 1 || catalog.Status != "complete-artifact-set" || len(catalog.MissingTargets) != 0 {
		return Result{}, fmt.Errorf("Smart release %s requires a complete schema-1 catalog", rel.TagName)
	}
	if !validHex(catalog.Identity.UpstreamCommit, 40) || !validHex(catalog.Identity.ManifestSHA, 64) ||
		!validHex(catalog.Identity.SourceTree, 40) || !validHex(catalog.BuildSourceTree, 40) || !validHex(catalog.Recipe.SHA256, 64) {
		return Result{}, fmt.Errorf("Smart release %s has invalid source/build identity", rel.TagName)
	}
	arch := opts.TargetArch
	if arch == "mips" || arch == "mipsle" {
		arch += "-softfloat"
	}
	target, cpu, reason := mihomoReleaseTarget(opts.TargetOS, arch)
	id := opts.TargetOS + "-" + target
	core, ok := catalog.Cores[id]
	if !ok {
		return Result{}, fmt.Errorf("Smart release %s has no core for exact target %q", rel.TagName, id)
	}
	expectedVersion := "smart-u" + catalog.Identity.UpstreamCommit[:12] + "-p" + catalog.Identity.ManifestSHA[:12]
	if core.Target.ID != id || core.Target.GOOS != opts.TargetOS || core.Target.Output != target ||
		core.Version != expectedVersion || core.Archive.File != "mihomo-"+id+"-"+core.Version+".gz" || core.Binary.File != "mihomo" {
		return Result{}, fmt.Errorf("Smart catalog core identity mismatch for %s in %s", id, rel.TagName)
	}
	archive, err := namedSmartAsset(rel, core.Archive.File)
	if err != nil {
		return Result{}, err
	}
	if archive.Digest != "sha256:"+core.Archive.SHA256 || archive.Size != core.Archive.Bytes ||
		!validHex(core.Binary.SHA256, 64) || core.Binary.Bytes <= 0 {
		return Result{}, fmt.Errorf("Smart catalog/release checksum mismatch for %s", archive.Name)
	}
	logSelection(assetSelection{Asset: archive, Target: target, CPULevel: cpu, Reason: reason,
		DetectedOS: opts.TargetOS, DetectedArch: detectedArchForLog(opts.TargetOS, opts.TargetArch)})
	result := Result{
		Version: rel.TagName, AssetName: archive.Name, DownloadURL: archive.BrowserDownloadURL,
		OutputPath: outputPath(opts, FlavorSmart), Flavor: FlavorSmart, Target: opts.Target,
		Provenance: &SmartProvenance{
			Repository: smartRepository, Prerelease: rel.Prerelease, CoreVersion: core.Version,
			UpstreamCommit: catalog.Identity.UpstreamCommit, PatchManifestSHA: catalog.Identity.ManifestSHA,
			SourceTree: catalog.Identity.SourceTree, BuildSourceTree: catalog.BuildSourceTree,
			RecipeSHA: catalog.Recipe.SHA256, CatalogSHA: strings.TrimPrefix(catalogAsset.Digest, "sha256:"),
			ArchiveSHA: core.Archive.SHA256, BinarySHA: core.Binary.SHA256,
		},
	}
	if opts.DryRun {
		return result, nil
	}
	if err := ensureWritableOutput(result.OutputPath, opts.Force); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(filepath.Dir(result.OutputPath), 0o755); err != nil {
		return Result{}, err
	}
	packed, err := os.CreateTemp(filepath.Dir(result.OutputPath), ".smart-archive-*")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(packed.Name())
	defer packed.Close()
	if err := copySmartAsset(ctx, archive, packed); err != nil {
		return Result{}, err
	}
	if _, err := packed.Seek(0, io.SeekStart); err != nil {
		return Result{}, err
	}
	gz, err := gzip.NewReader(packed)
	if err != nil {
		return Result{}, fmt.Errorf("Smart archive %s: %w", archive.Name, err)
	}
	defer gz.Close()
	unpacked, err := os.CreateTemp(filepath.Dir(result.OutputPath), ".smart-core-*")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(unpacked.Name())
	defer unpacked.Close()
	if err := copySmartFile(unpacked, gz, core.Binary); err != nil {
		return Result{}, err
	}
	if err := unpacked.Chmod(0o755); err != nil {
		return Result{}, err
	}
	if err := unpacked.Close(); err != nil {
		return Result{}, err
	}
	if err := os.Rename(unpacked.Name(), result.OutputPath); err != nil {
		return Result{}, err
	}
	return result, nil
}

func fetchSmartRelease(ctx context.Context, version string) (release, error) {
	endpoint := "https://api.github.com/repos/" + smartRepository + "/releases"
	if version != "latest" {
		endpoint += "/tags/" + url.PathEscape(version)
	} else {
		// Public, unauthenticated releases omit drafts. Request only the newest
		// entry rather than all 134 assets for each historical release on a router.
		endpoint += "?per_page=1"
	}
	resp, err := smartResponse(ctx, endpoint)
	if err != nil {
		return release{}, err
	}
	defer resp.Body.Close()
	var selected release
	if version == "latest" {
		// The public list includes Alpha prereleases; /releases/latest excludes them.
		// Select the newest published entry before inspecting its catalog so a bad
		// new release cannot silently select an older build.
		var releases []release
		if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
			return release{}, fmt.Errorf("Smart release list: %w", err)
		}
		for _, rel := range releases {
			if !rel.Draft {
				selected = rel
				break
			}
		}
	} else if err := json.NewDecoder(resp.Body).Decode(&selected); err != nil {
		return release{}, fmt.Errorf("Smart release %s: %w", version, err)
	}
	if selected.TagName == "" || selected.Draft {
		return release{}, fmt.Errorf("no published Smart release for %q in %s", version, smartRepository)
	}
	if version != "latest" && selected.TagName != version {
		return release{}, fmt.Errorf("Smart release tag mismatch: requested %s, received %s", version, selected.TagName)
	}
	return selected, nil
}

func namedSmartAsset(rel release, name string) (asset, error) {
	for _, a := range rel.Assets {
		if a.Name == name {
			if !strings.HasPrefix(a.Digest, "sha256:") || !validHex(strings.TrimPrefix(a.Digest, "sha256:"), 64) || a.Size <= 0 || a.BrowserDownloadURL == "" {
				return asset{}, fmt.Errorf("Smart release %s asset %s requires URL, size and SHA256 digest", rel.TagName, name)
			}
			return a, nil
		}
	}
	return asset{}, fmt.Errorf("Smart release %s is missing %s", rel.TagName, name)
}

func copySmartAsset(ctx context.Context, a asset, out io.Writer) error {
	resp, err := smartResponse(ctx, a.BrowserDownloadURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return copySmartFile(out, resp.Body, smartFile{File: a.Name, SHA256: strings.TrimPrefix(a.Digest, "sha256:"), Bytes: a.Size})
}

func copySmartFile(out io.Writer, in io.Reader, expected smartFile) error {
	h := sha256.New()
	// The published size is the boundary, including one byte to detect excess.
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, expected.Bytes+1))
	if err != nil {
		return fmt.Errorf("Smart %s: %w", expected.File, err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if n != expected.Bytes || actual != expected.SHA256 {
		return fmt.Errorf("Smart %s integrity failed: bytes=%d (want %d), SHA256=%s (want %s)", expected.File, n, expected.Bytes, actual, expected.SHA256)
	}
	return nil
}

func validHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && value == strings.ToLower(value)
}

// Keep the downloader's existing GitHub transport mirrors. Once a response is
// accepted, catalog or payload integrity failures are terminal, outside this loop.
func smartResponse(ctx context.Context, endpoint string) (*http.Response, error) {
	var lastErr error
	for _, candidate := range downloadCandidates(endpoint) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "localclash-core-downloader")
		fmt.Fprintf(os.Stderr, "download: requesting Smart %s\n", candidate)
		resp, err := httpClient().Do(req)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			err = fmt.Errorf("%s: %s", resp.Status, shortHTTPBody(body))
		}
		lastErr = fmt.Errorf("Smart request %s: %w", candidate, err)
		fmt.Fprintln(os.Stderr, lastErr)
	}
	return nil, lastErr
}

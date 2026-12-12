package coredownload

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"localclash/internal/updatehttp"
	"localclash/internal/updateproof"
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
	if err := readSmartResponse(ctx, catalogAsset.BrowserDownloadURL, func(body io.Reader) error {
		data.Reset()
		return copySmartFile(&data, body, smartAssetFile(catalogAsset))
	}); err != nil {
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
	result.Current = executable(opts.InstalledPath) && updateproof.File(opts.InstalledPath) == core.Binary.SHA256
	if opts.DryRun || result.Current {
		return result, nil
	}
	if err := ensureWritableOutput(result.OutputPath, opts.Force); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(filepath.Dir(result.OutputPath), 0o755); err != nil {
		return Result{}, err
	}
	if recoverCandidate(opts.RetryPath, result.OutputPath, core.Binary.SHA256) {
		result.Reused = true
		return result, nil
	}
	packed, err := os.CreateTemp(filepath.Dir(result.OutputPath), ".smart-archive-*")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(packed.Name())
	defer packed.Close()
	if err := readSmartResponse(ctx, archive.BrowserDownloadURL, func(body io.Reader) error {
		if err := packed.Truncate(0); err != nil {
			return err
		}
		if _, err := packed.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return copySmartFile(packed, body, smartAssetFile(archive))
	}); err != nil {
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
	if version == "latest" {
		var err error
		version, err = latestSmartReleaseTag(ctx)
		if err != nil {
			return release{}, err
		}
	}
	endpoint := "https://api.github.com/repos/" + smartRepository + "/releases/tags/" + url.PathEscape(version)
	return updatehttp.Metadata(ctx, endpoint, func(ctx context.Context, u string) (release, error) {
		selected, err := fetchReleaseURL(ctx, u)
		if err != nil {
			return release{}, err
		}
		if selected.Draft || selected.TagName != version {
			return release{}, fmt.Errorf("Smart release tag mismatch: requested %s, received %s", version, selected.TagName)
		}
		if _, err := namedSmartAsset(selected, "catalog.json"); err != nil {
			return release{}, err
		}
		return selected, nil
	})
}

type smartReleaseCandidate struct {
	tagName     string
	id          int64
	publishedAt time.Time
}

func (r smartReleaseCandidate) newerThan(other smartReleaseCandidate) bool {
	return r.publishedAt.After(other.publishedAt) ||
		(r.publishedAt.Equal(other.publishedAt) && r.id > other.id)
}

func latestSmartReleaseTag(ctx context.Context) (string, error) {
	var latest smartReleaseCandidate
	for page := 1; ; page++ {
		// GitHub's list order need not match publication time. Follow every
		// linked page, including Alpha releases, before choosing a tag.
		endpoint := fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=100&page=%d", smartRepository, page)
		type pageResult struct {
			candidate smartReleaseCandidate
			hasNext   bool
		}
		result, err := updatehttp.Metadata(ctx, endpoint, func(ctx context.Context, u string) (pageResult, error) {
			var v pageResult
			err := smartRequest(ctx, u, func(body io.Reader, header http.Header) error {
				var err error
				v.candidate, err = decodeSmartReleasePage(body)
				v.hasNext = smartReleaseHasNextPage(header)
				if err == nil && page == 1 && !v.hasNext && v.candidate.tagName == "" {
					return errors.New("no published Smart release")
				}
				return err
			})
			return v, err
		})
		if err != nil {
			return "", fmt.Errorf("Smart release list page %d: %w", page, err)
		}
		candidate, hasNext := result.candidate, result.hasNext
		if candidate.tagName != "" && (latest.tagName == "" || candidate.newerThan(latest)) {
			latest = candidate
		}
		if !hasNext {
			break
		}
	}
	if latest.tagName == "" {
		return "", fmt.Errorf("no published Smart release for %q in %s", "latest", smartRepository)
	}
	return latest.tagName, nil
}

func decodeSmartReleasePage(body io.Reader) (smartReleaseCandidate, error) {
	decoder := json.NewDecoder(body)
	start, err := decoder.Token()
	if err != nil {
		return smartReleaseCandidate{}, err
	}
	if start != json.Delim('[') {
		return smartReleaseCandidate{}, fmt.Errorf("expected a release array")
	}
	var latest smartReleaseCandidate
	for decoder.More() {
		// Stream only selection metadata: each release has a large asset list
		// that the router only needs for the winning tag.
		var row struct {
			ID          int64  `json:"id"`
			TagName     string `json:"tag_name"`
			Draft       bool   `json:"draft"`
			PublishedAt string `json:"published_at"`
		}
		if err := decoder.Decode(&row); err != nil {
			return smartReleaseCandidate{}, err
		}
		if row.Draft {
			continue
		}
		if row.TagName == "" {
			return smartReleaseCandidate{}, fmt.Errorf("published Smart release lacks tag_name")
		}
		publishedAt, err := time.Parse(time.RFC3339, row.PublishedAt)
		if err != nil || publishedAt.IsZero() {
			return smartReleaseCandidate{}, fmt.Errorf("Smart release %s has invalid published_at %q", row.TagName, row.PublishedAt)
		}
		candidate := smartReleaseCandidate{tagName: row.TagName, id: row.ID, publishedAt: publishedAt}
		if latest.tagName == "" || candidate.newerThan(latest) {
			latest = candidate
		}
	}
	if _, err := decoder.Token(); err != nil {
		return smartReleaseCandidate{}, err
	}
	return latest, nil
}

func smartReleaseHasNextPage(header http.Header) bool {
	for _, value := range header.Values("Link") {
		for _, link := range strings.Split(value, ",") {
			for _, param := range strings.Split(link, ";")[1:] {
				if strings.TrimSpace(param) == `rel="next"` {
					return true
				}
			}
		}
	}
	return false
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

func smartAssetFile(a asset) smartFile {
	return smartFile{File: a.Name, SHA256: strings.TrimPrefix(a.Digest, "sha256:"), Bytes: a.Size}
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

// Each attempt rewinds the destination. Retry only the same published
// asset, with the same pinned digest and size. Never change release tags.
func readSmartResponse(ctx context.Context, endpoint string, consume func(io.Reader) error) error {
	var lastErr error
	for ctx, candidate := range updatehttp.Candidates(ctx, endpoint, downloadCandidates(endpoint)) {
		err := smartRequest(ctx, candidate, func(r io.Reader, _ http.Header) error { return consume(r) })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var local *os.PathError
		if errors.As(err, &local) {
			return err
		}
		updatehttp.Record(ctx, endpoint, candidate, err == nil)
		if err == nil {
			return nil
		}
		lastErr = err
		fmt.Fprintln(os.Stderr, "download: Smart asset rejected:", err)
	}
	return lastErr
}

func smartRequest(ctx context.Context, candidate string, consume func(io.Reader, http.Header) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "localclash-core-downloader")
	resp, err := updatehttp.Do(http.DefaultClient, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Smart request failed: %s", resp.Status)
	}
	return consume(resp.Body, resp.Header)
}

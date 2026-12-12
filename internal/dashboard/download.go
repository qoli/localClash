package dashboard

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"localclash/internal/updatehttp"
	"localclash/internal/updateproof"
)

type Options struct {
	Incremental bool
	DryRun      bool
	Version     string
	AssetName   string
	OutputDir   string
	Repo        string
	Force       bool
}

type Result struct {
	Current          bool   `json:"current,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	Version          string
	AssetName        string
	OutputDir        string
}

type release struct {
	TagName string  `json:"tag_name"`
	Assets  []asset `json:"assets"`
}

type asset struct {
	Digest             string `json:"digest"`
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type UnavailableError struct {
	Attempts int
	Err      error
}

func (err UnavailableError) Error() string {
	return fmt.Sprintf("dashboard download unavailable after %d attempts: %v", err.Attempts, err.Err)
}

func (err UnavailableError) Unwrap() error { return err.Err }

func IsUnavailable(err error) bool {
	var unavailable UnavailableError
	return errors.As(err, &unavailable)
}

func Download(ctx context.Context, opts Options) (Result, error) {
	opts = normalizeOptions(opts)
	if err := opts.validate(); err != nil {
		return Result{}, err
	}

	if opts.Version == "latest" && !opts.Incremental && !opts.DryRun {
		return downloadDirectLatest(ctx, opts)
	}

	rel, err := fetchRelease(ctx, opts.Repo, opts.Version, opts.AssetName)
	if err != nil && opts.Incremental && !opts.DryRun && opts.Version == "latest" && ctx.Err() == nil {
		// The direct latest URL still works when the release API is rate limited.
		return downloadDirectLatest(ctx, opts)
	}
	if err != nil {
		return Result{}, err
	}
	selected, err := selectAsset(rel.Assets, opts.AssetName)
	if err != nil {
		return Result{}, err
	}

	result := Result{Version: rel.TagName, AssetName: selected.Name, OutputDir: opts.OutputDir}
	digest := updateproof.Digest(selected.Digest)
	receiptPath := opts.OutputDir + ".release.json"
	if opts.Incremental || opts.DryRun {
		r := updateproof.Read(receiptPath)
		local := updateproof.Tree(opts.OutputDir)
		if local != "" && r.Local == local {
			result.InstalledVersion = r.Version
		}
		result.Current = r.Matches(digest, local) && verifyDashboard(opts.OutputDir) == nil
		if result.Current || opts.DryRun {
			return result, nil
		}
	}
	if err := validateOutputTarget(opts.OutputDir, opts.Force); err != nil {
		return Result{}, err
	}

	tmpZip, err := downloadVerifiedAsset(ctx, selected.BrowserDownloadURL, digest)
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmpZip)
	if err := installDashboardZip(tmpZip, opts.OutputDir, opts.Force); err != nil {
		return Result{}, err
	}

	if opts.Incremental && digest != "" {
		proof := updateproof.Receipt{Version: rel.TagName, Source: digest, Local: updateproof.Tree(opts.OutputDir)}
		if err := proof.Save(receiptPath); err != nil {
			fmt.Fprintln(os.Stderr, "dashboard: cannot cache release identity:", err)
		}
	}
	return result, nil
}

func downloadDirectLatest(ctx context.Context, opts Options) (Result, error) {
	if err := validateOutputTarget(opts.OutputDir, opts.Force); err != nil {
		return Result{}, err
	}
	url := fmt.Sprintf("https://github.com/%s/releases/latest/download/%s", opts.Repo, opts.AssetName)
	tmpZip, err := downloadAsset(ctx, url)
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmpZip)
	if err := installDashboardZip(tmpZip, opts.OutputDir, opts.Force); err != nil {
		return Result{}, err
	}
	return Result{Version: "latest", AssetName: opts.AssetName, OutputDir: opts.OutputDir}, nil
}

func normalizeOptions(opts Options) Options {
	opts.Version = strings.TrimSpace(opts.Version)
	opts.AssetName = strings.TrimSpace(opts.AssetName)
	opts.OutputDir = strings.TrimSpace(opts.OutputDir)
	opts.Repo = strings.TrimSpace(opts.Repo)
	if opts.Version == "" {
		opts.Version = "latest"
	}
	if opts.AssetName == "" {
		opts.AssetName = "dist.zip"
	}
	if opts.OutputDir == "" {
		opts.OutputDir = ".runtime/mihomo/ui/zashboard"
	}
	if opts.Repo == "" {
		opts.Repo = "Zephyruso/zashboard"
	}
	return opts
}

func (opts Options) validate() error {
	if !strings.Contains(opts.Repo, "/") {
		return fmt.Errorf("repo must be owner/name, got %q", opts.Repo)
	}
	if opts.OutputDir == "." || opts.OutputDir == string(filepath.Separator) {
		return fmt.Errorf("output directory %q is too broad", opts.OutputDir)
	}
	if filepath.Clean(opts.OutputDir) == filepath.Clean(".runtime") {
		return fmt.Errorf("output directory %q is too broad", opts.OutputDir)
	}
	return nil
}

func fetchRelease(ctx context.Context, repo, version, assetName string) (release, error) {
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	if version != "latest" {
		endpoint = fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/%s", repo, version)
	}
	return updatehttp.Metadata(ctx, endpoint, func(ctx context.Context, u string) (release, error) {
		rel, err := fetchReleaseURL(ctx, u)
		if err == nil {
			var selected asset
			selected, err = selectAsset(rel.Assets, assetName)
			if err == nil && (selected.BrowserDownloadURL == "" || (selected.Digest != "" && updateproof.Digest(selected.Digest) == "")) {
				err = errors.New("release asset has missing URL or invalid digest")
			}
		}
		return rel, err
	})
}

func fetchReleaseURL(ctx context.Context, endpoint string) (release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "localclash-dashboard-downloader")
	fmt.Fprintf(os.Stderr, "download: requesting dashboard release metadata %s\n", endpoint)

	resp, err := updatehttp.Do(http.DefaultClient, req)
	if err != nil {
		return release{}, fmt.Errorf("request failed: %w", sanitizeRequestError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return release{}, fmt.Errorf("github release request failed: %s: %s", resp.Status, shortHTTPBody(body))
	}
	var rel release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return release{}, err
	}
	if rel.TagName == "" {
		return release{}, errors.New("github release response did not include tag_name")
	}
	return rel, nil
}

func selectAsset(assets []asset, name string) (asset, error) {
	for _, candidate := range assets {
		if candidate.Name == name {
			return candidate, nil
		}
	}
	return asset{}, fmt.Errorf("release asset %q not found", name)
}

func validateOutputTarget(path string, force bool) error {
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("output path %q exists and is not a directory", path)
		}
		if !force {
			return fmt.Errorf("output directory %q already exists; pass --force to replace it", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func installDashboardZip(zipPath, outputDir string, force bool) error {
	if err := validateOutputTarget(outputDir, force); err != nil {
		return err
	}
	parent := filepath.Dir(outputDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, "."+filepath.Base(outputDir)+".staging-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := extractZip(zipPath, staging); err != nil {
		return err
	}
	if err := verifyDashboard(staging); err != nil {
		return err
	}

	if _, err := os.Stat(outputDir); errors.Is(err, os.ErrNotExist) {
		return os.Rename(staging, outputDir)
	} else if err != nil {
		return err
	}

	backup, err := os.MkdirTemp(parent, "."+filepath.Base(outputDir)+".backup-*")
	if err != nil {
		return err
	}
	if err := os.Remove(backup); err != nil {
		return err
	}
	if err := os.Rename(outputDir, backup); err != nil {
		return err
	}
	if err := os.Rename(staging, outputDir); err != nil {
		if rollbackErr := os.Rename(backup, outputDir); rollbackErr != nil {
			return fmt.Errorf("install dashboard: %w; restore previous dashboard: %v", err, rollbackErr)
		}
		return err
	}
	if err := os.RemoveAll(backup); err != nil {
		fmt.Fprintf(os.Stderr, "download: dashboard updated but previous asset cleanup failed at %s: %v\n", backup, err)
	}
	return nil
}

func downloadAsset(ctx context.Context, url string) (string, error) {
	return downloadVerifiedAsset(ctx, url, "")
}

func downloadVerifiedAsset(ctx context.Context, url, digest string) (string, error) {
	var invalid error
	var attempts int
	var lastErr error
	for ctx, candidate := range updatehttp.Candidates(ctx, url, downloadCandidates(url)) {
		attempts++
		tmp, err := downloadAssetURL(ctx, candidate)
		if err == nil {
			if digest != "" && updateproof.File(tmp) != digest {
				err = errors.New("dashboard archive checksum mismatch")
			} else {
				var z *zip.ReadCloser
				z, err = zip.OpenReader(tmp)
				if err == nil {
					z.Close()
				}
			}
			if err != nil {
				invalid = err
				_ = os.Remove(tmp)
			}
		}
		var local *os.PathError
		if errors.As(err, &local) {
			return "", err
		}
		updatehttp.Record(ctx, url, candidate, err == nil)
		if err == nil {
			return tmp, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lastErr = err
		fmt.Fprintf(os.Stderr, "download: dashboard asset failed from %s: %v\n", candidate, err)
	}
	if invalid != nil {
		return "", invalid
	}
	return "", UnavailableError{Attempts: attempts, Err: lastErr}
}

func downloadAssetURL(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "localclash-dashboard-downloader")
	fmt.Fprintf(os.Stderr, "download: requesting dashboard asset %s\n", url)

	resp, err := updatehttp.Do(http.DefaultClient, req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", sanitizeRequestError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download failed: %s", resp.Status)
	}

	tmp, err := os.CreateTemp("", "localclash-zashboard-*.zip")
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

func sanitizeRequestError(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) && requestErr.Err != nil {
		return errors.New(requestErr.Err.Error())
	}
	return err
}

func downloadCandidates(url string) []string { return updatehttp.URLs(url) }

func shortHTTPBody(body []byte) string {
	text := strings.Join(strings.Fields(strings.TrimSpace(string(body))), " ")
	if len(text) > 240 {
		return text[:240] + "..."
	}
	return text
}

func extractZip(zipPath, outputDir string) error {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer reader.Close()

	stripPrefix := singleTopLevelDir(reader.File)
	for _, file := range reader.File {
		if unsafeZipName(file.Name) {
			return fmt.Errorf("zip entry %q is unsafe", file.Name)
		}
		name := strings.TrimPrefix(file.Name, stripPrefix)
		if name == "" {
			continue
		}
		targetPath, err := safeJoin(outputDir, name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}
		src, err := file.Open()
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, file.FileInfo().Mode())
		if err != nil {
			src.Close()
			return err
		}
		_, copyErr := io.Copy(dst, src)
		closeSrcErr := src.Close()
		closeDstErr := dst.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeSrcErr != nil {
			return closeSrcErr
		}
		if closeDstErr != nil {
			return closeDstErr
		}
	}
	return nil
}

func unsafeZipName(name string) bool {
	if filepath.IsAbs(name) {
		return true
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func singleTopLevelDir(files []*zip.File) string {
	var top string
	for _, file := range files {
		name := strings.TrimLeft(file.Name, "/")
		if name == "" {
			continue
		}
		parts := strings.SplitN(name, "/", 2)
		if len(parts) < 2 {
			return ""
		}
		if top == "" {
			top = parts[0]
			continue
		}
		if parts[0] != top {
			return ""
		}
	}
	if top == "" {
		return ""
	}
	return top + "/"
}

func safeJoin(base, name string) (string, error) {
	target := filepath.Join(base, name)
	cleanBase, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	cleanTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if cleanTarget != cleanBase && !strings.HasPrefix(cleanTarget, cleanBase+string(filepath.Separator)) {
		return "", fmt.Errorf("zip entry %q escapes output directory", name)
	}
	return target, nil
}

func verifyDashboard(outputDir string) error {
	if _, err := os.Stat(filepath.Join(outputDir, "index.html")); err != nil {
		return fmt.Errorf("dashboard index.html not found after extraction: %w", err)
	}
	return nil
}

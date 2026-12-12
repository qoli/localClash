package corerun

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"localclash/internal/runtimesupervision"
	"localclash/internal/updateproof"
)

// Configuration bytes alone cannot identify file-backed rule and proxy pools.
// Refuse to infer equality for external paths or missing/invalid inputs.
func providerIdentity(dir, config string) string {
	if os.Getenv("SAFE_PATHS") != "" || os.Getenv("SKIP_SAFE_PATH_CHECK") != "" {
		return ""
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	type provider struct {
		Path string `yaml:"path"`
		Type string `yaml:"type"`
	}
	var cfg struct {
		Proxies map[string]provider `yaml:"proxy-providers"`
		Rules   map[string]provider `yaml:"rule-providers"`
	}
	b, err := os.ReadFile(config)
	if err != nil || yaml.Unmarshal(b, &cfg) != nil {
		return ""
	}
	h := sha256.New()
	for _, group := range []map[string]provider{cfg.Proxies, cfg.Rules} {
		for _, name := range slices.Sorted(maps.Keys(group)) {
			p := group[name]
			if p.Type == "inline" {
				continue
			}
			if !filepath.IsLocal(p.Path) {
				return ""
			}
			path := filepath.Join(dir, p.Path)
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || resolved != path {
				return ""
			}
			d := updateproof.File(path)
			if d == "" {
				return ""
			}
			fmt.Fprintf(h, "%s\x00%s\x00", p.Path, d)
		}
	}
	for _, file := range []string{"Country.mmdb", "GeoIP.dat", "GeoSite.dat", "geoip.dat", "geosite.dat", "ASN.mmdb", "Model.bin"} {
		path := filepath.Join(dir, file)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		}
		d := updateproof.File(path)
		if d == "" {
			return ""
		}
		fmt.Fprintf(h, "%s\x00%s\x00", file, d)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func appliedPath(s runtimesupervision.State) string {
	return filepath.Join(filepath.Dir(s.WorkDir), "applied-materials.json")
}

func appliedID(s runtimesupervision.State) string {
	return fmt.Sprintf("%s/%d/%s/%s", s.BootID, s.PID, s.CoreSHA256, s.ConfigSHA256)
}

func rememberApplied(s runtimesupervision.State) {
	r := updateproof.Receipt{Source: appliedID(s), Local: providerIdentity(s.WorkDir, s.ConfigPath)}
	if err := r.Save(appliedPath(s)); err != nil {
		_ = os.Remove(appliedPath(s))
	}
}

// AlreadyApplied requires a live managed process and the proof from its last
// successful start/reload. Old installations have no proof and reload once.
func AlreadyApplied(workDir, configSHA, coreSHA string) bool {
	if strings.TrimSpace(workDir) == "" || configSHA == "" || coreSHA == "" {
		return false
	}
	s, err := runtimesupervision.Read(workDir)
	if err != nil || s.State != runtimesupervision.StateRunning || s.ConfigSHA256 != configSHA || s.CoreSHA256 != coreSHA || verifyHotReloadSupervisionInputs(&s) != nil {
		return false
	}
	return updateproof.Read(appliedPath(s)).Matches(appliedID(s), providerIdentity(s.WorkDir, s.ConfigPath))
}

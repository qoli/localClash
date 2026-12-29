package poolcontract

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	AutomaticGroup      = "⚡ 自动选择"
	FullGroup           = "🌐 全量选择"
	AutomaticCapability = "network.smart.available.v1"
	AutomaticLimit      = 200
	AutomaticExclude    = "^" + RejectName + "$"
)

// Automatic excludes exits on the CF blacklist. Keep it outside All/Lookup,
// which enumerate communication tests, including during subscription refresh.
func Automatic() Pool {
	return Pool{Capability: AutomaticCapability, Provider: "localclash-qualified-auto", QualificationVersion: 2}
}

func FallbackOn() []string {
	return []string{"no-eligible-candidate", "dial-failed"}
}

// Old Smart versions accept these YAML keys but ignore them. Only admit
// reviewed (upstream, patch manifest) pairs from the managed Smart catalog.
// Hash prefixes are identities and have no ordering.
func SupportsFallback(version string) bool {
	fields := strings.Fields(version)
	if len(fields) >= 3 && fields[0] == "Mihomo" && fields[1] == "Meta" {
		fields = fields[2:]
	}
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "smart-ud7c67333617e-pb55facfc4ffd", "smart-ud7c67333617e-pcba9399b0557",
		"smart-ud7c67333617e-pc3460b29f616", "smart-ud7c67333617e-p99a889f8eb6d",
		"smart-ud7c67333617e-p81de96b3d010", "smart-ud7c67333617e-p8022e6397aeb",
		"smart-ud7c67333617e-p9d27a33bf650":
		return true
	}
	return false
}

// AutomaticInput recognizes only our generated provider. The retired DoH pool
// shared the provider name, but never had a separate fallback group.
func AutomaticInput(data []byte) (Input, error) {
	pool := Automatic()
	if !bytes.Contains(data, []byte(pool.Provider)) || !bytes.Contains(data, []byte("fallback-group:")) {
		return Input{}, nil
	}
	var doc struct {
		Disabled  bool                                   `yaml:"x-localclash-pools-disabled"`
		Revision  string                                 `yaml:"x-localclash-pool-revision"`
		Proxies   []map[string]any                       `yaml:"proxies"`
		Providers map[string]struct{ Type, Path string } `yaml:"proxy-providers"`
		Groups    []struct {
			Name, Type string
			Use        []string
			Fallback   string   `yaml:"fallback-group"`
			On         []string `yaml:"fallback-on"`
			Exclude    string   `yaml:"exclude-filter"`
			Empty      string   `yaml:"empty-fallback"`
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Input{}, errors.New("decode Smart automatic provider configuration")
	}
	provider, ok := doc.Providers[pool.Provider]
	if !ok || doc.Disabled {
		return Input{}, nil
	}
	input, err := NewInput(doc.Proxies)
	if err != nil {
		return Input{}, err
	}
	if input.Revision != doc.Revision || provider.Type != "file" || filepath.Clean(provider.Path) != pool.Path(input.Revision) {
		return Input{}, errors.New("Smart automatic provider has an unexpected revision or path")
	}
	for _, g := range doc.Groups {
		if g.Name == AutomaticGroup && g.Type == "smart" && g.Fallback == FullGroup &&
			g.Exclude == AutomaticExclude && g.Empty == "REJECT" && slices.Equal(g.On, FallbackOn()) && slices.Equal(g.Use, []string{pool.Provider}) {
			return input, nil
		}
	}
	return Input{}, errors.New("Smart automatic provider has no matching fallback policy")
}

func ReadAutomatic(path string) (Input, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Input{}, err
	}
	return AutomaticInput(data)
}

func CheckFallbackVersion(version string) error {
	if !SupportsFallback(version) {
		return errors.New("Smart automatic selection requires fallback-group support; render the configuration for the selected core")
	}
	return nil
}

// SeedAutomatic runs under the runtime lock just before activating a config.
// Rendering and validation never write to the live provider directory.
func SeedAutomatic(workDir string, input Input) error {
	if input.Revision == "" {
		return nil
	}
	pool := Automatic()
	path := filepath.Join(workDir, pool.Path(input.Revision))
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _, err := ProviderData(pool, input, nil, nil)
	if err != nil {
		return err
	}
	return WriteFile(path, data)
}

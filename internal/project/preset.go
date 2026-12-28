package project

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/shubham-sri/agentos/internal/config"
)

//go:embed presets/*.toml
var presets embed.FS

// Local addresses of the gateway, as seen inside every agent's container.
const (
	apiURL      = "http://127.0.0.1:7070"
	placeholder = "agentos-placeholder"
)

type preset struct {
	Formats []string          `toml:"formats"`
	Env     map[string]string `toml:"env"`
	Check   struct {
		Hardcoded []string `toml:"hardcoded"`
	} `toml:"check"`
}

var presetRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// loadPreset prefers presets/<name>.toml beside sandbox.toml, so anyone can add a
// framework or change a built-in one.
func loadPreset(root, name string) (p preset, err error) {
	if name == "" {
		return p, nil
	}
	if !presetRE.MatchString(name) {
		return p, fmt.Errorf("framework: %q is not a valid name", name)
	}
	file := name + ".toml"
	data, err := os.ReadFile(filepath.Join(root, "presets", file))
	if errors.Is(err, os.ErrNotExist) {
		if data, err = presets.ReadFile("presets/" + file); err != nil {
			var known []string
			all, _ := presets.ReadDir("presets")
			for _, e := range all {
				known = append(known, strings.TrimSuffix(e.Name(), ".toml"))
			}
			return p, fmt.Errorf("framework: no preset named %q; use %s, or write presets/%s", name, strings.Join(known, ", "), file)
		}
	} else if err != nil {
		return p, err
	}
	md, err := toml.Decode(string(data), &p)
	if err == nil && len(md.Undecoded()) > 0 {
		err = fmt.Errorf("unknown setting %s", md.Undecoded()[0])
	}
	if err != nil {
		err = fmt.Errorf("preset %s: %w", file, err)
	}
	return p, err
}

// ModelEnv returns the variables that point an agent's model clients at the gateway.
// The agent's own env settings are applied later, and win.
func ModelEnv(sb *config.Sandbox, a config.Agent) (map[string]string, error) {
	p, err := loadPreset(sb.Root, a.Framework)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"AGENTOS_MCP_URL": apiURL + "/mcp"}
	openai, anthropic := a.ProviderFor("openai", sb.Providers), a.ProviderFor("anthropic", sb.Providers)
	if a.Framework != "" && len(a.Models) > 0 && p.Formats != nil &&
		!(slices.Contains(p.Formats, "openai") && openai != "") && !(slices.Contains(p.Formats, "anthropic") && anthropic != "") {
		return nil, fmt.Errorf("framework: %s needs a provider with format %s", a.Framework, strings.Join(p.Formats, " or "))
	}
	for _, m := range a.Models {
		url := apiURL + "/model/" + m.Provider
		if sb.Providers[m.Provider].Format == "openai" {
			url += "/v1"
		}
		env["AGENTOS_"+strings.ToUpper(strings.ReplaceAll(m.Provider, "-", "_"))+"_URL"] = url
	}
	if len(a.Models) > 0 && a.Models[0].Name != "*" {
		env["AGENTOS_MODEL"] = a.Models[0].Name
	}
	urls := map[string]string{}
	if openai != "" {
		urls["{openai_url}"] = apiURL + "/model/" + openai + "/v1"
		env["OPENAI_BASE_URL"], env["OPENAI_API_KEY"] = urls["{openai_url}"], placeholder
	}
	if anthropic != "" {
		urls["{anthropic_url}"] = apiURL + "/model/" + anthropic
		env["ANTHROPIC_BASE_URL"], env["ANTHROPIC_API_KEY"] = urls["{anthropic_url}"], placeholder
	}
	urls["{mcp_url}"], urls["{placeholder_key}"] = env["AGENTOS_MCP_URL"], placeholder
next:
	for k, v := range p.Env {
		for name, url := range urls {
			v = strings.ReplaceAll(v, name, url)
		}
		for _, name := range []string{"{openai_url}", "{anthropic_url}"} {
			if strings.Contains(v, name) { // this agent has no such provider
				continue next
			}
		}
		env[k] = v
	}
	return env, nil
}

// Warnings lists places where the agent's code names a provider's real address,
// which the sandbox blocks.
func Warnings(sb *config.Sandbox, a config.Agent) (out []string) {
	if len(a.Models) == 0 {
		return nil
	}
	p, err := loadPreset(sb.Root, a.Framework)
	if err != nil {
		return nil // reported when the agent starts
	}
	hosts := append([]string{"api.openai.com", "api.anthropic.com"}, p.Check.Hardcoded...)
	for _, m := range a.Models {
		_, rest, _ := strings.Cut(sb.Providers[m.Provider].BaseURL, "://")
		host, _, _ := strings.Cut(rest, "/")
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	_ = walk(a.Code, func(rel string, d fs.DirEntry) error {
		info, err := d.Info()
		if err != nil || info.Size() > 1<<20 || !slices.Contains([]string{".py", ".ts", ".js", ".mjs", ".go", ".rb", ".java", ".sh", ".tsx", ".rs"}, filepath.Ext(rel)) {
			return nil
		}
		data, err := os.ReadFile(filepath.Join(a.Code, rel))
		if err != nil {
			return nil
		}
		for i, line := range bytes.Split(data, []byte("\n")) {
			for _, h := range hosts {
				if bytes.Contains(line, []byte(h)) && len(out) < 10 {
					out = append(out, fmt.Sprintf("%s:%d names %s, which the sandbox blocks; remove the address and the model gateway is used", rel, i+1, h))
				}
			}
		}
		return nil
	})
	return out
}

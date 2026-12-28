package project

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/shubham-sri/agentos/internal/config"
)

//go:embed all:templates
var templates embed.FS

const tomlText = `[sandbox]
name = "%s"
goal = "Describe what your agents should achieve"

[agents.%s]
code    = "%s"
command = [%s]
goal    = "Describe this agent's part"

# Minimal: no internet, 0.5 CPU, 256 MB, read-only system.
# To allow specific hosts:
#   access = { profile = "standard", allow_hosts = ["api.example.com"] }
# To let this agent message another one in this file:
#   access = { can_message = ["other"] }
# To let it call a model without internet or a key (yours is read from OPENAI_API_KEY):
#   models = ["openai/<model>"]
access = "minimal"
`

var notName = regexp.MustCompile(`[^a-z0-9]+`)

func nameFrom(dir string) string {
	n := strings.Trim(notName.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-")
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		n = "sandbox-" + n
	}
	if len(n) > 31 {
		n = n[:31]
	}
	return strings.Trim(n, "-")
}

// Init creates a project. With no template it wraps the code already in dir.
func Init(dir, template string) ([]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	conf := filepath.Join(dir, config.FileName)
	if _, err := os.Lstat(conf); err == nil {
		return nil, fmt.Errorf("%s already exists", conf)
	}
	code, command := "./agent", ""
	switch template {
	case "python":
		command = `"python", "main.py"`
	case "typescript":
		command = `"node", "main.ts"`
	case "":
		code = "."
		switch {
		case exists(dir, "package.json"):
			command = `"node", "main.js"`
		case exists(dir, "go.mod"):
			command = `"agent"`
		case exists(dir, "requirements.txt") || exists(dir, "main.py"):
			command = `"python", "main.py"`
		default:
			return nil, errors.New("no existing agent found here; start from an example with --template python or --template typescript")
		}
	default:
		return nil, fmt.Errorf("unknown template %q; use python or typescript", template)
	}
	files := map[string][]byte{config.FileName: fmt.Appendf(nil, tomlText, nameFrom(dir), "main", code, command)}
	order := []string{config.FileName}
	if template != "" {
		sub, err := fs.Sub(templates, "templates/"+template)
		if err != nil {
			return nil, err
		}
		if err := fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			files[p], err = fs.ReadFile(sub, p)
			order = append(order, p)
			return err
		}); err != nil {
			return nil, err
		}
	}
	for _, name := range order {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return nil, fmt.Errorf("%s already exists; nothing was changed", filepath.Join(dir, name))
		}
	}
	for _, name := range order {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(files[name])
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	return order, nil
}

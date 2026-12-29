// Package project turns an agent's folder into an image, and creates new projects.
package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
)

const (
	pythonImage = "docker.io/library/python:3.13-slim"
	nodeImage   = "docker.io/library/node:24-slim"
	goImage     = "docker.io/library/golang:1-alpine"
)

// Folders that are never the agent's source.
var skipDirs = []string{".git", "node_modules", "__pycache__", ".venv", "venv"}

// plan says how to make an agent's image. Packages go into the image; code is
// mounted read-only at run time, so editing code needs no rebuild.
type plan struct {
	image         string   // use as is, when containerfile is empty
	containerfile string   // generated text
	files         []string // copied into a clean build folder; nil means the whole code folder
	own           bool     // the project's own Containerfile
}

func exists(dir, name string) bool {
	info, err := os.Stat(filepath.Join(dir, name))
	return err == nil && info.Mode().IsRegular()
}

func planFor(a config.Agent) plan {
	base := func(def string) string {
		if a.Image != "" {
			return a.Image
		}
		return def
	}
	switch {
	case exists(a.Code, "Containerfile"):
		return plan{own: true}
	case exists(a.Code, "requirements.txt"):
		img := base(pythonImage)
		return plan{files: []string{"requirements.txt"}, containerfile: "FROM " + img + `
USER 0
COPY requirements.txt /tmp/requirements.txt
RUN python -m pip install --no-cache-dir --disable-pip-version-check --root-user-action=ignore -r /tmp/requirements.txt
`}
	case exists(a.Code, "package.json"):
		// Moved to the root: Node looks for node_modules in every parent of /agent.
		p := plan{files: []string{"package.json"}}
		install := "npm install"
		for _, lock := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
			if exists(a.Code, lock) {
				p.files, install = append(p.files, lock), "npm ci"
				break
			}
		}
		p.containerfile = "FROM " + base(nodeImage) + "\nUSER 0\nWORKDIR /deps\nCOPY . .\nRUN " + install + " --omit=dev --no-audit --no-fund && mkdir -p node_modules && mv node_modules /node_modules\n"
		return p
	case exists(a.Code, "go.mod"):
		return plan{containerfile: "FROM " + goImage + ` AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /out/agent .
FROM ` + base("scratch") + `
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/agent /usr/local/bin/agent
`}
	default:
		return plan{image: base(pythonImage)}
	}
}

// walk visits regular source files in a stable order.
func walk(dir string, visit func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && slices.Contains(skipDirs, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		return visit(rel, d)
	})
}

func (p plan) hash(a config.Agent) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%q\n", p.containerfile)
	add := func(rel string) error {
		f, err := os.Open(filepath.Join(a.Code, rel))
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%q %d\n", rel, info.Size())
		_, err = io.Copy(h, f)
		return err
	}
	if p.files != nil {
		for _, f := range p.files {
			if err := add(f); err != nil {
				return "", err
			}
		}
	} else if err := walk(a.Code, func(rel string, _ fs.DirEntry) error { return add(rel) }); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// EnsureImage builds or pulls the image an agent needs, unless it is already there.
func EnsureImage(ctx context.Context, sandbox string, a config.Agent, force bool, out io.Writer) (string, error) {
	p := planFor(a)
	if p.image != "" {
		ok, err := podman.ImageExists(ctx, p.image)
		if err != nil || (ok && !force) {
			return p.image, err
		}
		fmt.Fprintf(out, "[%s] pulling %s\n", a.Name, p.image)
		return p.image, podman.Stream(ctx, out, "pull", p.image)
	}
	sum, err := p.hash(a)
	if err != nil {
		return "", err
	}
	tag := fmt.Sprintf("localhost/agentos/%s.%s:%s", sandbox, a.Name, sum)
	if ok, err := podman.ImageExists(ctx, tag); err != nil || (ok && !force) {
		return tag, err
	}
	fmt.Fprintf(out, "[%s] building image\n", a.Name)
	tmp, err := os.MkdirTemp("", "agentos-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	file, dir := filepath.Join(a.Code, "Containerfile"), a.Code
	if !p.own {
		file = filepath.Join(tmp, "Containerfile")
		if err := os.WriteFile(file, []byte(p.containerfile), 0o600); err != nil {
			return "", err
		}
	}
	if p.files != nil { // only the package files are sent, never the code around them
		dir = tmp
		for _, f := range p.files {
			data, err := os.ReadFile(filepath.Join(a.Code, f))
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(tmp, f), data, 0o644); err != nil {
				return "", err
			}
		}
	}
	return tag, podman.Stream(ctx, out, "build", "-t", tag, "-f", file, dir)
}

// LanguageImage runs code that an agent wrote.
func LanguageImage(language string) string {
	if language == "javascript" {
		return nodeImage
	}
	return pythonImage // it has bash too
}

// EnsureLanguage pulls the image for a language, unless it is already there.
func EnsureLanguage(ctx context.Context, language string, out io.Writer) error {
	image := LanguageImage(language)
	if ok, err := podman.ImageExists(ctx, image); err != nil || ok {
		return err
	}
	fmt.Fprintf(out, "[kernel] pulling %s to run code\n", image)
	return podman.Stream(ctx, out, "pull", image)
}

// CopyCode gives a run its own copy of the code. Edits then cannot change a running
// agent, and a new path avoids stale file caches between macOS and Podman's VM.
func CopyCode(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == config.FileName {
			return nil // an agent has no need to see how it is guarded
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			if p != src && slices.Contains(skipDirs, d.Name()) {
				return filepath.SkipDir
			}
			return os.MkdirAll(to, 0o755)
		case d.Type()&fs.ModeSymlink != 0: // kept as a link, so it resolves inside the container
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644|info.Mode().Perm()&0o111)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	})
}

// Fingerprint changes whenever a source file or sandbox.toml changes. Used by dev.
func Fingerprint(configFile string, dirs []string) string {
	h := sha256.New()
	note := func(name string, info fs.FileInfo) {
		fmt.Fprintf(h, "%q %d %d\n", name, info.Size(), info.ModTime().UnixNano())
	}
	if info, err := os.Stat(configFile); err == nil {
		note(configFile, info)
	}
	for _, dir := range dirs {
		// A file vanishing mid-walk is itself a change; the next look settles it.
		_ = walk(dir, func(rel string, d fs.DirEntry) error {
			if info, err := d.Info(); err == nil {
				note(filepath.Join(dir, rel), info)
			}
			return nil
		})
	}
	return hex.EncodeToString(h.Sum(nil))
}

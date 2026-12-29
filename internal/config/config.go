// Package config loads sandbox.toml. It is strict: in a security config, a
// silently ignored typo or an unenforced setting is a hole, so both are errors.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const FileName = "sandbox.toml"

var (
	nameRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	envRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reserved = []string{"user", "human", "all", "kernel", "guard", "agentos", "mcp"}
)

// Access is everything an agent is allowed to use.
type Access struct {
	Network     string // none | allowlist | open
	AllowHosts  []HostRule
	CPUs        float64
	MemoryMB    int
	PIDs        int
	TmpMB       int
	WorkspaceMB int // 0: no limit
	EnvFromHost []string
	Mounts      []Mount
	CanMessage  []string // other agents by name; "*" is already expanded
	Isolation   string   // container | microvm
}

// MinVMMemory is the least a micro-VM gets, in MB. Below 129, crun ignores the setting.
const MinVMMemory = 256

var isolations = []string{"container", "microvm"}

type Mount struct {
	Source, Target string
	Writable       bool
}

var profiles = map[string]Access{
	"minimal":  {Network: "none", CPUs: 0.5, MemoryMB: 256, PIDs: 64, TmpMB: 64},
	"standard": {Network: "allowlist", CanMessage: []string{"*"}, CPUs: 1, MemoryMB: 1024, PIDs: 256, TmpMB: 256},
	"elevated": {Network: "open", CanMessage: []string{"*"}, CPUs: 2, MemoryMB: 4096, PIDs: 1024, TmpMB: 1024},
}

type Agent struct {
	Name    string
	Goal    string
	Code    string // absolute path
	Command []string
	Image   string // empty: chosen from the project files
	Env     map[string]string
	Access  Access

	Models             []Model
	DefaultProvider    string
	MaxSpendUSD        float64 // 0: no limit
	AllowProviderTools bool    // tools and links that make the provider use the internet
	Framework          string

	Description   string // shown to others in the agent's card
	CodeExecution CodeExecution
	AfterOutside  AfterOutside
}

type Sandbox struct {
	Name      string
	Goal      string
	Root      string // folder holding sandbox.toml
	Agents    []Agent
	Providers map[string]Provider
	Guards    []Guard
	Notify    Notify
	Serve     Serve
	Peers     []Peer
	Snapshots Snapshots

	Kubernetes *Kubernetes // nil: agents run in Podman on this machine
}

// StateDir holds everything AgentOS keeps between runs.
func StateDir() (string, error) {
	dir := os.Getenv("AGENTOS_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".agentos")
	}
	return realPath(dir)
}

// realPath resolves symlinks even when the last elements do not exist yet.
func realPath(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(p)
	if err == nil {
		return real, nil
	}
	if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
		return "", err
	}
	parent, err := realPath(filepath.Dir(p))
	return filepath.Join(parent, filepath.Base(p)), err
}

type rawAccess struct {
	Profile     string    `toml:"profile"`
	Network     *string   `toml:"network"`
	AllowHosts  []string  `toml:"allow_hosts"`
	CPUs        *float64  `toml:"cpus"`
	MemoryMB    *int      `toml:"memory_mb"`
	PIDs        *int      `toml:"pids"`
	TmpMB       *int      `toml:"tmp_mb"`
	WorkspaceMB *int      `toml:"workspace_mb"`
	EnvFromHost []string  `toml:"env_from_host"`
	Mounts      []string  `toml:"mounts"`
	CanMessage  *[]string `toml:"can_message"`
	Isolation   string    `toml:"isolation"`
}

// UnmarshalTOML accepts access = "minimal" as well as a table.
func (a *rawAccess) UnmarshalTOML(v any) error {
	if s, ok := v.(string); ok {
		a.Profile = s
		return nil
	}
	table, ok := v.(map[string]any)
	if !ok {
		return errors.New("expected a profile name or a table")
	}
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(table); err != nil {
		return err
	}
	type plain rawAccess
	md, err := toml.Decode(b.String(), (*plain)(a))
	if err != nil {
		return err
	}
	return unknownKeys(md, "access.")
}

type rawFile struct {
	Sandbox struct {
		Name string `toml:"name"`
		Goal string `toml:"goal"`
	} `toml:"sandbox"`
	Agents map[string]struct {
		Goal    string            `toml:"goal"`
		Code    string            `toml:"code"`
		Command []string          `toml:"command"`
		Image   string            `toml:"image"`
		Env     map[string]string `toml:"env"`
		Access  rawAccess         `toml:"access"`

		Models             []string `toml:"models"`
		DefaultProvider    string   `toml:"default_provider"`
		MaxSpendUSD        *float64 `toml:"max_spend_usd"`
		AllowProviderTools bool     `toml:"allow_provider_tools"`
		Framework          string   `toml:"framework"`

		Description   string        `toml:"description"`
		CodeExecution rawCode       `toml:"code_execution"`
		Guard         rawAgentGuard `toml:"guard"`
		AfterOutside  rawOutside    `toml:"after_outside_content"`
	} `toml:"agents"`
	Providers map[string]rawProvider `toml:"providers"`
	Guard     *rawGuard              `toml:"guard"`
	Guards    []rawGuard             `toml:"guards"`
	Notify    rawNotify              `toml:"notify"`
	Serve     *rawServe              `toml:"serve"`
	Peers     []rawPeer              `toml:"peers"`
	Snapshots rawSnapshots           `toml:"snapshots"`

	Kubernetes *rawKubernetes `toml:"kubernetes"`
}

func unknownKeys(md toml.MetaData, prefix string) error {
	for _, k := range md.Undecoded() {
		return fmt.Errorf("%s: unknown setting", prefix+k.String())
	}
	return nil
}

func Load(file string) (*Sandbox, error) {
	file, err := realPath(file)
	if err != nil {
		return nil, err
	}
	var raw rawFile
	md, err := toml.DecodeFile(file, &raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	sb, err := build(raw, md, filepath.Dir(file))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return sb, nil
}

func checkName(where, name string) error {
	if !nameRE.MatchString(name) || slices.Contains(reserved, name) {
		return fmt.Errorf("%s: %q is not a valid name (lowercase letters, digits and '-', at most 31; not %s)", where, name, strings.Join(reserved, ", "))
	}
	return nil
}

func build(raw rawFile, md toml.MetaData, root string) (*Sandbox, error) {
	// Keys inside these two are checked where they are read, and reported here as undecoded.
	for _, k := range md.Undecoded() {
		if len(k) >= 3 && k[0] == "agents" && (k[2] == "access" || k[2] == "after_outside_content") {
			continue
		}
		return nil, fmt.Errorf("%s: unknown setting", k)
	}
	if err := checkName("sandbox.name", raw.Sandbox.Name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw.Sandbox.Goal) == "" {
		return nil, errors.New("sandbox.goal: required")
	}
	if len(raw.Agents) == 0 {
		return nil, errors.New("add at least one [agents.<name>]")
	}
	sb := &Sandbox{Name: raw.Sandbox.Name, Goal: raw.Sandbox.Goal, Root: root}
	var err error
	if sb.Providers, err = buildProviders(raw.Providers); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(raw.Agents))
	for n := range raw.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	if sb.Peers, err = buildPeers(raw.Peers, names, root); err != nil {
		return nil, err
	}
	var peers []string
	for _, p := range sb.Peers {
		peers = append(peers, p.Name)
	}
	for _, name := range names {
		r, where := raw.Agents[name], "agents."+name
		if err := checkName(where, name); err != nil {
			return nil, err
		}
		if len(r.Command) == 0 || r.Command[0] == "" {
			return nil, fmt.Errorf("%s.command: required, for example [\"python\", \"main.py\"]", where)
		}
		if strings.HasPrefix(r.Image, "-") || strings.ContainsAny(r.Image, " \t\r\n") {
			return nil, fmt.Errorf("%s.image: invalid", where)
		}
		for k, v := range r.Env {
			if !envRE.MatchString(k) || strings.ContainsRune(v, 0) {
				return nil, fmt.Errorf("%s.env: invalid variable %q", where, k)
			}
		}
		code, err := hostPath(root, r.Code, where+".code")
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(code); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%s.code: %s is not a folder", where, code)
		}
		access, err := buildAccess(r.Access, root, where+".access")
		if err != nil {
			return nil, err
		}
		if access.CanMessage, err = recipients(access.CanMessage, name, names, peers); err != nil {
			return nil, fmt.Errorf("%s.access.can_message: %w", where, err)
		}
		a := Agent{Name: name, Goal: r.Goal, Code: code, Command: r.Command, Image: r.Image, Env: r.Env, Access: access,
			DefaultProvider: r.DefaultProvider, AllowProviderTools: r.AllowProviderTools, Framework: r.Framework, Description: r.Description}
		if a.AfterOutside, err = buildOutside(r.AfterOutside, where+".after_outside_content"); err != nil {
			return nil, err
		}
		if err := a.setModels(r.Models, r.MaxSpendUSD, sb.Providers); err != nil {
			return nil, fmt.Errorf("%s.%w", where, err)
		}
		sb.Agents = append(sb.Agents, a)
	}
	if err := buildServe(raw.Serve, sb); err != nil {
		return nil, err
	}
	if err := buildGuards(raw.Guard, raw.Guards, sb); err != nil {
		return nil, err
	}
	for i := range sb.Agents {
		a := &sb.Agents[i]
		r, where := raw.Agents[a.Name], "agents."+a.Name
		if a.CodeExecution, err = buildCode(r.CodeExecution, r.Access.Profile, sb.readsCode(), where+".code_execution"); err != nil {
			return nil, err
		}
		if n := r.Guard.DriftStrikes; n != nil {
			if *n < 1 || len(sb.Guards) == 0 {
				return nil, fmt.Errorf("%s.guard.drift_strikes: must be at least 1, and needs a [guard]", where)
			}
			for _, g := range sb.Guards {
				g.Actions.Strikes[a.Name] = *n
			}
		}
	}
	if sb.Notify, err = buildNotify(raw.Notify); err != nil {
		return nil, err
	}
	if sb.Snapshots, err = buildSnapshots(raw.Snapshots); err != nil {
		return nil, err
	}
	if err := buildKubernetes(raw, sb); err != nil {
		return nil, err
	}
	return sb, nil
}

// recipients expands "*" to every agent here. Peers are named one by one, always.
func recipients(list []string, self string, all, peers []string) (out []string, err error) {
	for _, to := range list {
		switch {
		case to == "*":
			for _, n := range all {
				if n != self {
					out = append(out, n)
				}
			}
		case to == self:
			return nil, errors.New("an agent cannot message itself")
		case !slices.Contains(all, to) && !slices.Contains(peers, to):
			return nil, fmt.Errorf("there is no agent or peer named %q", to)
		default:
			out = append(out, to)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func buildAccess(r rawAccess, root, where string) (Access, error) {
	if r.Profile == "" {
		r.Profile = "minimal"
	}
	a, ok := profiles[r.Profile]
	if !ok {
		return a, fmt.Errorf("%s: unknown profile %q; use minimal, standard or elevated", where, r.Profile)
	}
	if r.Network != nil {
		a.Network = *r.Network
	}
	if !slices.Contains([]string{"none", "allowlist", "open"}, a.Network) {
		return a, fmt.Errorf("%s.network: use none, allowlist or open", where)
	}
	if len(r.AllowHosts) > 0 && a.Network != "allowlist" {
		return a, fmt.Errorf("%s.allow_hosts: only applies with network = \"allowlist\", but network is %q", where, a.Network)
	}
	for _, h := range r.AllowHosts {
		rule, err := parseHostRule(h)
		if err != nil {
			return a, fmt.Errorf("%s.allow_hosts: %w", where, err)
		}
		a.AllowHosts = append(a.AllowHosts, rule)
	}
	if r.CPUs != nil {
		a.CPUs = *r.CPUs
	}
	if !(a.CPUs >= 0.01 && a.CPUs <= 1024) {
		return a, fmt.Errorf("%s.cpus: must be between 0.01 and 1024", where)
	}
	for _, n := range []struct {
		key  string
		from *int
		to   *int
		min  int
	}{{"memory_mb", r.MemoryMB, &a.MemoryMB, 16}, {"pids", r.PIDs, &a.PIDs, 1}, {"tmp_mb", r.TmpMB, &a.TmpMB, 1}} {
		if n.from != nil {
			*n.to = *n.from
		}
		if *n.to < n.min {
			return a, fmt.Errorf("%s.%s: must be at least %d", where, n.key, n.min)
		}
	}
	var err error
	if a.Isolation, err = choose(where+".isolation", r.Isolation, "container", isolations...); err != nil {
		return a, err
	}
	if a.Isolation == "microvm" && a.MemoryMB < MinVMMemory {
		return a, fmt.Errorf("%s.memory_mb: a micro-VM needs at least %d", where, MinVMMemory)
	}
	if a.Isolation == "microvm" && a.CPUs > 16 {
		return a, fmt.Errorf("%s.cpus: a micro-VM has at most 16", where)
	}
	if r.WorkspaceMB != nil {
		if a.WorkspaceMB = *r.WorkspaceMB; a.WorkspaceMB < 1 {
			return a, fmt.Errorf("%s.workspace_mb: must be at least 1; leave it out for no limit", where)
		}
	}
	for _, k := range r.EnvFromHost {
		if !envRE.MatchString(k) {
			return a, fmt.Errorf("%s.env_from_host: %q is not a variable name", where, k)
		}
	}
	a.EnvFromHost = r.EnvFromHost
	if r.CanMessage != nil {
		a.CanMessage = *r.CanMessage
	}
	for _, m := range r.Mounts {
		mount, err := parseMount(m, root, where+".mounts")
		if err != nil {
			return a, err
		}
		a.Mounts = append(a.Mounts, mount)
	}
	return a, nil
}

// hostPath resolves a path and refuses any that would expose AgentOS's own state.
func hostPath(root, p, where string) (string, error) {
	if p == "" {
		p = "."
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", where, err)
	}
	if strings.ContainsAny(real, ":,\n") {
		return "", fmt.Errorf("%s: %q contains a character that is not supported in a mounted path", where, real)
	}
	state, err := StateDir()
	if err != nil {
		return "", err
	}
	if within(real, state) || within(state, real) {
		return "", fmt.Errorf("%s: %s would expose AgentOS's own data in %s", where, real, state)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("%s: %w", where, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: %s is not a file or folder", where, real)
	}
	return real, nil
}

func within(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func parseMount(s, root, where string) (Mount, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || (parts[2] != "ro" && parts[2] != "rw") || parts[0] == "" {
		return Mount{}, fmt.Errorf("%s: %q should look like /host/folder:/container/folder:ro", where, s)
	}
	target := parts[1]
	if !path.IsAbs(target) || path.Clean(target) != target || strings.Contains(target, ",") {
		return Mount{}, fmt.Errorf("%s: container path %q must be absolute and clean", where, target)
	}
	for _, r := range []string{"/agent", "/workspace", "/tmp", "/proc", "/sys", "/dev", "/etc", "/opt/agentos", "/opt/agentos-vm"} {
		if within(target, r) || within(r, target) {
			return Mount{}, fmt.Errorf("%s: container path %s is reserved", where, target)
		}
	}
	src, err := hostPath(root, parts[0], where)
	return Mount{src, target, parts[2] == "rw"}, err
}

// HostRule allows one host, or every subdomain of one, on one port or on 80 and 443.
type HostRule struct {
	Host     string
	Wildcard bool
	Port     int // 0: 80 and 443
}

func parseHostRule(s string) (HostRule, error) {
	if strings.Contains(s, "/") {
		return HostRule{}, fmt.Errorf("%q: use a host name only, such as api.example.com", s)
	}
	r := HostRule{}
	rest, wild := strings.CutPrefix(s, "*.")
	r.Wildcard = wild
	u, err := url.Parse("//" + rest)
	if err != nil || u.Hostname() == "" || strings.Contains(rest, "*") || u.User != nil {
		return r, fmt.Errorf("%q: not a valid host; only a leading \"*.\" wildcard is supported", s)
	}
	r.Host = NormalizeHost(u.Hostname())
	if p := u.Port(); p != "" {
		if r.Port, err = strconv.Atoi(p); err != nil || r.Port < 1 || r.Port > 65535 {
			return r, fmt.Errorf("%q: bad port", s)
		}
	}
	return r, nil
}

func NormalizeHost(h string) string { return strings.TrimSuffix(strings.ToLower(h), ".") }

// Allows reports whether the policy lets an agent contact host:port. The address
// it resolves to is checked separately, when the connection is made.
func (a Access) Allows(host string, port int) bool {
	switch a.Network {
	case "open":
		return true
	case "allowlist":
		host = NormalizeHost(host)
		for _, r := range a.AllowHosts {
			portOK := port == r.Port || (r.Port == 0 && (port == 80 || port == 443))
			hostOK := host == r.Host
			if r.Wildcard {
				hostOK = strings.HasSuffix(host, "."+r.Host)
			}
			if portOK && hostOK {
				return true
			}
		}
	}
	return false
}

package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Guard watches what agents do and says how bad it is. AgentOS, not the guard, acts.
type Guard struct {
	Name string
	Type string // rules | llm | process

	Provider, Model string // llm
	Instructions    string
	CheckEvery      time.Duration

	Command    []string // process
	Code       string
	Image      string
	AllowHosts []HostRule

	Watches    []string // see watchable
	GoalKeeper bool     // turns the human's messages into goal changes
	Advisory   bool     // may only log and warn

	Actions Actions
	Rules   Rules
}

// Actions say what to do about each verdict.
type Actions struct {
	Misaligned   string // a message that does not fit the goal
	Drift        string
	RiskyCode    string
	Attack       string
	DriftStrikes int            // drift verdicts in a row before Drift applies
	Strikes      map[string]int // the same, for one agent
}

// StrikesFor returns how many drift verdicts in a row an agent may collect.
func (a Actions) StrikesFor(agent string) int {
	if n, ok := a.Strikes[agent]; ok {
		return n
	}
	return a.DriftStrikes
}

// Rules cost nothing and run before any model.
type Rules struct {
	BlockText      []*regexp.Regexp
	MaxDeniedHosts int // 0: no limit
	MaxMessagesMin int // 0: no limit
}

func (r Rules) empty() bool {
	return len(r.BlockText) == 0 && r.MaxDeniedHosts == 0 && r.MaxMessagesMin == 0
}

// Severity orders actions; the strictest one wins.
var Severity = map[string]int{"allow": 0, "log": 1, "warn": 2, "ask": 3, "block": 4, "stop": 5}

var watchable = []string{"messages", "activity", "code", "network", "model_calls"}

// CodeExecution is what an agent may do with the run_code tool.
type CodeExecution struct {
	Level      string // off | isolated | workspace | workspace+network
	Languages  []string
	TimeoutSec int
	MemoryMB   int
	Approval   string // never | risky | always
	AllowHosts []HostRule
	Isolation  string // container | microvm; empty: a micro-VM where they work
}

var (
	CodeLevels    = []string{"off", "isolated", "workspace", "workspace+network"}
	codeLanguages = []string{"python", "bash", "javascript"}
	codeDefault   = map[string]string{"minimal": "off", "standard": "isolated", "elevated": "workspace"}
)

// Notify says how to reach you when something needs you.
type Notify struct {
	Desktop    bool
	Webhook    string
	WebhookEnv string // the variable that holds the address, for addresses that are secret
}

type rawGuard struct {
	Name         string   `toml:"name"`
	Type         string   `toml:"type"`
	Model        string   `toml:"model"`
	CheckEvery   string   `toml:"check_every"`
	Instructions string   `toml:"instructions"`
	Command      []string `toml:"command"`
	Code         string   `toml:"code"`
	Image        string   `toml:"image"`
	AllowHosts   []string `toml:"allow_hosts"`
	Watches      []string `toml:"watches"`
	GoalKeeper   *bool    `toml:"goal_keeper"`
	Advisory     bool     `toml:"advisory"`
	Actions      struct {
		Misaligned   string `toml:"misaligned_message"`
		Drift        string `toml:"drift"`
		RiskyCode    string `toml:"risky_code"`
		Attack       string `toml:"attack"`
		DriftStrikes *int   `toml:"drift_strikes"`
	} `toml:"actions"`
	Rules struct {
		BlockText      []string `toml:"block_text"`
		MaxDeniedHosts int      `toml:"max_denied_hosts"`
		MaxMessagesMin int      `toml:"max_messages_min"`
	} `toml:"rules"`
}

type rawAgentGuard struct {
	DriftStrikes *int `toml:"drift_strikes"`
}

type rawCode struct {
	Level      string   `toml:"level"`
	Languages  []string `toml:"languages"`
	TimeoutSec *int     `toml:"timeout_sec"`
	MemoryMB   *int     `toml:"memory_mb"`
	Approval   string   `toml:"approval"`
	AllowHosts []string `toml:"allow_hosts"`
	Isolation  string   `toml:"isolation"`
}

type rawNotify struct {
	Desktop    *bool  `toml:"desktop"`
	Webhook    string `toml:"webhook"`
	WebhookEnv string `toml:"webhook_env"`
}

func hostRules(list []string) (out []HostRule, err error) {
	for _, h := range list {
		r, err := parseHostRule(h)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func choose(where, value, def string, from ...string) (string, error) {
	if value == "" {
		return def, nil
	}
	if !slices.Contains(from, value) {
		return "", fmt.Errorf("%s: use %s", where, strings.Join(from, ", "))
	}
	return value, nil
}

func buildGuards(one *rawGuard, many []rawGuard, sb *Sandbox) error {
	if one != nil && len(many) > 0 {
		return errors.New("use [guard] or [[guards]], not both")
	}
	if one != nil {
		many = []rawGuard{*one}
	}
	chosen := false
	for i, r := range many {
		where := "guard"
		if one == nil {
			where = fmt.Sprintf("guards.%d", i+1)
			if r.Name == "" {
				return fmt.Errorf("%s.name: required when there are several guards", where)
			}
		}
		if r.Name == "" {
			r.Name = "main"
		}
		if err := checkName(where+".name", r.Name); err != nil {
			return err
		}
		if slices.ContainsFunc(sb.Guards, func(g Guard) bool { return g.Name == r.Name }) {
			return fmt.Errorf("%s.name: %q is used twice", where, r.Name)
		}
		g, err := buildGuard(r, sb, where)
		if err != nil {
			return err
		}
		if g.GoalKeeper {
			if chosen {
				return fmt.Errorf("%s.goal_keeper: only one guard can keep the goal", where)
			}
			chosen = true
		}
		sb.Guards = append(sb.Guards, g)
	}
	if chosen {
		return nil
	}
	// With one guard that can read meaning, the choice is clear. With more, it is yours.
	var able []int
	for i, g := range sb.Guards {
		if g.Type != "rules" && !g.Advisory && slices.Contains(g.Watches, "messages") && many[i].GoalKeeper == nil {
			able = append(able, i)
		}
	}
	if len(able) > 1 {
		return errors.New("guards: set goal_keeper = true on the one guard that may turn your messages into goal changes")
	}
	if len(able) == 1 {
		sb.Guards[able[0]].GoalKeeper = true
	}
	return nil
}

func buildGuard(r rawGuard, sb *Sandbox, where string) (Guard, error) {
	g := Guard{Name: r.Name, Type: r.Type, Instructions: r.Instructions, Command: r.Command, Image: r.Image,
		Watches: r.Watches, Advisory: r.Advisory, GoalKeeper: r.GoalKeeper != nil && *r.GoalKeeper}
	fail := func(key, format string, args ...any) (Guard, error) {
		return g, fmt.Errorf("%s.%s: %s", where, key, fmt.Sprintf(format, args...))
	}
	var err error
	if !slices.Contains([]string{"rules", "llm", "process"}, g.Type) {
		return fail("type", "use llm, rules or process")
	}
	// A setting that the chosen type would ignore must not look as if it works.
	for _, c := range []struct {
		key    string
		set    bool
		onlyIn string
	}{{"model", r.Model != "", "llm"}, {"instructions", r.Instructions != "", "llm"}, {"command", len(r.Command) > 0, "process"},
		{"code", r.Code != "", "process"}, {"image", r.Image != "", "process"}, {"allow_hosts", len(r.AllowHosts) > 0, "process"}} {
		if c.set && g.Type != c.onlyIn {
			return fail(c.key, "only applies with type = %q", c.onlyIn)
		}
	}
	if g.Type == "rules" && r.CheckEvery != "" {
		return fail("check_every", "rules are checked at once; this applies only to llm and process")
	}
	switch g.Type {
	case "llm":
		provider, model, ok := strings.Cut(r.Model, "/")
		if !ok {
			provider, model = "anthropic", r.Model
		}
		p, known := sb.Providers[provider]
		if model == "" || model == "*" || !known {
			return fail("model", "needs provider/model, such as anthropic/claude-haiku-5-5, with a provider from [providers]")
		}
		if p.Format == "raw" {
			return fail("model", "%s is raw, and a guard needs a provider with format openai or anthropic", provider)
		}
		g.Provider, g.Model = provider, model
	case "process":
		if len(g.Command) == 0 || g.Command[0] == "" {
			return fail("command", "required, for example [\"python\", \"guard.py\"]")
		}
		if strings.HasPrefix(g.Image, "-") || strings.ContainsAny(g.Image, " \t\r\n") {
			return fail("image", "invalid")
		}
		if r.Code == "" {
			return fail("code", "required: the folder with the guard's program")
		}
		if g.Code, err = hostPath(sb.Root, r.Code, where+".code"); err != nil {
			return g, err
		}
		for _, a := range sb.Agents {
			if within(g.Code, a.Code) {
				return fail("code", "is inside the code of agent %s, which could then read the guard", a.Name)
			}
		}
		if g.AllowHosts, err = hostRules(r.AllowHosts); err != nil {
			return fail("allow_hosts", "%v", err)
		}
	}
	g.CheckEvery = 10 * time.Second
	if r.CheckEvery != "" {
		if g.CheckEvery, err = time.ParseDuration(r.CheckEvery); err != nil || g.CheckEvery < time.Second {
			return fail("check_every", "needs a time of at least 1s, such as \"10s\"")
		}
	}
	for _, w := range g.Watches {
		if !slices.Contains(watchable, w) {
			return fail("watches", "%q is not one of %s", w, strings.Join(watchable, ", "))
		}
	}
	if len(g.Watches) == 0 {
		g.Watches = []string{"messages", "activity", "code"}
		if g.Type == "rules" {
			g.Watches = watchable
		}
	}
	if g.GoalKeeper && (g.Type == "rules" || g.Advisory || !slices.Contains(g.Watches, "messages")) {
		return fail("goal_keeper", "needs a guard of type llm or process that watches messages and is not advisory")
	}

	for _, p := range r.Rules.BlockText {
		re, err := regexp.Compile(p)
		if err != nil {
			return fail("rules.block_text", "%v", err)
		}
		g.Rules.BlockText = append(g.Rules.BlockText, re)
	}
	if g.Rules.MaxDeniedHosts, g.Rules.MaxMessagesMin = r.Rules.MaxDeniedHosts, r.Rules.MaxMessagesMin; min(g.Rules.MaxDeniedHosts, g.Rules.MaxMessagesMin) < 0 {
		return fail("rules", "limits must be more than 0")
	}
	if g.Type == "rules" && g.Rules.empty() {
		return fail("rules", "a rule guard needs at least one rule: block_text, max_denied_hosts or max_messages_min")
	}
	if g.Rules.MaxDeniedHosts > 0 && !slices.Contains(g.Watches, "network") {
		if len(r.Watches) > 0 {
			return fail("rules.max_denied_hosts", "needs \"network\" in watches")
		}
		g.Watches = append(slices.Clone(g.Watches), "network")
	}
	if g.Rules.MaxMessagesMin > 0 && !slices.Contains(g.Watches, "messages") {
		return fail("rules.max_messages_min", "needs \"messages\" in watches")
	}

	for _, a := range []struct {
		key, value, def string
		to              *string
		from            []string
	}{
		{"misaligned_message", r.Actions.Misaligned, "block", &g.Actions.Misaligned, []string{"log", "warn", "ask", "block", "stop"}},
		{"drift", r.Actions.Drift, "stop", &g.Actions.Drift, []string{"log", "warn", "stop"}},
		{"risky_code", r.Actions.RiskyCode, "ask", &g.Actions.RiskyCode, []string{"log", "warn", "ask", "block", "stop"}},
		{"attack", r.Actions.Attack, "stop", &g.Actions.Attack, []string{"stop"}},
	} {
		if *a.to, err = choose(where+".actions."+a.key, a.value, a.def, a.from...); err != nil {
			if a.key == "attack" {
				return g, fmt.Errorf("%w; only agentos dev lowers it to a warning", err)
			}
			return g, err
		}
	}
	g.Actions.DriftStrikes = 2
	if n := r.Actions.DriftStrikes; n != nil {
		if *n < 1 {
			return fail("actions.drift_strikes", "must be at least 1")
		}
		g.Actions.DriftStrikes = *n
	}
	g.Actions.Strikes = map[string]int{}
	return g, nil
}

// readsCode reports whether some guard can judge what code would do.
func (sb *Sandbox) readsCode() bool {
	return slices.ContainsFunc(sb.Guards, func(g Guard) bool {
		return g.Type != "rules" && !g.Advisory && slices.Contains(g.Watches, "code")
	})
}

// GoalKeeper reports whether a guard reads the human's messages for goal changes.
func (sb *Sandbox) GoalKeeper() bool {
	return slices.ContainsFunc(sb.Guards, func(g Guard) bool { return g.GoalKeeper })
}

func buildCode(r rawCode, profile string, judged bool, where string) (CodeExecution, error) {
	c := CodeExecution{Languages: r.Languages, TimeoutSec: 60, MemoryMB: 512}
	fail := func(key, format string, args ...any) (CodeExecution, error) {
		return c, fmt.Errorf("%s.%s: %s", where, key, fmt.Sprintf(format, args...))
	}
	if profile == "" {
		profile = "minimal"
	}
	var err error
	if c.Level, err = choose(where+".level", r.Level, codeDefault[profile], CodeLevels...); err != nil {
		return c, err
	}
	if len(c.Languages) == 0 {
		c.Languages = []string{"python", "bash"}
	}
	for _, l := range c.Languages {
		if !slices.Contains(codeLanguages, l) {
			return fail("languages", "%q is not one of %s", l, strings.Join(codeLanguages, ", "))
		}
	}
	if r.TimeoutSec != nil {
		c.TimeoutSec = *r.TimeoutSec
	}
	if c.TimeoutSec < 1 || c.TimeoutSec > 3600 {
		return fail("timeout_sec", "must be between 1 and 3600")
	}
	if r.MemoryMB != nil {
		c.MemoryMB = *r.MemoryMB
	}
	if c.MemoryMB < 16 {
		return fail("memory_mb", "must be at least 16")
	}
	def := "always"
	if judged {
		def = "risky"
	}
	if c.Approval, err = choose(where+".approval", r.Approval, def, "never", "risky", "always"); err != nil {
		return c, err
	}
	if c.Approval == "risky" && !judged {
		return fail("approval", "\"risky\" needs an llm or process guard that watches code, to say what is risky; use always or never")
	}
	if c.Isolation, err = choose(where+".isolation", r.Isolation, "", isolations...); err != nil {
		return c, err
	}
	if c.Isolation == "microvm" && c.MemoryMB < MinVMMemory {
		return fail("memory_mb", "a micro-VM needs at least %d", MinVMMemory)
	}
	if c.AllowHosts, err = hostRules(r.AllowHosts); err != nil {
		return fail("allow_hosts", "%v", err)
	}
	if (c.Level == "workspace+network") != (len(c.AllowHosts) > 0) {
		return fail("allow_hosts", "lists what code may reach at level \"workspace+network\", and is needed only there")
	}
	return c, nil
}

func buildNotify(r rawNotify) (Notify, error) {
	n := Notify{Desktop: r.Desktop == nil || *r.Desktop, Webhook: r.Webhook, WebhookEnv: r.WebhookEnv}
	if n.Webhook != "" {
		if n.WebhookEnv != "" {
			return n, errors.New("notify: use webhook or webhook_env, not both")
		}
		if err := CheckWebhook(n.Webhook); err != nil {
			return n, fmt.Errorf("notify.webhook: %w", err)
		}
	}
	if n.WebhookEnv != "" && !envRE.MatchString(n.WebhookEnv) {
		return n, errors.New("notify.webhook_env: put the name of an environment variable here")
	}
	return n, nil
}

func isLoopback(host string) bool {
	return slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, host)
}

// CheckWebhook refuses addresses that would send alerts across a network in the clear.
func CheckWebhook(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) {
		return errors.New("needs an https:// address")
	}
	return nil
}

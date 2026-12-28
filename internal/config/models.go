package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Provider is a model API. Only sandbox.toml can add one, so an agent cannot point
// the gateway, and your key, at an address of its choice.
type Provider struct {
	Name      string
	Format    string // openai | anthropic | raw
	BaseURL   string // no trailing slash
	KeyEnv    string // name of the variable holding the key; empty: no key
	KeyHeader string // raw only
	Prices    map[string]Price
}

// Price is in dollars per million tokens.
type Price struct{ Input, Output float64 }

// Model is one entry of an agent's models list. Name "*" means every model.
type Model struct{ Provider, Name string }

type rawProvider struct {
	Format    string               `toml:"format"`
	BaseURL   string               `toml:"base_url"`
	KeyEnv    string               `toml:"key_env"`
	KeyHeader string               `toml:"key_header"`
	Prices    map[string][]float64 `toml:"prices"`
}

var headerRE = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func buildProviders(raw map[string]rawProvider) (map[string]Provider, error) {
	out := map[string]Provider{
		"openai":    {Name: "openai", Format: "openai", BaseURL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY"},
		"anthropic": {Name: "anthropic", Format: "anthropic", BaseURL: "https://api.anthropic.com", KeyEnv: "ANTHROPIC_API_KEY"},
	}
	for name, r := range raw {
		where := "providers." + name
		if err := checkName(where, name); err != nil {
			return nil, err
		}
		p := Provider{Name: name, Format: r.Format, BaseURL: r.BaseURL, KeyEnv: r.KeyEnv, KeyHeader: r.KeyHeader, Prices: map[string]Price{}}
		if known, ok := out[name]; ok && r.BaseURL == "" { // only adding prices, say, to a built-in one
			p.BaseURL = known.BaseURL
			if p.Format == "" {
				p.Format = known.Format
			}
			if p.KeyEnv == "" {
				p.KeyEnv = known.KeyEnv
			}
		}
		if !slices.Contains([]string{"openai", "anthropic", "raw"}, p.Format) {
			return nil, fmt.Errorf("%s.format: use openai, anthropic or raw", where)
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("%s.base_url: needs a plain address such as https://llm.example.com/v1", where)
		}
		if u.Scheme == "http" && p.KeyEnv != "" && !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname()) {
			return nil, fmt.Errorf("%s.base_url: use https, or the key would cross the network unencrypted", where)
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		if p.Format == "anthropic" { // its clients add /v1 themselves
			p.BaseURL = strings.TrimSuffix(p.BaseURL, "/v1")
		}
		if p.KeyEnv != "" && !envRE.MatchString(p.KeyEnv) {
			return nil, fmt.Errorf("%s.key_env: put the name of an environment variable here, not the key itself", where)
		}
		if p.KeyHeader != "" && (p.Format != "raw" || !headerRE.MatchString(p.KeyHeader)) {
			return nil, fmt.Errorf("%s.key_header: a header name, only for format = \"raw\"", where)
		}
		for model, v := range r.Prices {
			if len(v) != 2 || !(v[0] >= 0) || !(v[1] >= 0) {
				return nil, fmt.Errorf("%s.prices: %q needs [input, output] in dollars per million tokens", where, model)
			}
			p.Prices[model] = Price{v[0], v[1]}
		}
		out[name] = p
	}
	return out, nil
}

func (a *Agent) setModels(list []string, limit *float64, providers map[string]Provider) error {
	for _, s := range list {
		name, model, _ := strings.Cut(s, "/")
		p, ok := providers[name]
		if model == "" || !ok {
			return fmt.Errorf("models: %q should be provider/model, with a provider from [providers], openai or anthropic", s)
		}
		if p.Format == "raw" && model != "*" {
			return fmt.Errorf("models: %s is raw, so AgentOS cannot tell models apart; use %q", name, name+"/*")
		}
		a.Models = append(a.Models, Model{name, model})
	}
	if d := a.DefaultProvider; d != "" && !slices.ContainsFunc(a.Models, func(m Model) bool { return m.Provider == d }) {
		return fmt.Errorf("default_provider: %q is not in this agent's models", d)
	}
	for _, format := range []string{"openai", "anthropic"} {
		if names := a.providersOf(format, providers); len(names) > 1 && a.DefaultProvider == "" {
			return fmt.Errorf("default_provider: required, because models lists several %s providers: %s", format, strings.Join(names, ", "))
		}
	}
	if limit == nil {
		return nil
	}
	if !(*limit > 0) {
		return errors.New("max_spend_usd: must be more than 0")
	}
	a.MaxSpendUSD = *limit
	for _, m := range a.Models {
		if _, ok := providers[m.Provider].Prices[m.Name]; !ok {
			return fmt.Errorf("max_spend_usd: needs a price for %s/%s; add it under [providers.%s.prices] as \"%s\" = [input, output]", m.Provider, m.Name, m.Provider, m.Name)
		}
	}
	return nil
}

func (a Agent) providersOf(format string, providers map[string]Provider) (out []string) {
	for _, m := range a.Models {
		if providers[m.Provider].Format == format && !slices.Contains(out, m.Provider) {
			out = append(out, m.Provider)
		}
	}
	return out
}

// ProviderFor returns the provider that a client of this format uses by default.
func (a Agent) ProviderFor(format string, providers map[string]Provider) string {
	names := a.providersOf(format, providers)
	switch {
	case slices.Contains(names, a.DefaultProvider):
		return a.DefaultProvider
	case len(names) == 1:
		return names[0]
	}
	return ""
}

// MayUse reports whether a model is on the agent's list.
func (a Agent) MayUse(provider, model string) bool {
	return slices.ContainsFunc(a.Models, func(m Model) bool {
		return m.Provider == provider && (m.Name == "*" || m.Name == model)
	})
}

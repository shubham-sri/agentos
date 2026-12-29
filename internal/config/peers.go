package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Serve lets agents elsewhere, and other programs, send requests to agents here.
type Serve struct {
	Listen          string // empty: nothing is served
	URL             string // the address others use, without a path
	Agents          []string
	TLSCert, TLSKey string
	Callers         map[string]string // name to the variable that holds its token
}

// Peer is an agent elsewhere that agents here may message.
type Peer struct {
	Name        string
	Description string
	URL         string
	Transport   string // grpc | http+json | jsonrpc
	Tenant      string
	CardURL     string
	CardSHA256  string // the card you approved
	KeyEnv      string
	CAFile      string
}

type rawServe struct {
	Listen  string            `toml:"listen"`
	URL     string            `toml:"url"`
	Agents  []string          `toml:"agents"`
	TLSCert string            `toml:"tls_cert"`
	TLSKey  string            `toml:"tls_key"`
	Callers map[string]string `toml:"callers"`
}

type rawPeer struct {
	Name        string `toml:"name"`
	Description string `toml:"description"`
	URL         string `toml:"url"`
	Transport   string `toml:"transport"`
	Tenant      string `toml:"tenant"`
	CardURL     string `toml:"card_url"`
	CardSHA256  string `toml:"card_sha256"`
	KeyEnv      string `toml:"key_env"`
	CAFile      string `toml:"ca_file"`
}

var (
	shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// Transports are the ways to reach a peer.
	Transports = []string{"grpc", "http+json", "jsonrpc"}
)

func buildPeers(raw []rawPeer, agents []string, root string) (out []Peer, err error) {
	for i, r := range raw {
		where := fmt.Sprintf("peers.%d", i+1)
		if err := checkName(where+".name", r.Name); err != nil {
			return nil, err
		}
		where = "peers." + r.Name
		if slices.Contains(agents, r.Name) || slices.ContainsFunc(out, func(p Peer) bool { return p.Name == r.Name }) {
			return nil, fmt.Errorf("%s: the name is used twice", where)
		}
		p := Peer{Name: r.Name, Description: r.Description, URL: strings.TrimRight(r.URL, "/"), Tenant: r.Tenant, CardURL: r.CardURL, CardSHA256: r.CardSHA256, KeyEnv: r.KeyEnv}
		if p.Transport, err = choose(where+".transport", r.Transport, "grpc", Transports...); err != nil {
			return nil, err
		}
		if err := CheckWebhook(p.URL); err != nil {
			return nil, fmt.Errorf("%s.url: %w", where, err)
		}
		if u, _ := url.Parse(p.URL); p.Transport == "grpc" && u.Path != "" {
			return nil, fmt.Errorf("%s.url: a grpc address has no path; name the agent with tenant", where)
		}
		if (p.CardURL == "") != (p.CardSHA256 == "") {
			return nil, fmt.Errorf("%s: card_url and card_sha256 go together; agentos peers add writes both", where)
		}
		if p.CardURL != "" {
			if err := CheckWebhook(p.CardURL); err != nil {
				return nil, fmt.Errorf("%s.card_url: %w", where, err)
			}
			if !shaRE.MatchString(p.CardSHA256) {
				return nil, fmt.Errorf("%s.card_sha256: must be 64 hexadecimal digits", where)
			}
		}
		if p.KeyEnv != "" && !envRE.MatchString(p.KeyEnv) {
			return nil, fmt.Errorf("%s.key_env: put the name of an environment variable here", where)
		}
		if r.CAFile != "" {
			if p.CAFile, err = hostPath(root, r.CAFile, where+".ca_file"); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func buildServe(r *rawServe, sb *Sandbox) error {
	if r == nil {
		return nil
	}
	host, port, err := net.SplitHostPort(r.Listen)
	if err != nil || port == "" {
		return errors.New("serve.listen: needs an address and port, such as 127.0.0.1:7443")
	}
	s := Serve{Listen: r.Listen, URL: strings.TrimRight(r.URL, "/"), Agents: r.Agents, Callers: r.Callers}
	if (r.TLSCert == "") != (r.TLSKey == "") {
		return errors.New("serve: tls_cert and tls_key go together")
	}
	if r.TLSCert != "" {
		if s.TLSCert, err = hostPath(sb.Root, r.TLSCert, "serve.tls_cert"); err != nil {
			return err
		}
		if s.TLSKey, err = hostPath(sb.Root, r.TLSKey, "serve.tls_key"); err != nil {
			return err
		}
		for _, a := range sb.Agents {
			if within(s.TLSKey, a.Code) {
				return fmt.Errorf("serve.tls_key: is inside the code of agent %s, which could then read it", a.Name)
			}
		}
	} else if !isLoopback(host) {
		return errors.New("serve: tls_cert and tls_key are required unless it listens on 127.0.0.1")
	}
	if s.URL == "" {
		if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
			return errors.New("serve.url: needed when listening on every address: the address others will use")
		}
		s.URL = "http://" + r.Listen
		if s.TLSCert != "" {
			s.URL = "https://" + r.Listen
		}
	}
	if u, err := url.Parse(s.URL); err != nil || CheckWebhook(s.URL) != nil || u.Path != "" {
		return errors.New("serve.url: needs an https:// address without a path")
	}
	if len(s.Agents) == 0 {
		return errors.New("serve.agents: name the agents that others may message")
	}
	if len(s.Callers) == 0 {
		return errors.New("serve.callers: name at least one caller and the variable with its token, for example partner = \"PARTNER_TOKEN\"")
	}
	for name, env := range s.Callers {
		if err := checkName("serve.callers", name); err != nil {
			return err
		}
		if slices.ContainsFunc(sb.Agents, func(a Agent) bool { return a.Name == name }) {
			return fmt.Errorf("serve.callers.%s: an agent here has that name", name)
		}
		if !envRE.MatchString(env) {
			return fmt.Errorf("serve.callers.%s: put the name of an environment variable here", name)
		}
	}
	for _, name := range s.Agents {
		i := slices.IndexFunc(sb.Agents, func(a Agent) bool { return a.Name == name })
		if i < 0 {
			return fmt.Errorf("serve.agents: there is no agent named %q", name)
		}
		if strings.TrimSpace(sb.Agents[i].Description) == "" {
			return fmt.Errorf("agents.%s.description: required for an agent that others can message", name)
		}
		for c := range s.Callers { // to answer them
			sb.Agents[i].Access.CanMessage = append(sb.Agents[i].Access.CanMessage, c)
		}
		slices.Sort(sb.Agents[i].Access.CanMessage)
		sb.Agents[i].Access.CanMessage = slices.Compact(sb.Agents[i].Access.CanMessage)
	}
	sb.Serve = s
	return nil
}

// Tokens reads what each caller has to show.
func (s Serve) Tokens() (map[string]string, error) {
	out := map[string]string{}
	for name, env := range s.Callers {
		t := os.Getenv(env)
		if len(t) < 20 {
			return nil, fmt.Errorf("serve.callers.%s: the environment variable %s needs a token of at least 20 characters", name, env)
		}
		for other, have := range out {
			if have == t {
				return nil, fmt.Errorf("serve.callers: %s and %s have the same token, so they could not be told apart", other, name)
			}
		}
		out[name] = t
	}
	return out, nil
}

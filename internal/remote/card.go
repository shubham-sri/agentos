// Package remote connects a sandbox to agents elsewhere with the A2A protocol. What
// crosses this border is always from an agent, never from the human, whoever sent it.
package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/shubham-sri/agentos/internal/config"
)

const (
	maxCard  = 1 << 20
	maxReply = 8 << 20
	wellKnow = "/.well-known/agent-card.json"
)

// Card describes an agent here to others: what it is for and how to reach it.
func Card(s config.Serve, a config.Agent) *a2a.AgentCard {
	path := s.URL + "/a2a/" + a.Name
	u, _ := url.Parse(s.URL)
	target := u.Host
	if u.Port() == "" {
		target += map[string]string{"https": ":443", "http": ":80"}[u.Scheme]
	}
	grpc := a2a.NewAgentInterface(target, a2a.TransportProtocolGRPC)
	grpc.Tenant = a.Name
	return &a2a.AgentCard{Name: a.Name, Description: a.Description, Version: "1",
		SupportedInterfaces: []*a2a.AgentInterface{grpc, a2a.NewAgentInterface(path, a2a.TransportProtocolHTTPJSON), a2a.NewAgentInterface(path, a2a.TransportProtocolJSONRPC)},
		DefaultInputModes:   []string{"text/plain"}, DefaultOutputModes: []string{"text/plain"},
		Skills:               []a2a.AgentSkill{{ID: a.Name, Name: a.Name, Description: a.Description, Tags: []string{"agent"}}},
		SecuritySchemes:      a2a.NamedSecuritySchemes{"token": a2a.HTTPAuthSecurityScheme{Scheme: "Bearer"}},
		SecurityRequirements: a2a.SecurityRequirementsOptions{{"token": {}}}}
}

// Fingerprint is the same for the same card, however its JSON is laid out.
func Fingerprint(card []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(card))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return "", errors.New("the card is not a JSON object")
	}
	data, err := json.Marshal(v) // keys come out sorted
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), err
}

func tlsFor(caFile string) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no certificate", caFile)
		}
	}
	return c, nil
}

// carrier adds the token to requests, and limits how much an answer can hold.
type carrier struct {
	base  http.RoundTripper
	token string
}

func (c carrier) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.base.RoundTrip(r)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(res.Body, maxReply), res.Body}
	}
	return res, err
}

func httpClient(caFile, token string) (*http.Client, error) {
	t, err := tlsFor(caFile)
	if err != nil {
		return nil, err
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = t
	return &http.Client{Transport: carrier{base, token},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil // the token goes nowhere else
}

// Fetched is a card as someone else publishes it.
type Fetched struct {
	URL    string
	SHA256 string
	Card   *a2a.AgentCard
}

// Fetch reads a card, given its address or that of the agent.
func Fetch(ctx context.Context, address, caFile string) (*Fetched, error) {
	if err := config.CheckWebhook(address); err != nil {
		return nil, err
	}
	if !strings.HasSuffix(address, ".json") {
		address = strings.TrimRight(address, "/") + wellKnow
	}
	client, err := httpClient(caFile, "")
	if err != nil {
		return nil, err
	}
	client.Timeout = 20 * time.Second
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxCard))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("%s answered with status %d", address, res.StatusCode)
	}
	f := &Fetched{URL: address, Card: &a2a.AgentCard{}}
	if f.SHA256, err = Fingerprint(data); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, f.Card); err != nil {
		return nil, fmt.Errorf("the card could not be read: %w", err)
	}
	return f, nil
}

// Peer turns a card into settings: gRPC if it is offered, else what comes first.
func (f *Fetched) Peer(name string) (config.Peer, error) {
	p := config.Peer{Name: name, Description: f.Card.Description, CardURL: f.URL, CardSHA256: f.SHA256}
	card, _ := url.Parse(f.URL)
	for _, want := range config.Transports {
		i := slices.IndexFunc(f.Card.SupportedInterfaces, func(x *a2a.AgentInterface) bool {
			return x != nil && strings.EqualFold(string(x.ProtocolBinding), want) && strings.HasPrefix(string(x.ProtocolVersion), "1.")
		})
		if i < 0 {
			continue
		}
		x := f.Card.SupportedInterfaces[i]
		p.Transport, p.Tenant, p.URL = want, x.Tenant, strings.TrimRight(x.URL, "/")
		if want == "grpc" && !strings.Contains(p.URL, "://") {
			p.URL = card.Scheme + "://" + p.URL
		}
		return p, config.CheckWebhook(p.URL)
	}
	return p, errors.New("the card offers no way to connect that AgentOS knows: A2A 1.x over gRPC, HTTP+JSON or JSON-RPC")
}

// TOML is the entry for sandbox.toml.
func TOML(p config.Peer) string {
	var b strings.Builder
	b.WriteString("[[peers]]\n")
	for _, kv := range [][2]string{{"name", p.Name}, {"description", p.Description}, {"url", p.URL}, {"transport", p.Transport}, {"tenant", p.Tenant},
		{"card_url", p.CardURL}, {"card_sha256", p.CardSHA256}, {"key_env", p.KeyEnv}, {"ca_file", p.CAFile}} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%-11s = %s\n", kv[0], quote(kv[1]))
		}
	}
	return b.String()
}

// quote writes a TOML string. Its text may come from a stranger's card.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteRune('\\')
			b.WriteRune(r)
		case r < 0x20 || r >= 0x7f && r < 0xa0 || r >= 0x2000 && r < 0x2070:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Published is an agent's card as others will find it, for them to put in their settings.
func Published(s config.Serve, a config.Agent) (*Fetched, error) {
	f := &Fetched{URL: s.URL + "/a2a/" + a.Name + wellKnow, Card: Card(s, a)}
	data, err := json.Marshal(f.Card)
	if err == nil {
		f.SHA256, err = Fingerprint(data)
	}
	return f, err
}

// CardsTOML is what the people behind other agents add to their sandbox.toml.
func CardsTOML(sb *config.Sandbox) (string, error) {
	var out []string
	for _, a := range sb.Agents {
		if !slices.Contains(sb.Serve.Agents, a.Name) {
			continue
		}
		f, err := Published(sb.Serve, a)
		if err != nil {
			return "", err
		}
		p, err := f.Peer(a.Name)
		if err != nil {
			return "", err
		}
		out = append(out, TOML(p))
	}
	return strings.Join(out, "\n"), nil
}

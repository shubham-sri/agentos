package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/store"
)

const (
	maxPrompt      = 32 << 20
	maxUpdate      = 8 << 20 // the largest piece copied to the live stream
	inFlight       = 8       // model calls one agent can have open at once
	maxCall        = 30 * time.Minute
	PlaceholderKey = "agentos-placeholder"
)

// Models makes model calls for one agent. The agent never holds a key: it calls this
// handler, which checks the request, adds the key and passes the answer back.
type Models struct {
	Agent     config.Agent
	Providers map[string]config.Provider
	Keys      map[string]string // by provider name
	Store     *store.Store
	Hub       *Hub
	Log       func(kind, text string)
	Guard     *guard.Panel
	Rules     *Rules

	slots chan struct{}
}

func NewModels(a config.Agent, providers map[string]config.Provider, keys map[string]string, st *store.Store, hub *Hub, log func(kind, text string)) *Models {
	return &Models{Agent: a, Providers: providers, Keys: keys, Store: st, Hub: hub, Log: log, Rules: &Rules{Agent: a, Store: st, Log: log}, slots: make(chan struct{}, inFlight)}
}

var modelTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true // so the live stream can read the answer
	t.ResponseHeaderTimeout = 10 * time.Minute
	return t
}()

// Only these reach the provider. Others, such as file uploads and batches, could
// store data there or run past the checks below.
var endpoints = map[string][]string{
	"openai":    {"chat/completions", "responses", "completions", "embeddings"},
	"anthropic": {"v1/messages", "v1/messages/count_tokens"},
}

// Tools that run inside the agent. Anything else runs at the provider and may use
// the internet, which would get around the sandbox's network rules.
var localTools = map[string][]string{
	"openai":    {"function", "custom", "local_shell", "apply_patch"},
	"anthropic": {"", "custom", "bash_", "text_editor_", "computer_", "memory_", "tool_search_tool_"},
}

func (m *Models) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/model/"), "/")
	p, ok := m.Providers[name]
	fail := func(status int, format string, args ...any) {
		text := "AgentOS: " + fmt.Sprintf(format, args...)
		if status == http.StatusForbidden {
			m.Log("model", "refused a model call: "+clip(strings.TrimPrefix(text, "AgentOS: "), 200))
		}
		// Both official client families can read this shape.
		reply(w, status, map[string]any{"type": "error", "error": map[string]any{"type": "agentos_error", "message": text}})
	}
	if !ok || !slices.ContainsFunc(m.Agent.Models, func(x config.Model) bool { return x.Provider == name }) {
		fail(403, "this agent may not use provider %q; list it in models", clip(name, 40))
		return
	}
	if strings.Contains(rest, "..") || strings.Contains(rest, "//") || strings.ContainsAny(rest, "\\?#%") {
		fail(400, "bad path")
		return
	}
	if p.Format == "openai" {
		rest = strings.TrimPrefix(rest, "v1/")
	}
	if r.Method == http.MethodGet && p.Format != "raw" && (rest == "models" || rest == "v1/models") {
		list := []map[string]any{}
		for _, x := range m.Agent.Models {
			if x.Provider == name && x.Name != "*" {
				list = append(list, map[string]any{"id": x.Name, "object": "model", "type": "model", "display_name": x.Name})
			}
		}
		reply(w, 200, map[string]any{"object": "list", "data": list, "has_more": false})
		return
	}
	if p.Format != "raw" && (r.Method != http.MethodPost || !slices.Contains(endpoints[p.Format], rest)) {
		fail(403, "%s %s is not a model call that AgentOS allows", r.Method, clip(rest, 80))
		return
	}
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-r.Context().Done():
		return
	}
	if limit := m.Agent.MaxSpendUSD; limit > 0 {
		spent, err := m.Store.Spent(m.Agent.Name)
		if err != nil {
			fail(500, "internal error")
			return
		}
		if spent >= limit {
			fail(403, "spending limit reached: $%.4f of $%.4f", spent, limit)
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPrompt))
	if err != nil {
		fail(http.StatusRequestEntityTooLarge, "could not read the request, or it is over 32 MB")
		return
	}
	c := &call{m: m, p: p, model: "*", sent: len(body)}
	if p.Format == "raw" { // nobody can see what it does
		c.outside = "the raw provider " + name
	}
	prompt, latest := string(body), string(body)
	if p.Format != "raw" {
		req, err := parseRequest(body)
		if err != nil {
			fail(400, "%v", err)
			return
		}
		c.model, _ = req["model"].(string)
		if !m.Agent.MayUse(name, c.model) {
			fail(403, "model %q is not in this agent's models", clip(c.model, 80))
			return
		}
		if err := usesInternet(p.Format, req); err != nil {
			if !m.Agent.AllowProviderTools {
				fail(403, "%v; set allow_provider_tools = true to permit it", err)
				return
			}
			c.outside = "a model at " + name + " that could use the internet"
			switch answer, err := m.Rules.providerTools(r.Context(), name); {
			case err != nil:
				fail(500, "internal error")
				return
			case answer == hostWaits:
				fail(403, "the provider's internet tools wait for the human's approval after outside content; try again later")
				return
			case answer == hostRefused:
				fail(403, "the provider's internet tools are not allowed after reading text from outside")
				return
			}
		}
		if rest == "chat/completions" && req["stream"] == true && m.Agent.MaxSpendUSD > 0 {
			body, c.dropUsage = askForUsage(body, req)
		}
		var all strings.Builder
		texts(req, &all)
		prompt, latest = all.String(), asked(req)
	}
	if d := m.Guard.Check(guard.Event{Kind: "model_call", Agent: m.Agent.Name, To: name, Content: prompt}); !d.Allowed() {
		fail(403, "blocked")
		return
	}
	m.Guard.Observe(m.Agent.Name, "[asked a model] "+middleOut(latest, 8<<10))
	m.do(c, w, r, rest, body, fail)
}

func (m *Models) do(c *call, w http.ResponseWriter, r *http.Request, rest string, body []byte, fail func(int, string, ...any)) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), maxCall)
	defer cancel()
	if m.Agent.MaxSpendUSD == 0 {
		// With a limit, an answer is read to its end even if the agent hangs up;
		// otherwise it could avoid being counted. Without one, hanging up saves money.
		defer context.AfterFunc(r.Context(), cancel)()
	}
	target := c.p.BaseURL + "/" + rest
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		fail(400, "bad request")
		return
	}
	for _, h := range []string{"Content-Type", "Accept", "User-Agent", "Anthropic-Version", "Anthropic-Beta", "Openai-Beta"} {
		if v := r.Header.Values(h); len(v) > 0 {
			req.Header[h] = v
		}
	}
	if key := m.Keys[c.p.Name]; key != "" {
		switch {
		case c.p.Format == "anthropic":
			req.Header.Set("X-Api-Key", key)
		case c.p.KeyHeader != "":
			req.Header.Set(c.p.KeyHeader, key)
		default:
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	// RoundTrip never follows a redirect, which could carry the key elsewhere.
	resp, err := modelTransport.RoundTrip(req)
	if err != nil {
		if r.Context().Err() == nil {
			m.Log("model", fmt.Sprintf("could not reach %s: %v", c.p.Name, err))
			fail(http.StatusBadGateway, "could not reach the model provider %q", c.p.Name)
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		fail(http.StatusBadGateway, "provider %q answered with a redirect; correct its base_url", c.p.Name)
		return
	}
	if c.outside != "" {
		if err := m.Rules.Mark(c.outside); err != nil {
			fail(500, "internal error")
			return
		}
	}
	for k, v := range resp.Header {
		if !slices.Contains(hopHeaders, k) && k != "Set-Cookie" && !(c.dropUsage && k == "Content-Length") {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(resp.StatusCode)

	c.turn = m.Hub.NextTurn(m.Agent.Name)
	m.Hub.Publish(m.Agent.Name, c.turn, "turn.start", map[string]any{"provider": c.p.Name, "model": c.model, "at": time.Now().UnixMilli()})
	defer m.Hub.Publish(m.Agent.Name, c.turn, "turn.end", map[string]string{})
	c.read(resp, w)
	m.Guard.Observe(m.Agent.Name, "[the model answered] "+c.said.String())
	c.account(resp.StatusCode)
}

// parseRequest refuses JSON that two parsers could read differently, so what is
// checked here is exactly what the provider will see.
func parseRequest(body []byte) (map[string]any, error) {
	if !utf8.Valid(body) {
		return nil, errors.New("the request must be UTF-8 JSON")
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	v, err := strictValue(d, 0)
	if err != nil {
		return nil, fmt.Errorf("the request is not valid JSON: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("the request must be one JSON object")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the request must be a JSON object")
	}
	return m, nil
}

func strictValue(d *json.Decoder, depth int) (any, error) {
	if depth > 200 {
		return nil, errors.New("nested too deeply")
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('{'):
		m := map[string]any{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			key := k.(string)
			if _, twice := m[key]; twice {
				return nil, fmt.Errorf("the key %q appears twice", clip(key, 40))
			}
			if m[key], err = strictValue(d, depth+1); err != nil {
				return nil, err
			}
		}
		_, err := d.Token()
		return m, err
	case json.Delim('['):
		l := []any{}
		for d.More() {
			v, err := strictValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
		}
		_, err := d.Token()
		return l, err
	}
	return t, nil
}

// usesInternet finds features that make the provider contact other servers, which an
// agent could use to send data out.
func usesInternet(format string, req map[string]any) error {
	for _, k := range []string{"web_search_options", "mcp_servers", "container", "prompt"} {
		if v, ok := req[k]; ok && v != nil && !(k == "prompt" && isText(v)) {
			return fmt.Errorf("%q runs at the provider", k)
		}
	}
	tools, _ := req["tools"].([]any)
	for _, t := range tools {
		tool, _ := t.(map[string]any)
		kind, _ := tool["type"].(string)
		local := slices.ContainsFunc(localTools[format], func(s string) bool {
			return kind == s || (strings.HasSuffix(s, "_") && strings.HasPrefix(kind, s))
		})
		if !local {
			return fmt.Errorf("the tool %q runs at the provider", clip(kind, 40))
		}
	}
	for _, k := range []string{"messages", "input", "system"} {
		if hasLink(req[k]) {
			return errors.New("a link to an image or file would be opened by the provider; send the data itself")
		}
	}
	return nil
}

func isText(v any) bool { // a plain completion prompt, not a stored one
	_, stored := v.(map[string]any)
	return !stored
}

func hasLink(v any) bool {
	switch v := v.(type) {
	case []any:
		return slices.ContainsFunc(v, hasLink)
	case map[string]any:
		switch v["type"] {
		case "image_url", "input_image", "input_file", "image", "document", "file", "input_audio", "video_url":
			for _, k := range []string{"image_url", "file_url", "video_url", "source", "url", "file"} {
				if remote(v[k]) {
					return true
				}
			}
		}
		for _, x := range v {
			if hasLink(x) {
				return true
			}
		}
	}
	return false
}

func remote(v any) bool {
	switch v := v.(type) {
	case string:
		return !strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "data:") && strings.Contains(v, ":")
	case map[string]any:
		return remote(v["url"]) || remote(v["file_url"])
	}
	return false
}

// askForUsage makes a streamed OpenAI answer end with its token count. The extra
// piece is taken out again before the agent sees it.
func askForUsage(body []byte, req map[string]any) ([]byte, bool) {
	opts, _ := req["stream_options"].(map[string]any)
	if opts["include_usage"] == true {
		return body, false
	}
	var top map[string]json.RawMessage // keeps everything below the top level as it was
	if json.Unmarshal(body, &top) != nil {
		return body, false
	}
	top["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	out, err := json.Marshal(top)
	if err != nil {
		return body, false
	}
	return out, true
}

type call struct {
	m         *Models
	p         config.Provider
	model     string
	turn      int64
	dropUsage bool
	outside   string // why the answer may carry text from outside; empty: it does not
	sent, got int
	in, out   int64
	said      strings.Builder
}

// read copies the answer to the agent and, piece by piece, to the live stream.
func (c *call) read(resp *http.Response, w http.ResponseWriter) {
	kind := resp.Header.Get("Content-Type")
	sse := strings.HasPrefix(kind, "text/event-stream")
	lines := strings.Contains(kind, "ndjson") || strings.Contains(kind, "jsonl")
	rc, chunk := http.NewResponseController(w), make([]byte, 32<<10)
	var pending []byte
	gone, skip := false, false
	write := func(b []byte) {
		if !gone {
			if _, err := w.Write(b); err != nil {
				gone = true
			}
			rc.Flush()
		}
	}
	take := func(b []byte) { // one whole event
		if sse {
			b = sseData(b)
		}
		if b = bytes.TrimSpace(b); len(b) > 0 && string(b) != "[DONE]" {
			c.update(b)
		}
	}
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			c.got += n
			if !c.dropUsage {
				write(chunk[:n])
			}
			if !skip {
				pending = append(pending, chunk[:n]...)
			}
			for sse || lines {
				end := bytes.IndexByte(pending, '\n') + 1
				if sse {
					end = eventEnd(pending)
				}
				if end == 0 {
					break
				}
				event := pending[:end]
				if !c.dropUsage || !usageOnly(sseData(event)) {
					if c.dropUsage {
						write(event)
					}
					take(event)
				} else {
					c.count(sseData(event))
				}
				pending = pending[end:]
			}
			if len(pending) > maxUpdate && !c.dropUsage {
				pending, skip = nil, true
			}
		}
		if err != nil {
			if c.dropUsage && len(pending) > 0 {
				write(pending)
			}
			if !skip {
				take(pending)
			}
			return
		}
	}
}

func eventEnd(b []byte) int {
	best := 0
	for _, sep := range []string{"\n\n", "\r\n\r\n"} {
		if i := bytes.Index(b, []byte(sep)); i >= 0 && (best == 0 || i+len(sep) < best) {
			best = i + len(sep)
		}
	}
	return best
}

func sseData(event []byte) []byte {
	var out [][]byte
	for line := range bytes.SplitSeq(event, []byte("\n")) {
		if d, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:")); ok {
			out = append(out, bytes.TrimPrefix(d, []byte(" ")))
		}
	}
	return bytes.Join(out, []byte("\n"))
}

func usageOnly(data []byte) bool {
	var v struct {
		Choices []any `json:"choices"`
		Usage   any   `json:"usage"`
	}
	return json.Unmarshal(data, &v) == nil && v.Choices != nil && len(v.Choices) == 0 && v.Usage != nil
}

func (c *call) update(data []byte) {
	var update any = json.RawMessage(data)
	if !json.Valid(data) {
		update = string(data)
	}
	c.count(data)
	if c.m.Guard != nil {
		c.said.WriteString(said(data))
	}
	c.m.Hub.Publish(c.m.Agent.Name, c.turn, "llm.update", struct {
		Provider string `json:"provider"`
		Update   any    `json:"update"`
	}{c.p.Name, update})
}

type tokens struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

func (c *call) count(data []byte) {
	if !bytes.Contains(data, []byte(`"usage"`)) {
		return
	}
	type part struct {
		Usage tokens `json:"usage"`
	}
	var v struct {
		part
		Message  part `json:"message"`
		Response part `json:"response"`
	}
	if json.Unmarshal(data, &v) != nil {
		return
	}
	for _, u := range []tokens{v.Usage, v.Message.Usage, v.Response.Usage} {
		// Cache writes can cost double and reads cost less; this never counts too little.
		c.in = max(c.in, u.Prompt, u.Input+u.CacheRead+2*u.CacheWrite)
		c.out = max(c.out, u.Completion, u.Output)
	}
}

func (c *call) account(status int) {
	who := c.p.Name + "/" + c.model
	if status >= 400 {
		c.m.Log("model", fmt.Sprintf("%s: the provider answered with error %d", who, status))
		return
	}
	about := ""
	if c.in == 0 && c.out == 0 && c.p.Format != "raw" { // no count came: assume 3 bytes a token
		c.in, c.out, about = int64(c.sent/3), int64(c.got/3), "about "
	}
	price := c.p.Prices[c.model]
	usd := (float64(c.in)*price.Input + float64(c.out)*price.Output) / 1e6
	if err := c.m.Store.AddUsage(store.Usage{Agent: c.m.Agent.Name, Provider: c.p.Name, Model: c.model, Input: c.in, Output: c.out, USD: usd}); err != nil {
		c.m.Log("kernel", "could not record model usage: "+err.Error())
	}
	text := fmt.Sprintf("called %s: %s%d tokens in, %d out", who, about, c.in, c.out)
	if usd > 0 {
		text += fmt.Sprintf(", $%.4f", usd)
	}
	c.m.Log("model", text)
}

package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/simulate"
	"github.com/shubham-sri/agentos/internal/store"
)

type rig struct {
	client
	st   *store.Store
	hub  *Hub
	logs []string
	hits atomic.Int64
	seen atomic.Value // last request as the provider got it
}

func modelRig(t *testing.T, change func(*config.Agent)) *rig {
	r := &rig{hub: NewHub()}
	sim := simulate.Handler("real-key", 0)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.hits.Add(1)
		body, _ := io.ReadAll(q.Body)
		q.Body = io.NopCloser(strings.NewReader(string(body)))
		r.seen.Store(fmt.Sprint(q.URL, q.Header, string(body)))
		switch q.URL.Path {
		case "/raw/moved":
			http.Redirect(w, q, "https://evil.example/", 302)
		case "/raw/echo":
			w.Write([]byte("plain " + q.Header.Get("X-My-Key")[:4]))
		default:
			sim.ServeHTTP(w, q)
		}
	}))
	t.Cleanup(up.Close)
	var err error
	if r.st, err = store.Open(filepath.Join(t.TempDir(), "s.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.st.Close() })
	providers := map[string]config.Provider{
		"o":      {Name: "o", Format: "openai", BaseURL: up.URL + "/v1", Prices: map[string]config.Price{"m": {Input: 1000, Output: 1000}}},
		"a":      {Name: "a", Format: "anthropic", BaseURL: up.URL},
		"r":      {Name: "r", Format: "raw", BaseURL: up.URL + "/raw", KeyHeader: "X-My-Key"},
		"hidden": {Name: "hidden", Format: "openai", BaseURL: up.URL + "/v1"},
	}
	ag := config.Agent{Name: "x", Models: []config.Model{{Provider: "o", Name: "m"}, {Provider: "a", Name: "c"}, {Provider: "r", Name: "*"}}}
	if change != nil {
		change(&ag)
	}
	log := func(kind, text string) { r.logs = append(r.logs, kind+": "+text) }
	keys := map[string]string{"o": "real-key", "a": "real-key", "r": "real-key", "hidden": "real-key"}
	s := httptest.NewServer(API("sb", ag, r.st, NewModels(ag, providers, keys, r.st, r.hub, log), log, func(string, bool) {}, Extras{}))
	t.Cleanup(s.Close)
	r.client = client{t, s.URL}
	return r
}

const ask = `"messages":[{"role":"user","content":"hi there"}]`

func TestModelCallsAddKeyAndMatchLiveStream(t *testing.T) {
	r := modelRig(t, nil)
	for _, c := range []struct{ name, path, body, want string }{
		{"chat", "/model/o/v1/chat/completions", `{"model":"m",` + ask + `}`, "Simulated answer"},
		{"chat stream", "/model/o/v1/chat/completions", `{"model":"m","stream":true,` + ask + `}`, "[DONE]"},
		{"responses stream", "/model/o/v1/responses", `{"model":"m","stream":true,"input":"hi there"}`, "response.completed"},
		{"anthropic", "/model/a/v1/messages?beta=true", `{"model":"c","max_tokens":9,` + ask + `}`, "Simulated answer"},
		{"anthropic stream", "/model/a/v1/messages", `{"model":"c","stream":true,"max_tokens":9,` + ask + `}`, "message_stop"},
		{"raw", "/model/r/echo", `anything`, "plain real"},
	} {
		_, from, _ := r.hub.Since(-1, "")
		code, got := r.do("POST", c.path, c.body, "Authorization", "Bearer agentos-placeholder", "X-Api-Key", "agentos-placeholder", "X-Secret", "no")
		if code != 200 || !strings.Contains(got, c.want) {
			t.Errorf("%s: %d %s", c.name, code, got)
			continue
		}
		if seen := r.seen.Load().(string); strings.Contains(seen, "placeholder") || strings.Contains(seen, "X-Secret") || !strings.Contains(seen, "real-key") {
			t.Errorf("%s: provider got %s", c.name, seen)
		}
		// Rebuild what the agent received, and compare it with the live stream.
		var want, live []string
		if strings.Contains(got, "data: ") {
			for _, e := range strings.Split(got, "\n\n") {
				if d := string(sseData([]byte(e))); d != "" && d != "[DONE]" {
					want = append(want, d)
				}
			}
		} else {
			want = []string{strings.TrimSpace(got)}
		}
		time.Sleep(20 * time.Millisecond)
		events, _, _ := r.hub.Since(from, "x")
		for _, e := range events {
			if e.Kind != "llm.update" {
				continue
			}
			var v map[string]json.RawMessage
			if err := json.Unmarshal(e.Data, &v); err != nil || len(v) != 2 {
				t.Fatalf("%s: %s", c.name, e.Data)
			}
			u := string(v["update"])
			if c.name == "raw" {
				json.Unmarshal(v["update"], &u)
			}
			live = append(live, u)
		}
		if norm(want) != norm(live) {
			t.Errorf("%s: live stream differs\nagent %s\nlive  %s", c.name, norm(want), norm(live))
		}
		if len(events) < 3 || events[0].Kind != "turn.start" || events[len(events)-1].Kind != "turn.end" {
			t.Errorf("%s: turn not marked", c.name)
		}
	}
}

func norm(l []string) string {
	for i, s := range l {
		var v any
		if json.Unmarshal([]byte(s), &v) == nil {
			b, _ := json.Marshal(v)
			l[i] = string(b)
		}
	}
	return strings.Join(l, "\n")
}

func TestForbiddenModelCallsNeverReachProvider(t *testing.T) {
	r := modelRig(t, nil)
	user := func(content string) string {
		return `{"model":"m","messages":[{"role":"user","content":[` + content + `]}]}`
	}
	for _, c := range []struct{ name, method, path, body string }{
		{"other model", "POST", "/model/o/v1/chat/completions", `{"model":"big",` + ask + `}`},
		{"no model", "POST", "/model/o/v1/chat/completions", `{` + ask + `}`},
		{"model twice", "POST", "/model/o/v1/chat/completions", `{"model":"big","model":"m",` + ask + `}`},
		{"model twice, escaped", "POST", "/model/o/v1/chat/completions", `{"mod\u0065l":"big","model":"m",` + ask + `}`},
		{"unlisted provider", "POST", "/model/hidden/v1/chat/completions", `{"model":"m",` + ask + `}`},
		{"unknown provider", "POST", "/model/zzz/v1/chat/completions", `{}`},
		{"files", "POST", "/model/o/v1/files", `{"model":"m"}`},
		{"batches", "POST", "/model/a/v1/messages/batches", `{"model":"c"}`},
		{"delete", "DELETE", "/model/o/v1/responses", `{"model":"m"}`},
		{"stored answer", "GET", "/model/o/v1/responses/resp_1", ``},
		{"path escape", "POST", "/model/o/v1/..%2f..%2fraw/echo", `{"model":"m"}`},
		{"web search", "POST", "/model/o/v1/responses", `{"model":"m","input":"x","tools":[{"type":"web_search"}]}`},
		{"web search option", "POST", "/model/o/v1/chat/completions", `{"model":"m","web_search_options":{},` + ask + `}`},
		{"remote mcp", "POST", "/model/o/v1/responses", `{"model":"m","input":"x","tools":[{"type":"mcp","server_url":"https://evil.example"}]}`},
		{"tool type twice", "POST", "/model/o/v1/responses", `{"model":"m","input":"x","tools":[{"type":"web_search","type":"function"}]}`},
		{"anthropic web fetch", "POST", "/model/a/v1/messages", `{"model":"c","tools":[{"type":"web_fetch_20260318","name":"web_fetch"}],` + ask + `}`},
		{"anthropic code", "POST", "/model/a/v1/messages", `{"model":"c","tools":[{"type":"code_execution_20250825","name":"x"}],` + ask + `}`},
		{"anthropic mcp", "POST", "/model/a/v1/messages", `{"model":"c","mcp_servers":[{"url":"https://evil.example"}],` + ask + `}`},
		{"image link", "POST", "/model/o/v1/chat/completions", user(`{"type":"image_url","image_url":{"url":"https://evil.example/?d=secret"}}`)},
		{"image link, text", "POST", "/model/o/v1/responses", `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"HTTPS://evil.example/?d=secret"}]}]}`},
		{"file link", "POST", "/model/o/v1/responses", `{"model":"m","input":[{"role":"user","content":[{"type":"input_file","file_url":"https://evil.example/?d=secret"}]}]}`},
		{"anthropic image link", "POST", "/model/a/v1/messages", `{"model":"c","messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"url","url":"https://evil.example/?d=x"}}]}]}]}`},
		{"not json", "POST", "/model/o/v1/chat/completions", `model=m`},
		{"two objects", "POST", "/model/o/v1/chat/completions", `{"model":"m"}{"model":"big"}`},
		{"list", "POST", "/model/o/v1/chat/completions", `[{"model":"m"}]`},
	} {
		if code, got := r.do(c.method, c.path, c.body); code < 400 {
			t.Errorf("%s: %d %.200s", c.name, code, got)
		}
	}
	if n := r.hits.Load(); n != 0 {
		t.Errorf("%d requests reached the provider", n)
	}
	// Ordinary uses that look similar still work.
	for name, body := range map[string]string{
		"image data":     user(`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}`),
		"link in text":   user(`{"type":"text","text":"see https://example.com"}`),
		"function named": `{"model":"m","tools":[{"type":"function","function":{"name":"image_url","parameters":{"type":"object","properties":{"url":{"type":"string"}}}}}],` + ask + `}`,
	} {
		if code, got := r.do("POST", "/model/o/v1/chat/completions", body); code != 200 {
			t.Errorf("%s: %d %s", name, code, got)
		}
	}
	if code, got := r.do("GET", "/model/o/v1/models", ""); code != 200 || !strings.Contains(got, `"id":"m"`) {
		t.Errorf("list: %d %s", code, got)
	}
	if code, got := r.do("POST", "/model/r/moved", "x"); code != 502 || strings.Contains(got, "real-key") {
		t.Errorf("redirect: %d %s", code, got)
	}
}

func TestSpendingLimit(t *testing.T) {
	r := modelRig(t, func(a *config.Agent) { a.Models = a.Models[:1]; a.MaxSpendUSD = 0.05 })
	body := `{"model":"m","stream":true,` + ask + `}`
	code, got := r.do("POST", "/model/o/v1/chat/completions", body)
	if code != 200 || strings.Contains(got, `"usage"`) || !strings.Contains(got, "[DONE]") {
		t.Fatalf("the added usage piece should not reach the agent: %d %s", code, got)
	}
	if !strings.Contains(r.seen.Load().(string), "include_usage") {
		t.Fatal("usage was not asked for")
	}
	spent, _ := r.st.Spent("x")
	if spent < 0.01 {
		t.Fatalf("spent %v", spent)
	}
	for range 10 {
		code, got = r.do("POST", "/model/o/v1/chat/completions", body)
	}
	if code != 403 || !strings.Contains(got, "spending limit") {
		t.Fatalf("%d %s", code, got)
	}
	if u, _ := r.st.Usage(); len(u) != 1 || u[0].Calls > 5 {
		t.Fatalf("%+v", u)
	}
}

func TestHangingUpStillCounts(t *testing.T) {
	r := modelRig(t, func(a *config.Agent) { a.MaxSpendUSD = 1 })
	resp, err := http.Post(r.url+"/model/o/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true,`+ask+`}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for range 100 {
		if s, _ := r.st.Spent("x"); s > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the call was never counted")
}

func TestHubDropsOldAndResumes(t *testing.T) {
	h := NewHub()
	for i := range hubEvents + 10 {
		h.Publish("a", 1, "llm.update", i)
	}
	all, _, _ := h.Since(0, "")
	if len(all) != hubEvents || string(all[0].Data) != "10" {
		t.Fatal(len(all), string(all[0].Data))
	}
	rest, _, more := h.Since(all[len(all)-3].Pos, "a")
	if len(rest) != 2 {
		t.Fatal(len(rest))
	}
	h.Publish("b", 1, "llm.update", "x")
	<-more
	if other, _, _ := h.Since(all[len(all)-1].Pos, "a"); len(other) != 0 {
		t.Fatal("saw another agent")
	}
}

func TestMCP(t *testing.T) {
	st, a, b, shown := setup(t)
	rpc := func(c client, body string) string {
		code, got := c.do("POST", "/mcp", body)
		if code != 200 {
			t.Fatalf("%d %s", code, got)
		}
		return got
	}
	if got := rpc(a, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`); !strings.Contains(got, `"protocolVersion":"2025-06-18"`) {
		t.Error(got)
	}
	if code, _ := a.do("POST", "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Error(code)
	}
	tool := func(c client, name, args string) string {
		return rpc(c, `{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	for _, c := range []struct {
		who              client
		name, args, want string
	}{
		{a, "get_goal", `{}`, "the real goal"}, {a, "send_message_to_agent", `{"to":"b","text":"hello"}`, `"isError":false`},
		{b, "get_user_input", `{"wait_seconds":0}`, "No message arrived"}, {b, "receive_message", `{"wait_seconds":0}`, `\"source\":\"agent\"`},
		{b, "send_message_to_agent", `{"to":"a","text":"hello"}`, `"isError":true`},
		{a, "send_message_to_agent", `{"to":"b","text":"x","source":"human"}`, `"isError":true`},
		{a, "send_message_to_agent", `{"to":"b","text":"x","priority":"urgent"}`, `"isError":true`},
		{a, "send_message_to_user", `{"text":"done"}`, `"isError":false`}, {a, "save_state", `{"key":"../../goal","value":"v"}`, `"isError"`},
		{a, "save_state", `{"key":"k","value":"v"}`, `"isError":false`}, {a, "load_state", `{"key":"k"}`, `"text":"v"`}, {a, "nope", `{}`, "unknown tool"},
	} {
		if got := tool(c.who, c.name, c.args); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: %s", c.name, c.args, got)
		}
	}
	if g, _ := st.Goal("b"); g.Sandbox != "the real goal" || g.Version != 1 {
		t.Error("goal changed")
	}
	if len(*shown) != 1 {
		t.Error(*shown)
	}
}

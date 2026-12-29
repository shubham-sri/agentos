package host

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/store"
)

var resumed string // by the page, in a test

func setup(t *testing.T) (*httptest.Server, *store.Store, *gateway.Hub) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.SeedGoal("", "g")
	hub := gateway.NewHub()
	sb := &config.Sandbox{Name: "sb", Agents: []config.Agent{{Name: "a"}, {Name: "b"}}}
	ctx, cancel := context.WithCancel(context.Background())
	s := httptest.NewServer(Handler(ctx, "secret", sb, st, hub, Controls{
		Stop:      func() { st.SetStopped(&store.Stop{Reason: "you pressed stop", Snapshot: "s1"}) },
		Resume:    func(_ context.Context, id, goal string) error { resumed = id + " " + goal; return st.SetStopped(nil) },
		Snapshots: func() ([]Snapshot, error) { return []Snapshot{{ID: "s1"}}, nil }}))
	t.Cleanup(func() { cancel(); s.Close(); st.Close() })
	return s, st, hub
}

func do(t *testing.T, method, url, body string, change func(*http.Request)) *http.Response {
	r, _ := http.NewRequest(method, url, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer secret")
	if change != nil {
		change(r)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestOnlyTheHumanGetsIn(t *testing.T) {
	s, st, _ := setup(t)
	for _, path := range []string{"/v1/stream", "/v1/agents/a/stream", "/v1/log", "/v1/status", "POST /v1/messages", "POST /v1/goal",
		"POST /v1/approvals/1", "POST /v1/stop", "POST /v1/resume", "/v1/snapshots", "/v1/cards", "/v1/agents/a/card"} {
		method := "GET"
		if p, ok := strings.CutPrefix(path, "POST "); ok {
			method, path = "POST", p
		}
		for name, change := range map[string]func(*http.Request){
			"no token":    func(r *http.Request) { r.Header.Del("Authorization") },
			"wrong token": func(r *http.Request) { r.Header.Set("Authorization", "Bearer secre") },
			"in the url":  func(r *http.Request) { r.Header.Del("Authorization"); r.URL.RawQuery = "token=secret" },
			"other host":  func(r *http.Request) { r.Host = "evil.example:7080" },
		} {
			if res := do(t, method, s.URL+path, `{"to":"a","text":"x"}`, change); res.StatusCode != 401 && res.StatusCode != 403 {
				t.Errorf("%s %s: %d", path, name, res.StatusCode)
			}
		}
	}
	if g, _ := st.Goal("a"); g.Sandbox != "g" {
		t.Error("goal changed")
	}
	if res := do(t, "GET", s.URL+"/", "", nil); res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Error("page", res.StatusCode)
	}
	do(t, "POST", s.URL+"/v1/messages", `{"to":"a","text":"hello","priority":"urgent"}`, nil)
	if m, _ := st.Receive(context.Background(), "a", true, 0); m == nil || m.Text != "hello" || m.Priority != "urgent" {
		t.Errorf("%+v", m)
	}
	do(t, "POST", s.URL+"/v1/goal", `{"text":"new"}`, nil)
	if g, _ := st.Goal("b"); g.Sandbox != "new" {
		t.Errorf("%+v", g)
	}
}

func TestStreamFormatAndResume(t *testing.T) {
	s, _, hub := setup(t)
	read := func(path, last string, n int) (out []string) {
		res := do(t, "GET", s.URL+path, "", func(r *http.Request) { r.Header.Set("Last-Event-ID", last) })
		done := time.AfterFunc(5*time.Second, func() { res.Body.Close() })
		defer done.Stop()
		for sc := bufio.NewScanner(res.Body); len(out) < n && sc.Scan(); {
			if l := sc.Text(); l != "" && !strings.HasPrefix(l, ":") {
				out = append(out, l)
			}
		}
		return out
	}
	hub.Publish("a", 7, "llm.update", map[string]any{"provider": "p", "update": 1})
	hub.Publish("b", 1, "llm.update", map[string]any{"provider": "p", "update": 2})
	got := read("/v1/stream?from=start", "", 6)
	if len(got) != 6 || !strings.HasSuffix(got[0], ":a:7") || got[1] != "event: llm.update" || got[2] != `data: {"provider":"p","update":1}` {
		t.Fatalf("%q", got)
	}
	if again := read("/v1/stream", strings.TrimPrefix(got[0], "id: "), 3); len(again) != 3 || !strings.HasSuffix(again[0], ":b:1") {
		t.Fatalf("resume: %q", again)
	}
	if one := read("/v1/agents/b/stream?from=start", "", 3); len(one) != 3 || !strings.HasSuffix(one[0], ":b:1") {
		t.Fatalf("one agent: %q", one)
	}
	time.AfterFunc(200*time.Millisecond, func() { hub.Publish("a", 8, "turn.end", struct{}{}) })
	if live := read("/v1/stream", "", 3); len(live) != 3 || !strings.HasSuffix(live[0], ":a:8") {
		t.Fatalf("live: %q", live)
	}
}

func TestStopResumeAndApprovals(t *testing.T) {
	s, st, _ := setup(t)
	status := func() string {
		b, _ := io.ReadAll(do(t, "GET", s.URL+"/v1/status", "", nil).Body)
		return string(b)
	}
	if text := status(); !strings.Contains(text, `"stopped":null`) || !strings.Contains(text, `"approvals":[]`) || !strings.Contains(text, `"guards":[]`) {
		t.Error(text)
	}
	do(t, "POST", s.URL+"/v1/stop", "{}", nil)
	if text := status(); !strings.Contains(text, "you pressed stop") {
		t.Error(text)
	}
	do(t, "POST", s.URL+"/v1/resume", `{"snapshot":"latest","goal":"g2"}`, nil)
	if x, _ := st.Stopped(); x != nil || resumed != "latest g2" {
		t.Error(x, resumed)
	}
	for i, body := range []string{`{"approve":true}`, `{"approve":false}`} {
		id, err := st.Hold(store.Approval{Agent: "a", Kind: "message", To: "b", Priority: "normal", Text: "held"})
		if err != nil {
			t.Fatal(err)
		}
		url := fmt.Sprintf("%s/v1/approvals/%d", s.URL, id)
		if res := do(t, "POST", url, `{}`, nil); res.StatusCode != 400 {
			t.Error("an empty answer counted:", res.StatusCode)
		}
		if res := do(t, "POST", url, body, nil); res.StatusCode != 200 {
			t.Error(res.StatusCode)
		}
		if res := do(t, "POST", url, `{"approve":true}`, nil); res.StatusCode == 200 {
			t.Error("decided twice")
		}
		m, _ := st.Receive(context.Background(), "b", false, 0)
		if (m != nil) != (i == 0) || m != nil && m.Source != store.Agent {
			t.Errorf("%+v", m)
		}
	}
}

func TestStatusShowsOutsideContent(t *testing.T) {
	s, st, _ := setup(t)
	st.Mark("a", "connected to example.com:443")
	id, _, err := st.AskHost(store.Approval{Agent: "a", To: "new.example:443", Text: "connect to new.example:443"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(do(t, "GET", s.URL+"/v1/status", "", nil).Body)
	for _, want := range []string{`"reason":"connected to example.com:443"`, `"outside_content":null`, `"kind":"host","to":"new.example:443"`, `"outside_content":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	do(t, "POST", fmt.Sprintf("%s/v1/approvals/%d", s.URL, id), `{"approve":true}`, nil)
	if ok, _ := st.Contact("a", store.ToHost, "new.example:443"); !ok {
		t.Error("the page's approval did not count")
	}
	if e, _ := st.Events(-1, "a", 9); len(e) != 1 || e[0].Text != "you approved connections to new.example:443" {
		t.Errorf("%+v", e)
	}
}

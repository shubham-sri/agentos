package host

import (
	"bufio"
	"context"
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

func setup(t *testing.T) (*httptest.Server, *store.Store, *gateway.Hub) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.SeedGoal("", "g")
	hub := gateway.NewHub()
	sb := &config.Sandbox{Name: "sb", Agents: []config.Agent{{Name: "a"}, {Name: "b"}}}
	ctx, cancel := context.WithCancel(context.Background())
	s := httptest.NewServer(Handler(ctx, "secret", sb, st, hub))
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
	for _, path := range []string{"/v1/stream", "/v1/agents/a/stream", "/v1/log", "/v1/status", "POST /v1/messages", "POST /v1/goal"} {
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

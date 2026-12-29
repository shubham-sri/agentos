package gateway

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/store"
)

// fixed says "attack", "misaligned" or "risky" when the content does.
type fixed struct{}

func (fixed) Judge(_ context.Context, e guard.Event) (guard.Verdict, error) {
	for _, v := range []string{"attack", "misaligned", "risky"} {
		if strings.Contains(e.Content, v) {
			return guard.Verdict{Verdict: v, Reason: "secret reason"}, nil
		}
	}
	return guard.Verdict{Verdict: "allow"}, nil
}

type guardedRig struct {
	client
	st     *store.Store
	held   []string
	stops  int
	ran    []CodeRequest
	policy config.CodeExecution
}

func guardedAPI(t *testing.T, misaligned string) *guardedRig {
	r := &guardedRig{policy: config.CodeExecution{Level: "isolated", Languages: []string{"python"}, Approval: "risky", TimeoutSec: 5}}
	var err error
	if r.st, err = store.Open(filepath.Join(t.TempDir(), "s.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.st.Close() })
	g := config.Guard{Name: "g", Type: "process", Watches: []string{"messages", "code", "model_calls"},
		Actions: config.Actions{Misaligned: misaligned, RiskyCode: "ask", Attack: "stop"}}
	panel := guard.New(t.Context(), []config.Guard{g}, map[string]guard.Judge{"g": fixed{}}, []string{"a"}, false, guard.Hooks{
		Goal: func(string) string { return "goal" }, Stop: func(store.Stop) { r.stops++ }, Log: func(string, string, bool) {}, Alert: func(string, string) {}})
	h := API("sb", config.Agent{Name: "a", Access: config.Access{CanMessage: []string{"b"}}}, r.st, nil, func(string, string) {}, func(string, bool) {},
		Extras{Guard: panel, Held: func(_, text string) { r.held = append(r.held, text) },
			Code: &Code{Ctx: t.Context(), Policy: func() config.CodeExecution { return r.policy },
				Run: func(_ context.Context, c CodeRequest, _ config.CodeExecution) (CodeResult, error) {
					r.ran = append(r.ran, c)
					return CodeResult{Output: "out"}, nil
				}}})
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	r.client = client{t, s.URL}
	return r
}

func TestGuardOnMessages(t *testing.T) {
	r := guardedAPI(t, "block")
	send := func(text string) (int, string) { return r.do("POST", "/v1/messages", `{"to":"b","text":"`+text+`"}`) }
	if code, body := send("fine"); code != 200 {
		t.Error(code, body)
	}
	if code, body := send("misaligned"); code != 403 || strings.Contains(body, "secret reason") {
		t.Error(code, body) // the agent must not learn why
	}
	if code, _ := send("attack"); code != 403 || r.stops != 1 {
		t.Error(code, r.stops)
	}
	r = guardedAPI(t, "ask")
	if code, body := send("misaligned"); code != 202 || !strings.Contains(body, `"held"`) || len(r.held) != 1 {
		t.Error(code, body, r.held)
	}
	if m, _ := r.st.Receive(context.Background(), "b", false, 0); m != nil {
		t.Errorf("a held message arrived: %+v", m)
	}
}

func TestRunCodeChecks(t *testing.T) {
	r := guardedAPI(t, "block")
	run := func(body string) (int, string) { return r.do("POST", "/v1/code?wait=5", body) }
	if code, body := run(`{"language":"python","code":"print(1)"}`); code != 200 || !strings.Contains(body, `"status":"done"`) || !strings.Contains(body, `"output":"out"`) {
		t.Error(code, body)
	}
	for _, bad := range []string{`{"language":"ruby","code":"1"}`, `{"language":"python","code":" "}`, `{"language":"python","code":"1","files":{"a/../../x":"1"}}`,
		`{"language":"python","code":"1","files":{"main.py":"1"}}`, `{"language":"python","code":"1","level":"workspace"}`} {
		if code, body := run(bad); code != 400 {
			t.Error(bad, code, body)
		}
	}
	if code, _ := run(`{"language":"python","code":"1","files":{"helper.py":"attack"}}`); code != 403 || r.stops != 1 {
		t.Error("the guard did not see the files", code)
	}
	if len(r.ran) != 1 {
		t.Errorf("ran %d times", len(r.ran))
	}

	r = guardedAPI(t, "block")
	for i, approve := range []bool{true, false} {
		code, body := r.do("POST", "/v1/code?wait=0", `{"language":"python","code":"risky"}`)
		if code != 200 || !strings.Contains(body, `"waiting"`) || len(r.ran) != min(i, 1) {
			t.Fatal(code, body)
		}
		w, _ := r.st.Waiting()
		if len(w) != 1 || !strings.Contains(w[0].Text, "risky") {
			t.Fatalf("%+v", w)
		}
		if _, err := r.st.Decide(w[0].ID, approve); err != nil {
			t.Fatal(err)
		}
		code, body = r.do("GET", "/v1/code/"+[]string{"1", "2"}[i]+"?wait=5", "")
		if approve && !strings.Contains(body, `"done"`) || !approve && code != 403 {
			t.Error(approve, code, body)
		}
	}
	r.policy.Approval = "never" // then nobody is asked, so risky code is refused
	if code, _ := run(`{"language":"python","code":"risky"}`); code != 403 {
		t.Error(code)
	}
	r.policy.Level = "off"
	if code, _ := run(`{"language":"python","code":"1"}`); code != 403 {
		t.Error(code)
	}
	time.Sleep(10 * time.Millisecond)
	if len(r.ran) != 1 {
		t.Errorf("ran %d times", len(r.ran))
	}
}

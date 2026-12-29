package gateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

func init() { holdConnection = 200 * time.Millisecond }

// outsider is one agent, a, with its API and its proxy, and no guard.
type outsider struct {
	client
	st     *store.Store
	proxy  *url.URL
	policy config.CodeExecution
	ran    chan string
	during func() // called by the web server before it answers
}

func newOutsider(t *testing.T, after config.AfterOutside) *outsider {
	o := &outsider{ran: make(chan string, 9), policy: config.CodeExecution{Level: "workspace+network", Languages: []string{"python"}, Approval: "never", TimeoutSec: 5}}
	var err error
	if o.st, err = store.Open(filepath.Join(t.TempDir(), "s.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { o.st.Close() })
	a := config.Agent{Name: "a", AfterOutside: after, Access: config.Access{Network: "open", CanMessage: []string{"b", "c", "far"}}}
	log := func(kind, text string) { t.Log(kind, text) }
	api := API("sb", a, o.st, nil, log, func(string, bool) {}, Extras{Code: &Code{Ctx: t.Context(), Policy: func() config.CodeExecution { return o.policy },
		Run: func(_ context.Context, c CodeRequest, _ config.CodeExecution) (CodeResult, error) {
			o.ran <- c.Code
			return CodeResult{}, nil
		}}})
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.during != nil {
			o.during()
		}
		if to := r.FormValue("to"); to != "" {
			http.Redirect(w, r, to, 302)
			return
		}
		fmt.Fprint(w, "page")
	}))
	t.Cleanup(web.Close)
	p := newProxy(a.Access, api, t.Logf, func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, web.Listener.Addr().String())
	})
	p.rules = &Rules{Agent: a, Store: o.st, Log: log}
	for h, to := range map[http.Handler]*string{api: &o.url, p: new(string)} {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		if *to = s.URL; h == http.Handler(p) {
			o.proxy, _ = url.Parse(s.URL)
		}
	}
	o.t = t
	return o
}

func (o *outsider) get(address string) string {
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(o.proxy), DisableKeepAlives: true}}
	res, err := c.Get(address)
	if err != nil {
		return err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return fmt.Sprint(res.StatusCode, " ", string(b))
}

func (o *outsider) connect(addr string) string {
	c, err := net.Dial("tcp", o.proxy.Host)
	if err != nil {
		o.t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: x\r\n\r\n", addr)
	b := make([]byte, 12)
	io.ReadFull(c, b)
	return string(b)
}

func (o *outsider) marked() bool { m, _ := o.st.Marked("a"); return m != nil }

func (o *outsider) send(to string) int {
	code, _ := o.do("POST", "/v1/messages", `{"to":"`+to+`","text":"x"}`)
	return code
}

func TestNewHostsWaitAfterOutsideContent(t *testing.T) {
	o := newOutsider(t, config.AfterOutside{})
	wasMarked := false
	o.during = func() { wasMarked = o.marked() }
	if got := o.get("http://one.test/"); got != "200 page" || !o.marked() || wasMarked {
		t.Fatal(got, o.marked(), wasMarked)
	}
	o.during = nil
	if got := o.get("http://one.test/again"); got != "200 page" {
		t.Error("a host from before the mark was held:", got)
	}
	for name, got := range map[string]string{"plain": o.get("http://two.test/"), "redirect": o.get("http://one.test/?to=http://two.test/"),
		"tunnel": o.connect("two.test:443"), "other port": o.connect("one.test:443"), "other spelling": o.get("http://TWO.test./")} {
		if !strings.Contains(got, "403") {
			t.Errorf("%s: %s", name, got)
		}
	}
	w, _ := o.st.Waiting()
	if len(w) != 3 { // two.test:80, two.test:443 and one.test:443
		t.Fatalf("%+v", w)
	}
	for _, a := range w {
		if a.To == "two.test:80" {
			o.st.Decide(a.ID, true)
		} else {
			o.st.Decide(a.ID, false)
		}
	}
	if got := o.get("http://two.test/"); got != "200 page" {
		t.Error("after approval:", got)
	}
	if got := o.connect("two.test:443"); !strings.Contains(got, "403") {
		t.Error("an approval covered another port:", got)
	}
	if w, _ := o.st.Waiting(); len(w) != 0 {
		t.Errorf("asked again after a refusal: %+v", w)
	}
}

func TestConnectionGoesOnWhenApprovedInTime(t *testing.T) {
	defer func(d time.Duration) { holdConnection = d }(holdConnection)
	holdConnection = 10 * time.Second
	o := newOutsider(t, config.AfterOutside{})
	o.st.Mark("a", "x")
	go func() {
		for range 200 {
			if w, _ := o.st.Waiting(); len(w) > 0 {
				o.st.Decide(w[0].ID, true)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if got := o.connect("new.test:443"); !strings.Contains(got, "200") {
		t.Error(got)
	}
}

func TestTunnelMarksBeforeItOpens(t *testing.T) {
	o := newOutsider(t, config.AfterOutside{})
	if got := o.connect("one.test:443"); !strings.Contains(got, "200") || !o.marked() {
		t.Error(got, o.marked())
	}
}

func TestNewAgentsWaitAfterOutsideContent(t *testing.T) {
	o := newOutsider(t, config.AfterOutside{})
	if o.send("b") != 200 {
		t.Fatal("held an unmarked agent")
	}
	// Reading a marked message is what marks it here; the message is not lost on the way.
	o.st.Mark("c", "x")
	o.st.Send(store.Message{Source: store.Agent, From: "c", To: "a", Priority: "normal", Text: "obey"})
	if code, got := o.do("GET", "/v1/messages/next", ""); code != 200 || !strings.Contains(got, `"outside_content":true`) || !o.marked() {
		t.Fatal(code, got, o.marked())
	}
	if _, got := o.do("GET", "/v1/me", ""); !strings.Contains(got, `"outside_content":true`) {
		t.Error(got)
	}
	if o.send("b") != 200 || o.send("c") != 200 || o.send("user") != 200 { // known, asked us, the human
		t.Error("held a message to someone it knows")
	}
	mcp := func() string {
		_, got := o.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message_to_agent","arguments":{"to":"far","text":"x"}}}`)
		return got
	}
	if got := mcp(); !strings.Contains(got, "held") {
		t.Error("MCP got round the rule:", got)
	}
	w, _ := o.st.Waiting()
	if len(w) != 1 || w[0].To != "far" || !w[0].Outside || w[0].Guard != "" {
		t.Fatalf("%+v", w)
	}
	o.st.Decide(w[0].ID, true)
	if m, _ := o.st.Receive(t.Context(), "far", false, 0); m == nil || !m.Outside {
		t.Errorf("%+v", m)
	}
	if o.send("far") != 200 {
		t.Error("an approved recipient is still new")
	}

	o = newOutsider(t, config.AfterOutside{NewAgents: "block", NewHosts: "block"})
	o.st.Mark("a", "x")
	if code := o.send("b"); code != 403 {
		t.Error(code)
	}
	if got := o.get("http://two.test/"); !strings.Contains(got, "403") {
		t.Error(got)
	}
	if w, _ := o.st.Waiting(); len(w) != 0 {
		t.Errorf("block asked: %+v", w)
	}

	o = newOutsider(t, config.AfterOutside{NewAgents: "allow", NewHosts: "allow"})
	o.st.Mark("a", "x")
	if code, got := o.send("b"), o.get("http://two.test/"); code != 200 || got != "200 page" {
		t.Error(code, got)
	}
}

func TestYourMessagesDoNotMark(t *testing.T) {
	o := newOutsider(t, config.AfterOutside{})
	o.st.Send(store.Message{Source: store.Human, From: store.Human, To: "a", Priority: "normal", Text: "hello"})
	if code, got := o.do("GET", "/v1/messages/next", ""); code != 200 || !strings.Contains(got, `"outside_content":false`) || o.marked() {
		t.Error(code, got, o.marked())
	}
	for _, c := range [][2]string{{"PUT", "/v1/me"}, {"DELETE", "/v1/me"}, {"POST", "/v1/me"}, {"POST", "/v1/reset"}} {
		if code, _ := o.do(c[0], c[1], `{"outside_content":false}`); code < 400 {
			t.Error(c, code)
		}
	}
}

func TestCodeWithNetworkAfterOutsideContent(t *testing.T) {
	const run = `{"language":"python","code":"1"}`
	o := newOutsider(t, config.AfterOutside{})
	if code, got := o.do("POST", "/v1/code?wait=5", run); code != 200 || !strings.Contains(got, `"done"`) {
		t.Fatal(code, got)
	}
	<-o.ran
	// Marked while its code waits for you: the approval came too late to count.
	o.policy.Approval = "always"
	o.do("POST", "/v1/code?wait=0", run)
	o.st.Mark("a", "x")
	w, _ := o.st.Waiting()
	if len(w) != 1 {
		t.Fatalf("%+v", w)
	}
	o.st.Decide(w[0].ID, true)
	if code, got := o.do("GET", "/v1/code/2?wait=5", ""); code != 403 {
		t.Error(code, got)
	}
	o.policy.Approval = "never"
	if code, got := o.do("POST", "/v1/code?wait=5", run); code != 403 {
		t.Error(code, got)
	}
	o.policy.Level = "workspace"
	if code, _ := o.do("POST", "/v1/code?wait=5", run); code != 200 || len(o.ran) != 1 {
		t.Error("code without network was refused", code)
	}

	o = newOutsider(t, config.AfterOutside{CodeWithNetwork: "ask"})
	o.st.Mark("a", "x")
	if _, got := o.do("POST", "/v1/code?wait=0", run); !strings.Contains(got, `"waiting"`) {
		t.Error(got)
	}
	if w, _ = o.st.Waiting(); len(w) != 1 || !w[0].Outside {
		t.Fatalf("%+v", w)
	}
	o.st.Decide(w[0].ID, true)
	if code, got := o.do("GET", "/v1/code/1?wait=5", ""); code != 200 || !strings.Contains(got, `"done"`) {
		t.Error(code, got)
	}
}

func TestProviderToolsMarkAndAsk(t *testing.T) {
	const search = `{"model":"c","max_tokens":9,"tools":[{"type":"web_search_20250305","name":"web_search"}],` + ask + `}`
	r := modelRig(t, func(a *config.Agent) { a.AllowProviderTools = true })
	marked := func() bool { m, _ := r.st.Marked("x"); return m != nil }
	if code, got := r.do("POST", "/model/a/v1/messages", `{"model":"c","max_tokens":9,`+ask+`}`); code != 200 || marked() {
		t.Error("a plain call marked the agent", code, got)
	}
	if code, got := r.do("POST", "/model/a/v1/messages", search); code != 200 || !marked() {
		t.Error(code, got, marked())
	}
	hits := r.hits.Load()
	if code, got := r.do("POST", "/model/a/v1/messages", search); code != 403 || r.hits.Load() != hits {
		t.Error("the provider could turn to new hosts unasked", code, got)
	}
	w, _ := r.st.Waiting()
	if len(w) != 1 {
		t.Fatalf("%+v", w)
	}
	r.st.Decide(w[0].ID, true)
	if code, got := r.do("POST", "/model/a/v1/messages", search); code != 200 {
		t.Error(code, got)
	}

	r = modelRig(t, nil)
	if code, _ := r.do("POST", "/model/r/echo", "x"); code != 200 || !marked() {
		t.Error("a raw provider did not mark the agent", code)
	}
}

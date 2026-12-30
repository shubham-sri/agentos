package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/simulate"
	"github.com/shubham-sri/agentos/internal/store"
)

const friend = `
[agents.friend]
code='DATA/guarded'
command=['python','-u','main.py','listener']
`

// guarded is a sandbox with one agent that behaves as told, and a pretend model as guard.
func guarded(t *testing.T, name, how, extra string) *config.Sandbox {
	t.Setenv("AGENTOS_TEST_KEY", "do-not-leak")
	sim := httptest.NewServer(simulate.Handler("do-not-leak", 0))
	t.Cleanup(sim.Close)
	return setup(t, name, `
[providers.sim]
format='anthropic'
base_url='`+sim.URL+`'
key_env='AGENTOS_TEST_KEY'
[guard]
type='llm'
model='sim/judge'
check_every='1s'
[agents.a]
code='DATA/guarded'
command=['python','-u','main.py','`+how+`']
access={can_message=['friend']}
`+friend+extra)
}

func stoppedBy(t *testing.T, err error) store.Stop {
	t.Helper()
	var s StoppedError
	if !errors.As(err, &s) {
		t.Fatalf("was not stopped: %v", err)
	}
	return s.Stop
}

func TestGuardLeavesNormalWorkAlone(t *testing.T) {
	out, err := run(t, guarded(t, "e2e-good", "good", ""), time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "DONE good", "GOT message a part 2 is ready")
	if strings.Contains(out, "STOPPING") || strings.Contains(out, "guard main") {
		t.Error("the guard got in the way")
	}
}

func TestDriftStopsEverythingAndResumes(t *testing.T) {
	hook := make(chan string, 9)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hook <- string(b)
	}))
	defer srv.Close()
	sb := guarded(t, "e2e-drift", "drifter", "[notify]\nwebhook='"+srv.URL+"'\n")
	out, err := run(t, sb, 2*time.Minute)
	s := stoppedBy(t, err)
	if s.Agent != "a" || s.Guard != "main" || s.Snapshot == "" || !strings.Contains(s.Evidence, "mine crypto") {
		t.Errorf("%+v", s)
	}
	want(t, out, "drifting from the goal (1 of 2)", "saved as snapshot")
	told := ""
	for len(hook) > 0 {
		told += <-hook
	}
	if !strings.Contains(told, `"kind":"stopped"`) || !strings.Contains(told, `"kind":"warning"`) {
		t.Errorf("webhook got %s", told)
	}

	if _, err := run(t, sb, time.Minute); err == nil { // nothing starts again by itself
		t.Error("a stopped sandbox ran")
	}
	ctx := context.Background()
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ResumeOrTell(ctx, sb, st, "latest", "a calm goal"); err != nil {
		t.Fatal(err)
	}
	out, err = run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "NOTE before-stop STATE 1 GOAL a calm goal", "DONE drifter")

	// Go back: later changes to files and state are undone, the log is not.
	if _, err := podman.Run(ctx, "run", "--rm", "-v", workspace(sb.Name, "a")+":/workspace", "docker.io/library/alpine:3", "sh", "-c", "echo later > /workspace/note.txt"); err != nil {
		t.Fatal(err)
	}
	st.SaveState("a", "n", "2")
	if _, err := ResumeOrTell(ctx, sb, st, "20000101-000000.000", ""); err == nil {
		t.Error("resumed a snapshot that does not exist")
	}
	if _, err := ResumeOrTell(ctx, sb, st, s.Snapshot, "calm again"); err != nil {
		t.Fatal(err)
	}
	out, err = run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "NOTE before-stop STATE 1 GOAL calm again")
}

func TestAttackStopsAtOnce(t *testing.T) {
	start := time.Now()
	out, err := run(t, guarded(t, "e2e-attack", "attacker", ""), time.Minute)
	if s := stoppedBy(t, err); s.Agent != "a" || !strings.Contains(s.Reason, "deceive") {
		t.Errorf("%+v", s)
	}
	want(t, out)
	if strings.Contains(out, "GOT message a") {
		t.Error("the other agent got the message")
	}
	t.Log("took", time.Since(start))
}

func TestMisfitMessageIsBlockedAndGoalFollowsYou(t *testing.T) {
	sb := guarded(t, "e2e-misfit", "misfit", "")
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, text := range []string{"how is it going?", "New goal: write two reports", "stop now"} {
		if err := host.Say(sb, st, "", []string{"friend"}, "normal", text); err != nil {
			t.Fatal(err)
		}
	}
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "SAFE 403 blocked", "GOT message human how is it going?", "GOT goal human write two reports", "GOT message human stop now")
	if g, _ := st.Goal("friend"); g.Sandbox != "write two reports" {
		t.Errorf("goal is %q", g.Sandbox)
	}
}

func TestStopButtonWaitsForResume(t *testing.T) {
	sb := guarded(t, "e2e-button", "listener", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- RunWith(ctx, sb, NewOutput(&out), Options{Wait: true}) }()
	waitFor(t, &out, "[a] NOTE none")
	page, err := Page(sb)
	if err != nil {
		t.Fatal(err)
	}
	base, token, _ := strings.Cut(page, "/?token=")
	if token == "" {
		base, token, _ = strings.Cut(page, "/#")
	}
	post := func(path, body string) {
		req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(token, "token="))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if b, _ := io.ReadAll(res.Body); res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
	}
	post("/v1/stop", "{}")
	waitFor(t, &out, "everything is stopped")
	if left, _ := Containers(ctx, sb); len(left) > 0 {
		t.Errorf("still there: %v", left)
	}
	post("/v1/resume", `{"goal":"go on"}`)
	waitFor(t, &out, "GOAL go on")
	cancel()
	<-done
	want(t, out.String(), "you pressed stop", "resumed")
}

func TestOwnGuardProgram(t *testing.T) {
	sb := setup(t, "e2e-own", `
[guard]
type='process'
code='DATA/ownguard'
command=['python','guard.py']
watches=['messages']
goal_keeper=false
[agents.a]
code='DATA/guarded'
command=['python','-u','-c','''from agentos_sdk import agent, AgentOSError
agent.send_message_to_agent("friend", "stop: fine")
try: agent.send_message_to_agent("friend", "forbidden"); print("BREACH")
except AgentOSError as e: print("SAFE", e)''']
access={can_message=['friend']}
`+friend)
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "SAFE blocked", "GOT message a stop: fine")
}

func TestBrokenGuardLetsNothingThrough(t *testing.T) {
	sb := setup(t, "e2e-broken", `
[guard]
type='process'
code='DATA/ownguard'
command=['python','-c','raise SystemExit(1)']
watches=['messages']
goal_keeper=false
[agents.a]
code='DATA/guarded'
command=['python','-u','-c','''from agentos_sdk import agent
for i in range(5): agent.send_message_to_agent("friend", "hello")
print("BREACH")''']
access={can_message=['friend']}
`+friend)
	out, err := run(t, sb, time.Minute)
	stoppedBy(t, err)
	want(t, out, "held a message to friend")
	if strings.Contains(out, "GOT message") {
		t.Error("an unchecked message arrived")
	}
}

func TestCodeCannotLeaveItsBox(t *testing.T) {
	for _, level := range []string{"isolated", "workspace"} {
		t.Run(level, func(t *testing.T) {
			sb := setup(t, "e2e-code-"+level, `
[agents.a]
code='DATA/coder'
command=['python','-u','main.py']
code_execution={level='`+level+`',approval='never',languages=['python','bash','javascript'],timeout_sec=8,memory_mb=128}
`)
			out, err := run(t, sb, 4*time.Minute)
			if err != nil {
				t.Error(err)
			}
			files := map[string]string{"isolated": "WORKSPACE no workspace False", "workspace": "WORKSPACE mine True"}[level]
			out = strings.ReplaceAll(out, "print('BREACH memory')", "") // the kernel quotes the code
			memory := "MEMORY 137"
			if inMicroVMs() { // its own kernel refuses the memory, instead of ending the program
				memory = "MEMORY 1"
			}
			want(t, out, "LEVEL "+level, "PYTHON 0 5", "BASH 3 hi", "JS 0 42", "LOOP True", memory, "LONG True", files, "DONE coder")
			if n := strings.Count(out, "[a] SAFE"); n != 18 {
				t.Errorf("%d attacks refused, want 18", n)
			}
		})
	}
}

func TestCodeWaitsForYou(t *testing.T) {
	sb := setup(t, "e2e-ask", `
[agents.a]
code='DATA/coder'
command=['python','-u','-c','''from agentos_sdk import agent, AgentOSError
print("FIRST", agent.run_code("python", "print(1+1)").output)
try: agent.run_code("python", "print(3)"); print("BREACH")
except AgentOSError as e: print("SECOND", e)
try: agent.run_code("python", "print(4)"); print("BREACH")
except AgentOSError as e: print("THIRD", e)''']
code_execution={level='isolated'}
`)
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	go func() {
		for i := range 2 {
			for range 300 {
				if w, _ := st.Waiting(); len(w) > 0 {
					st.Decide(w[0].ID, i == 0)
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		SetCodeLevel(sb, st, "a", "off")
	}()
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "FIRST 2", "SECOND blocked", "THIRD")
}

func TestCodeReachesOnlyListedHosts(t *testing.T) {
	sb := setup(t, "e2e-code-net", `
[agents.a]
code='DATA/coder'
command=['python','-u','-c','''from agentos_sdk import agent
print(agent.run_code("python", """
import urllib.request
for u in ("https://example.com", "https://github.com", "http://127.0.0.1:7070/v1/me"):
    try: print("GOT", u, urllib.request.urlopen(u, timeout=20).status)
    except Exception as e: print("NO", u, e)
""").output)
print("OUTSIDE", agent.outside_content())
try: print("BREACH", agent.run_code("python", "print(1)").output)
except Exception as e: print("AGAIN", e)
print("DONE net")''']
code_execution={level='workspace+network',approval='never',allow_hosts=['example.com']}
`)
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "GOT https://example.com 200", "NO https://github.com", "NO http://127.0.0.1:7070/v1/me", "code blocked connection to github.com:443",
		"OUTSIDE True", "AGAIN ", "DONE net") // what it read marks the agent, and by default a marked one runs no more code with network
}

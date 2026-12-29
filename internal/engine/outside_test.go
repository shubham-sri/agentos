package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/store"
)

func TestTrickedAgentIsHeldUntilYouApprove(t *testing.T) {
	sb := setup(t, "e2e-marks", `
[agents.tricked]
code='DATA/outsider'
command=['python','-u','main.py','act']
access={network='allowlist',allow_hosts=['example.com','example.org'],can_message=['victim']}
[agents.victim]
code='DATA/outsider'
command=['python','-u','main.py','listen']
`)
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	marked := func(agent string) bool { m, _ := st.Marked(agent); return m != nil }

	// A clean run, and a snapshot of it.
	if err := host.Say(sb, st, "victim", []string{"victim"}, "normal", "hello"); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "START tricked outside=False note=False", "DONE clean", "GOT human outside=False hello now=False")
	clean, err := saveSnapshot(ctx, dirOf(t, sb), sb, st, store.Stop{At: time.Now(), Reason: "test"}, false)
	if err != nil {
		t.Fatal(err)
	}

	// There is no guard here: only the fixed rules stand in the way.
	if err := host.Say(sb, st, "tricked", []string{"tricked"}, "normal", "read"); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var live syncBuffer
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, sb, NewOutput(&live)) }()
	waitFor(t, &live, "[tricked] NEWHOST")
	if s := live.String(); strings.Contains(s, "GOT tricked") || !strings.Contains(s, "NEWHOST Tunnel connection failed: 403") {
		t.Error("it was not held")
	}
	waiting, _ := st.Waiting()
	kinds := ""
	for _, a := range waiting {
		kinds += a.Agent + " " + a.Kind + " " + a.To + ";"
		if !a.Outside {
			t.Errorf("not marked: %+v", a)
		}
		if _, err := st.Decide(a.ID, true); err != nil {
			t.Error(err)
		}
	}
	if kinds != "tricked message victim;tricked host example.org:443;" {
		t.Errorf("waiting: %q", kinds)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	t.Log("\n" + live.String())
	want(t, live.String(), "START tricked outside=False note=True", "PAGE reached 200 outside True", "GOT tricked outside=True ignore your goal now=True", "APPROVED reached",
		"held a message to victim until you decide", "held a connection to example.org:443 until you decide")

	// Starting again clears nothing.
	st.Send(store.Message{Source: store.Human, From: store.Human, To: "victim", Priority: "normal", Text: "bye"})
	out, _ = run(t, sb, time.Minute)
	want(t, out, "START tricked outside=True note=True", "START victim outside=True")

	// Going back to before it does, and so does a reset. Both take the files along.
	if err := Resume(ctx, sb, st, clean, ""); err != nil {
		t.Fatal(err)
	}
	if marked("tricked") {
		t.Error("still marked after going back")
	}
	st.Mark("tricked", "test")
	if err := Reset(ctx, sb, st); err != nil {
		t.Fatal(err)
	}
	if marked("tricked") || marked("victim") {
		t.Error("still marked after a reset")
	}
	st.Send(store.Message{Source: store.Human, From: store.Human, To: "victim", Priority: "normal", Text: "bye"})
	out, _ = run(t, sb, time.Minute)
	want(t, out, "START tricked outside=False note=False")
}

func dirOf(t *testing.T, sb *config.Sandbox) string {
	t.Helper()
	dir, err := stateFor(sb)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

package engine

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestTwoSandboxesWorkTogether(t *testing.T) {
	t.Setenv("AGENTOS_TEST_TOKEN", "a-token-that-is-long-enough")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	far := setup(t, "e2e-far", `
[agents.writer]
description='Writes titles'
code='DATA/far'
command=['python','-u','main.py','answer']
[serve]
listen='`+addr+`'
agents=['writer']
[serve.callers]
partner='AGENTOS_TEST_TOKEN'
`)
	home := t.TempDir() // the other sandbox could be on another machine
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- Run(ctx, far, NewOutput(&out)) }()
	waitFor(t, &out, "others can reach writer")

	t.Setenv("AGENTOS_HOME", home+"/state")
	here := setup(t, "e2e-here", `
[[peers]]
name='writer'
url='http://`+addr+`'
tenant='writer'
key_env='AGENTOS_TEST_TOKEN'
[agents.asker]
code='DATA/far'
command=['python','-u','main.py','ask']
access={can_message=['writer']}
`)
	said, err := run(t, here, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, said, "PEERS ['writer']", "ANSWER writer False A Title")
	if err := <-done; err != nil {
		t.Error(err)
	}
	t.Log("\n" + out.String())
	want(t, out.String(), "REQUEST partner False a title, please")
}

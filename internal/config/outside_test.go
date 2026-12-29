package config

import (
	"strings"
	"testing"
)

func TestAfterOutsideContent(t *testing.T) {
	for text, want := range map[string]AfterOutside{
		"":                                {"ask", "ask", "block"},
		"after_outside_content='allow'\n": {"allow", "allow", "allow"},
		"after_outside_content={new_hosts='block',code_with_network='ask'}\n": {"block", "ask", "ask"},
		"[agents.a.after_outside_content]\nnew_agents='allow'\n":              {"ask", "allow", "block"},
	} {
		sb, err := load(t, head+text)
		if err != nil || sb.Agents[0].AfterOutside != want {
			t.Errorf("%q: %+v %v", text, sb, err)
		}
	}
	for text, want := range map[string]string{
		"after_outside_content='maybe'\n":                       `"maybe" is not one of allow, ask, block`,
		"after_outside_content=''\n":                            "is not one of allow, ask, block",
		"after_outside_content={new_host='ask'}\n":              "agents.a.after_outside_content.new_host: unknown setting",
		"after_outside_content={new_hosts=true}\n":              "agents.a.after_outside_content.new_hosts: use allow, ask, block",
		"after_outside_content=1\n":                             "agents.a.after_outside_content: use allow, ask, block, or a table",
		"[agents.a.after_outside_content.new_hosts]\nx='ask'\n": "new_hosts: use allow",
	} {
		if _, err := load(t, head+text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestSharedFolders(t *testing.T) {
	two := head + "code='./data'\n%s[agents.b]\ncommand=['x']\ncode='./data'\n"
	for access, want := range map[string][2]bool{
		"":                                   {false, false},
		"access={mounts=['./data:/d:ro']}\n": {true, false},
		"access={mounts=['./data:/d:rw']}\n": {true, true}, // b's code can be changed by a
		"access={mounts=['.:/d:rw']}\n":      {true, true},
	} {
		sb, err := load(t, strings.Replace(two, "%s", access, 1))
		if err != nil {
			t.Fatal(err)
		}
		for i, a := range sb.Agents {
			if got := sb.SharesFolders(a); (got != "") != want[i] {
				t.Errorf("%q %s: %q", access, a.Name, got)
			}
		}
	}
}

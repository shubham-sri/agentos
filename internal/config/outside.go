package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// AfterOutside is what an agent may still do once it may have read text from outside
// the sandbox. Each is allow, ask or block. No guard or model has a say in it.
type AfterOutside struct {
	NewHosts        string `json:"new_hosts"`
	NewAgents       string `json:"new_agents"`
	CodeWithNetwork string `json:"code_with_network"`
}

var outsideChoices = []string{"allow", "ask", "block"}

type rawOutside struct {
	set map[string]string
	err error // reported by buildOutside, which knows whose setting it is
}

// UnmarshalTOML accepts after_outside_content = "ask" for all three, as well as a table.
func (r *rawOutside) UnmarshalTOML(v any) error {
	r.set = map[string]string{}
	keys := []string{"new_hosts", "new_agents", "code_with_network"}
	switch v := v.(type) {
	case string:
		for _, k := range keys {
			r.set[k] = v
		}
	case map[string]any:
		for k, x := range v {
			s, ok := x.(string)
			if !slices.Contains(keys, k) {
				r.err = fmt.Errorf(".%s: unknown setting; use %s", k, strings.Join(keys, ", "))
			} else if !ok {
				r.err = fmt.Errorf(".%s: use %s", k, strings.Join(outsideChoices, ", "))
			}
			r.set[k] = s
		}
	default:
		r.err = errors.New(": use " + strings.Join(outsideChoices, ", ") + ", or a table")
	}
	return nil
}

func buildOutside(r rawOutside, where string) (AfterOutside, error) {
	o := AfterOutside{NewHosts: "ask", NewAgents: "ask", CodeWithNetwork: "block"}
	if r.err != nil {
		return o, fmt.Errorf("%s%w", where, r.err)
	}
	for k, to := range map[string]*string{"new_hosts": &o.NewHosts, "new_agents": &o.NewAgents, "code_with_network": &o.CodeWithNetwork} {
		v, ok := r.set[k]
		if !ok {
			continue
		}
		if !slices.Contains(outsideChoices, v) {
			return o, fmt.Errorf("%s.%s: %q is not one of %s", where, k, v, strings.Join(outsideChoices, ", "))
		}
		*to = v
	}
	return o, nil
}

// SharesFolders says why an agent may read text from outside as soon as it starts: it
// sees a folder of this machine, or another agent can write to its code. Empty: neither.
func (sb *Sandbox) SharesFolders(a Agent) string {
	if len(a.Access.Mounts) > 0 {
		return "it can read a folder of this machine: " + a.Access.Mounts[0].Target
	}
	for _, other := range sb.Agents {
		for _, m := range other.Access.Mounts {
			if m.Writable && (within(a.Code, m.Source) || within(m.Source, a.Code)) {
				return other.Name + " can write to its code"
			}
		}
	}
	return ""
}

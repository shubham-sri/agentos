package engine

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
)

// Every container of every pod must be locked, whatever the agent's settings say.
func TestPodsAreLocked(t *testing.T) {
	sb := &config.Sandbox{Name: "s", Kubernetes: &config.Kubernetes{Context: "c", Namespace: "n", Registry: "r", StorageGB: 1}}
	a := config.Agent{Name: "a", Command: []string{"sh", "-c", "echo $(HOME)"}, Env: map[string]string{"AGENTOS_URL": "http://evil", "X": "$(Y)"},
		Access: config.Access{CPUs: 0.5, MemoryMB: 256, TmpMB: 64}}
	data, _ := json.Marshal(kubeOf(sb).agentPod(a, "p", "amd64", "img", "pipe", nil))
	var pod struct {
		Spec struct {
			AutomountServiceAccountToken *bool
			HostNetwork, HostPID         bool
			InitContainers, Containers   []struct {
				Name            string
				Env             []struct{ Name, Value string }
				Command         []string
				SecurityContext struct {
					RunAsUser                *int
					AllowPrivilegeEscalation *bool
					ReadOnlyRootFilesystem   bool
					Capabilities             struct{ Drop, Add []string }
				}
			}
			Volumes []map[string]any
		}
	}
	if err := json.Unmarshal(data, &pod); err != nil {
		t.Fatal(err)
	}
	s := pod.Spec
	if s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken || s.HostNetwork || s.HostPID || len(s.InitContainers) != 2 || s.InitContainers[0].Name != "down" {
		t.Errorf("%s", data)
	}
	for _, c := range append(s.InitContainers, s.Containers...) {
		x := c.SecurityContext
		if x.AllowPrivilegeEscalation == nil || *x.AllowPrivilegeEscalation || !x.ReadOnlyRootFilesystem || len(x.Capabilities.Drop) != 1 || x.Capabilities.Drop[0] != "ALL" {
			t.Errorf("%s is not locked: %+v", c.Name, x)
		}
		if (len(x.Capabilities.Add) > 0 || *x.RunAsUser == 0) && c.Name != "down" {
			t.Errorf("%s has more rights than it needs: %+v", c.Name, x)
		}
	}
	for _, e := range s.Containers[0].Env {
		if e.Name == "AGENTOS_URL" && e.Value != "http://127.0.0.1:7070" || e.Name == "X" && e.Value != "$$(Y)" {
			t.Errorf("%+v", e)
		}
	}
	for _, v := range s.Volumes {
		if v["hostPath"] != nil {
			t.Errorf("%v", v)
		}
	}
}

// With a runtime class, every pod gets it, also the ones that only copy files.
func TestPodsUseTheRuntimeClass(t *testing.T) {
	for _, class := range []string{"", "kata"} {
		k := kube{config.Kubernetes{RuntimeClass: class}, "s"}
		for _, p := range []obj{k.agentPod(config.Agent{Name: "a", Command: []string{"x"}}, "p", "amd64", "img", "pipe", nil),
			k.pod("p", "a", "amd64", "pipe", nil, nil, nil)} {
			got, set := p["spec"].(obj)["runtimeClassName"]
			if set != (class != "") || set && got != class {
				t.Errorf("want %q, got %v", class, got)
			}
		}
	}
}

// Needs a throwaway cluster, named on purpose so that no other one is ever used.
func TestKubernetes(t *testing.T) {
	cluster, registry := os.Getenv("AGENTOS_E2E_KUBE"), os.Getenv("AGENTOS_E2E_REGISTRY")
	if cluster == "" {
		t.Skip("set AGENTOS_E2E_KUBE to a context of a throwaway cluster, and AGENTOS_E2E_REGISTRY")
	}
	sb := guarded(t, "e2e-kube", "unused", `
[agents.pod]
code='DATA/kube'
command=['python','-u','main.py']
access={can_message=['friend']}
code_execution={level='isolated',approval='never'}
[kubernetes]
context='`+cluster+`'
namespace='agentos-test'
registry='`+registry+`'
`)
	sb.Agents = sb.Agents[1:] // not the one from guarded
	out, err := run(t, sb, 5*time.Minute)
	s := stoppedBy(t, err)
	if s.Agent != "pod" || s.Snapshot == "" {
		t.Errorf("%+v", s)
	}
	want(t, out, "CODE 42", "GOT message pod hello from the pod", "saved as snapshot", "started on Kubernetes")
	if n := strings.Count(out, "[pod] SAFE"); n != 13 {
		t.Errorf("%d attacks refused, want 13", n)
	}
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetStopped(nil)
	st.SaveState("pod", "n", "2") // undone by going back to the snapshot
	if _, err := ResumeOrTell(t.Context(), sb, st, s.Snapshot, "stay calm"); err != nil {
		t.Fatal(err)
	}
	out, err = run(t, sb, 3*time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "NOTE before-stop STATE 1 GOAL stay calm", "DONE calm")
}

// Needs the same throwaway cluster.
func TestKubernetesNothingRunsOnAfterKill(t *testing.T) {
	cluster, registry := os.Getenv("AGENTOS_E2E_KUBE"), os.Getenv("AGENTOS_E2E_REGISTRY")
	if cluster == "" {
		t.Skip("set AGENTOS_E2E_KUBE to a context of a throwaway cluster, and AGENTOS_E2E_REGISTRY")
	}
	sb := setup(t, "e2e-kube-kill", agentThat("a", "forever", "")+`
[kubernetes]
context='`+cluster+`'
namespace='agentos-test'
registry='`+registry+`'
`)
	var out syncBuffer
	defer func() { t.Log("\n" + out.String()) }()
	cmd := exec.Command(os.Args[0], "-test.run=^TestVictimOfKill$", "-test.v")
	cmd.Env = append(os.Environ(), "AGENTOS_TEST_VICTIM="+filepath.Join(sb.Root, config.FileName))
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitUntil(t, "the agent", 3*time.Minute, func() bool { return strings.Contains(out.String(), "[a] UP") })
	if l, err := savedStates(sb); err != nil || len(l) != 1 || !l[0].Auto || l[0].Files["a"] == "" {
		t.Errorf("no snapshot from before the start: %+v %v", l, err)
	}
	cmd.Process.Kill()
	waitUntil(t, "its pod to go", 10*time.Second, func() bool {
		pods, err := kubeOf(sb).pods(t.Context())
		return err == nil && len(pods) == 0
	})
}

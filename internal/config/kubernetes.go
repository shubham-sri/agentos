package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Kubernetes says where agents run instead of on this machine. Nothing is guessed
// from kubectl's current settings, so a sandbox never lands in the wrong cluster.
type Kubernetes struct {
	Context      string
	Namespace    string
	Registry     string // where images are pushed, and the cluster gets them
	StorageClass string // empty: the cluster's default
	StorageGB    int    // of each agent's workspace
	RuntimeClass string // empty: the cluster's default; one for Kata runs pods in micro-VMs
}

type rawKubernetes struct {
	Context      string `toml:"context"`
	Namespace    string `toml:"namespace"`
	Registry     string `toml:"registry"`
	StorageClass string `toml:"storage_class"`
	StorageGB    *int   `toml:"storage_gb"`
	RuntimeClass string `toml:"runtime_class"`
}

var (
	labelRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	registryRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]+)?(/[a-z0-9][a-z0-9._-]*)*$`)
	classRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)
)

func buildKubernetes(raw rawFile, sb *Sandbox) error {
	r := raw.Kubernetes
	if r == nil {
		return nil
	}
	k := &Kubernetes{r.Context, r.Namespace, strings.TrimRight(r.Registry, "/"), r.StorageClass, 1, r.RuntimeClass}
	switch {
	case k.Context == "" || strings.HasPrefix(k.Context, "-"):
		return fmt.Errorf("kubernetes.context: required; see kubectl config get-contexts")
	case !labelRE.MatchString(k.Namespace):
		return fmt.Errorf("kubernetes.namespace: required: an existing namespace, best one for this only")
	case !registryRE.MatchString(k.Registry):
		return fmt.Errorf("kubernetes.registry: required, such as registry.example.com/team")
	case k.StorageClass != "" && !classRE.MatchString(k.StorageClass):
		return fmt.Errorf("kubernetes.storage_class: invalid")
	case k.RuntimeClass != "" && !classRE.MatchString(k.RuntimeClass):
		return fmt.Errorf("kubernetes.runtime_class: invalid; see kubectl get runtimeclass")
	}
	if r.StorageGB != nil {
		k.StorageGB = *r.StorageGB
	}
	if k.StorageGB < 1 {
		return fmt.Errorf("kubernetes.storage_gb: must be at least 1")
	}
	// These cannot be kept there, so they must not look as if they were.
	for _, a := range sb.Agents {
		x, where := raw.Agents[a.Name].Access, "agents."+a.Name
		switch {
		case len(x.Mounts) > 0:
			return fmt.Errorf("%s.access.mounts: folders of this machine are not available on Kubernetes", where)
		case x.Isolation != "":
			return fmt.Errorf("%s.access.isolation: on Kubernetes set runtime_class under [kubernetes] instead", where)
		case x.PIDs != nil:
			return fmt.Errorf("%s.access.pids: on Kubernetes the node sets this limit (podPidsLimit)", where)
		case x.WorkspaceMB != nil:
			return fmt.Errorf("%s.access.workspace_mb: on Kubernetes set kubernetes.storage_gb, the size of every workspace", where)
		case len(x.EnvFromHost) > 0:
			return fmt.Errorf("%s.access.env_from_host: not available on Kubernetes, where it would be readable in the pod's description", where)
		case !slices.Contains([]string{"off", "isolated"}, a.CodeExecution.Level):
			return fmt.Errorf("%s.code_execution.level: on Kubernetes use off or isolated; code runs on this machine, away from the workspace", where)
		}
	}
	sb.Kubernetes = k
	return nil
}

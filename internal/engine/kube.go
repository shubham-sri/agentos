package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/project"
)

// On Kubernetes an agent is a pod whose network is switched off before it starts. The
// kernel stays on this machine and reaches the pod with kubectl exec, so the pod needs
// no address, and nothing in the cluster can reach the agent or be reached by it.

const kubeLabel, kubeAgent = "agentos.dev/sandbox", "agentos.dev/agent"

type kube struct {
	config.Kubernetes
	sandbox string
}

func kubeOf(sb *config.Sandbox) *kube {
	if sb.Kubernetes == nil {
		return nil
	}
	return &kube{*sb.Kubernetes, sb.Name}
}

func (k *kube) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context=" + k.Context, "--namespace=" + k.Namespace}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // as with podman, Ctrl+C is ours to handle
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (k *kube) run(ctx context.Context, in io.Reader, args ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := k.command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &out, &errb
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("kubectl is not installed")
		}
		return "", fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (k *kube) apply(ctx context.Context, what ...any) error {
	data, err := json.Marshal(obj{"apiVersion": "v1", "kind": "List", "items": what})
	if err != nil {
		return err
	}
	_, err = k.run(ctx, bytes.NewReader(data), "apply", "-f", "-")
	return err
}

type obj = map[string]any

func (k *kube) labels(agent string) obj { return obj{kubeLabel: k.sandbox, kubeAgent: agent} }

func (k *kube) volume(agent string) string { return "agentos-" + k.sandbox + "-" + agent }

func (k *kube) names(ctx context.Context, format string) ([]string, error) {
	out, err := k.run(ctx, nil, "get", "pods", "-l", kubeLabel+"="+k.sandbox, "-o", "jsonpath="+format)
	return strings.Fields(out), err
}

func (k *kube) pods(ctx context.Context) ([]string, error) {
	return k.names(ctx, `{range .items[*]}{.metadata.name}{" "}{end}`)
}

func (k *kube) agents(ctx context.Context) ([]string, error) {
	return k.names(ctx, `{range .items[?(@.status.phase=="Running")]}{.metadata.labels['agentos\.dev/agent']}{" "}{end}`)
}

// kill deletes the sandbox's pods and waits until they are gone. Workspaces stay.
func (k *kube) kill(ctx context.Context) error {
	if _, err := k.run(ctx, nil, "delete", "pods", "-l", kubeLabel+"="+k.sandbox, "--wait=true", "--timeout=50s"); err != nil {
		return err
	}
	left, err := k.pods(ctx)
	if err == nil && len(left) > 0 {
		err = fmt.Errorf("pods of %q are still there: %s", k.sandbox, strings.Join(left, ", "))
	}
	return err
}

// push gives an image to the cluster, under a name that changes with its content.
func (k *kube) push(ctx context.Context, image, name string, out io.Writer) (string, error) {
	id, err := podman.Run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", err
	}
	id = strings.TrimPrefix(id, "sha256:")
	tag := k.Registry + "/" + name + ":" + id[:min(16, len(id))]
	if _, err := podman.Run(ctx, "tag", image, tag); err != nil {
		return "", err
	}
	args := []string{"push", "-q"}
	if host, _, _ := strings.Cut(k.Registry, "/"); strings.HasPrefix(host, "localhost:") || strings.HasPrefix(host, "127.0.0.1:") {
		args = append(args, "--tls-verify=false")
	}
	if text, err := podman.Run(ctx, append(args, tag)...); err != nil {
		fmt.Fprintln(out, text)
		return "", fmt.Errorf("pushing to %s: %w", k.Registry, err)
	}
	return tag, nil
}

// bake puts the agent's code and the SDK into its image, as this machine's folders
// are not there on a node.
func (k *kube) bake(ctx context.Context, a config.Agent, image, code, sdk string, out io.Writer) (string, error) {
	dir, err := os.MkdirTemp("", "agentos-bake-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	for name, from := range map[string]string{"code": code, "sdk": sdk} {
		if err := os.CopyFS(filepath.Join(dir, name), os.DirFS(from)); err != nil {
			return "", err
		}
	}
	file := "FROM " + image + "\nCOPY --chown=0:0 code /agent\nCOPY --chown=0:0 sdk /opt/agentos\n"
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(file), 0o644); err != nil {
		return "", err
	}
	tag := "localhost/agentos/" + k.sandbox + "-" + a.Name + ":kubernetes"
	if _, err := podman.Run(ctx, "build", "--pull=never", "-t", tag, dir); err != nil {
		return "", err
	}
	return k.push(ctx, tag, "agentos-"+k.sandbox+"-"+a.Name, out)
}

// locked is the security of every container in a pod.
func locked(user int, caps ...string) obj {
	c := obj{"drop": []string{"ALL"}}
	if len(caps) > 0 {
		c["add"] = caps
	}
	return obj{"runAsUser": user, "runAsGroup": user, "runAsNonRoot": user != 0, "allowPrivilegeEscalation": false, "privileged": false,
		"readOnlyRootFilesystem": true, "capabilities": c, "seccompProfile": obj{"type": "RuntimeDefault"}}
}

// pod is the part of a pod that does not depend on what runs in it.
func (k *kube) pod(name, agent, arch, pipeImage string, pipeMounts []obj, containers []obj, volumes []obj) obj {
	small := obj{"limits": obj{"cpu": "200m", "memory": "64Mi"}, "requests": obj{"cpu": "10m", "memory": "16Mi"}}
	inits := []obj{
		{"name": "down", "image": pipeImage, "command": []string{"/pipe", "down"}, "securityContext": locked(0, "NET_ADMIN"), "resources": small},
	}
	keeper := obj{"name": "pipe", "image": pipeImage, "command": []string{"/pipe", "wait"}, "securityContext": locked(1000), "resources": small, "volumeMounts": pipeMounts}
	if len(containers) > 0 { // the agent starts only once the kernel is connected
		keeper["restartPolicy"] = "Always"
		keeper["startupProbe"] = obj{"exec": obj{"command": []string{"/pipe", "check"}}, "periodSeconds": 1, "failureThreshold": 120, "timeoutSeconds": 5}
		inits = append(inits, keeper)
	} else {
		containers = []obj{keeper}
	}
	spec := obj{"restartPolicy": "Never", "terminationGracePeriodSeconds": 0, "automountServiceAccountToken": false, "enableServiceLinks": false,
		"hostNetwork": false, "hostPID": false, "hostIPC": false, "shareProcessNamespace": false,
		"dnsPolicy": "None", "dnsConfig": obj{"nameservers": []string{"127.0.0.1"}},
		"nodeSelector":    obj{"kubernetes.io/arch": arch, "kubernetes.io/os": "linux"},
		"securityContext": obj{"fsGroup": 1000, "fsGroupChangePolicy": "OnRootMismatch"},
		"initContainers":  inits, "containers": containers, "volumes": volumes}
	if k.RuntimeClass != "" { // the cluster refuses the pod if there is no such class
		spec["runtimeClassName"] = k.RuntimeClass
	}
	return obj{"apiVersion": "v1", "kind": "Pod", "metadata": obj{"name": name, "labels": k.labels(agent)}, "spec": spec}
}

func (k *kube) workspaceVolume(agent string) obj {
	return obj{"name": "workspace", "persistentVolumeClaim": obj{"claimName": k.volume(agent)}}
}

// claims are the workspaces, and a second lock on the network: a rule that lets
// nothing in or out of these pods, in clusters that enforce such rules.
func (k *kube) claims(agents []config.Agent) (out []any) {
	out = append(out, obj{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": obj{"name": "agentos-" + k.sandbox, "labels": obj{kubeLabel: k.sandbox}},
		"spec": obj{"podSelector": obj{"matchLabels": obj{kubeLabel: k.sandbox}}, "policyTypes": []string{"Ingress", "Egress"}}})
	for _, a := range agents {
		spec := obj{"accessModes": []string{"ReadWriteOnce"}, "resources": obj{"requests": obj{"storage": strconv.Itoa(k.StorageGB) + "Gi"}}}
		if k.StorageClass != "" {
			spec["storageClassName"] = k.StorageClass
		}
		out = append(out, obj{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": obj{"name": k.volume(a.Name), "labels": k.labels(a.Name)}, "spec": spec})
	}
	return out
}

func (k *kube) agentPod(a config.Agent, name, arch, image, pipeImage string, models map[string]string) obj {
	env := []obj{}
	for key, v := range agentEnv(a, models) {
		env = append(env, obj{"name": key, "value": strings.ReplaceAll(v, "$(", "$$(")}) // Kubernetes would fill these in
	}
	command := make([]string, len(a.Command))
	for i, c := range a.Command {
		command[i] = strings.ReplaceAll(c, "$(", "$$(")
	}
	x := a.Access
	limits := obj{"cpu": strconv.Itoa(max(1, int(x.CPUs*1000))) + "m", "memory": strconv.Itoa(x.MemoryMB) + "Mi"}
	files := []obj{{"name": "workspace", "mountPath": "/workspace"}}
	agent := obj{"name": "agent", "image": image, "command": command, "workingDir": "/agent", "env": env, "securityContext": locked(1000),
		"resources":    obj{"limits": limits, "requests": obj{"cpu": "10m", "memory": limits["memory"]}},
		"volumeMounts": append(slices.Clone(files), obj{"name": "tmp", "mountPath": "/tmp"})}
	return k.pod(name, a.Name, arch, pipeImage, nil, []obj{agent},
		[]obj{k.workspaceVolume(a.Name), {"name": "tmp", "emptyDir": obj{"medium": "Memory", "sizeLimit": strconv.Itoa(x.TmpMB) + "Mi"}}})
}

// podState is the part of a pod's status that matters here.
type podState struct {
	Status struct {
		Phase      string
		Reason     string
		Conditions []struct{ Type, Status, Reason, Message string }
		Init       []containerState `json:"initContainerStatuses"`
		Containers []containerState `json:"containerStatuses"`
	}
}

type containerState struct {
	Name  string
	State struct {
		Waiting    *struct{ Reason, Message string }
		Running    *struct{}
		Terminated *struct {
			ExitCode int `json:"exitCode"`
			Reason   string
		}
	}
}

func (p podState) container(name string) containerState {
	for _, c := range append(p.Status.Init, p.Status.Containers...) {
		if c.Name == name {
			return c
		}
	}
	return containerState{}
}

// trouble says why a pod will not start by itself.
func (p podState) trouble() error {
	for _, c := range append(p.Status.Init, p.Status.Containers...) {
		if w := c.State.Waiting; w != nil && slices.Contains([]string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError", "CrashLoopBackOff"}, w.Reason) {
			return fmt.Errorf("%s: %s %s", c.Name, w.Reason, w.Message)
		}
		if t := c.State.Terminated; t != nil && c.Name == "down" && t.ExitCode != 0 {
			return errors.New("its network could not be switched off, so it was not started; the namespace must allow NET_ADMIN for the first container")
		}
	}
	if p.Status.Phase == "Failed" {
		return errors.New("the pod failed: " + p.Status.Reason)
	}
	return nil
}

var errGone = errors.New("its pod was deleted")

func (k *kube) state(ctx context.Context, name string) (p podState, err error) {
	out, err := k.run(ctx, nil, "get", "pod", name, "--ignore-not-found", "-o", "json")
	if err == nil && out == "" {
		return p, errGone
	}
	if err == nil {
		err = json.Unmarshal([]byte(out), &p)
	}
	return p, err
}

// until polls a pod until ready says so.
func (k *kube) until(ctx context.Context, name string, limit time.Duration, ready func(podState) bool) (podState, error) {
	end := time.Now().Add(limit)
	for {
		p, err := k.state(ctx, name)
		switch {
		case err != nil:
			return p, err
		case ready(p):
			return p, nil
		case p.trouble() != nil:
			return p, p.trouble()
		case time.Now().After(end):
			why := "it did not start in time"
			for _, c := range p.Status.Conditions {
				if c.Status == "False" && c.Message != "" {
					why += ": " + c.Message
				}
			}
			return p, errors.New(why)
		}
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return p, ctx.Err()
		}
	}
}

func up(container string) func(podState) bool {
	return func(p podState) bool { return p.container(container).State.Running != nil }
}

func (k *kube) remove(name string) {
	clean, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	k.run(clean, nil, "delete", "pod", name, "--ignore-not-found", "--wait=true", "--timeout=50s")
}

// runPod runs an agent's pod from start to end and returns its exit code.
func (r *runner) runPod(ctx context.Context, a config.Agent, name string, api, proxy http.Handler) (code int, err error) {
	k := r.kube
	name = strings.ReplaceAll(name, ".", "-")
	if err := k.apply(ctx, k.agentPod(a, name, r.arch, r.images[a.Name], r.pipeImage, r.envs[a.Name])); err != nil {
		return 0, err
	}
	defer k.remove(name)
	if _, err := k.until(ctx, name, 5*time.Minute, up("pipe")); err != nil {
		return 0, err
	}
	conn, shut, err := r.connectPipe(ctx, k.command(context.Background(), "exec", "-i", name, "-c", "pipe", "--", "/pipe"), api, proxy)
	if err != nil {
		return 0, err
	}
	defer shut()
	ended := func(p podState) bool { return p.container("agent").State.Terminated != nil }
	live, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // without its kernel, an agent must not go on
		select {
		case <-conn.Done():
			// Kubernetes also ends the pipe once the agent is finished, so look first.
			if _, err := k.until(live, name, 5*time.Second, ended); err != nil {
				cancel()
			}
		case <-live.Done():
		}
	}()
	defer context.AfterFunc(live, func() { k.remove(name) })()
	p, err := k.until(live, name, 5*time.Minute, func(p podState) bool { return up("agent")(p) || ended(p) })
	if err != nil {
		return 0, err
	}
	r.event(a.Name, "kernel", "started on Kubernetes (network: "+a.Access.Network+")")
	for tail := "-1"; ; tail = "0" {
		pr, pw, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		logs := k.command(live, "logs", "-f", "--tail="+tail, name, "-c", "agent")
		logs.Stdout = pw
		err = logs.Start()
		pw.Close()
		if err == nil {
			copyLines(pr, func(s string) {
				r.out.Line(a.Name, s)
				r.save(a.Name, "output", s)
			})
			logs.Wait()
		}
		pr.Close()
		if p, err = k.state(live, name); err != nil {
			return 0, err
		}
		if ended(p) {
			break
		}
		select { // the connection for the log broke, or the end is not reported yet
		case <-time.After(500 * time.Millisecond):
		case <-live.Done():
			return 0, errors.New("stopped because the connection to its pod broke")
		}
	}
	t := p.container("agent").State.Terminated
	if t.Reason == "OOMKilled" {
		return 137, nil
	}
	return t.ExitCode, nil
}

// files runs /pipe pack or unpack on a workspace, in a pod made for that.
func (k *kube) files(ctx context.Context, agent, arch, pipeImage, what string, in io.Reader, out io.Writer) error {
	name := "agentos-" + k.sandbox + "-" + agent + "-files"
	k.remove(name)
	mount := []obj{{"name": "workspace", "mountPath": "/workspace"}}
	if err := k.apply(ctx, k.pod(name, "", arch, pipeImage, mount, nil, []obj{k.workspaceVolume(agent)})); err != nil {
		return err
	}
	defer k.remove(name)
	if _, err := k.until(ctx, name, 2*time.Minute, up("pipe")); err != nil {
		return err
	}
	var errb bytes.Buffer
	cmd := k.command(ctx, "exec", "-i", name, "-c", "pipe", "--", "/pipe", what)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// pipeForKube is the pipe image as the cluster gets it, and the processor it is for.
func (k *kube) pipeForKube(ctx context.Context, out io.Writer) (image, arch string, err error) {
	local, err := ensurePipeImage(ctx)
	if err != nil {
		return "", "", err
	}
	if arch, err = podman.Run(ctx, "info", "--format", "{{.Host.Arch}}"); err != nil {
		return "", "", err
	}
	image, err = k.push(ctx, local, "agentos-pipe", out)
	return image, arch, err
}

func (k *kube) export(ctx context.Context, agent, file string) error {
	image, arch, err := k.pipeForKube(ctx, io.Discard)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(k.files(ctx, agent, arch, image, "pack", nil, f), f.Close())
}

func (k *kube) restore(ctx context.Context, agent, file string) error {
	image, arch, err := k.pipeForKube(ctx, io.Discard)
	if err != nil {
		return err
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return k.files(ctx, agent, arch, image, "unpack", f, io.Discard)
}

// prepareKube checks the cluster and puts there what agents need.
func (r *runner) prepareKube(ctx context.Context) (err error) {
	k := r.kube
	if _, err := k.run(ctx, nil, "get", "namespace", k.Namespace, "-o", "name"); err != nil {
		return fmt.Errorf("the namespace %s in %s: %w", k.Namespace, k.Context, err)
	}
	r.out.Line("kernel", fmt.Sprintf("agents run in namespace %s of %s", k.Namespace, k.Context))
	if r.pipeImage, r.arch, err = k.pipeForKube(ctx, r.out); err != nil {
		return err
	}
	for _, a := range r.sb.Agents {
		copied := filepath.Join(r.codeDir, "bake-"+a.Name)
		if err := project.CopyCode(a.Code, copied); err != nil {
			return err
		}
		if r.images[a.Name], err = k.bake(ctx, a, r.images[a.Name], copied, r.sdk, r.out); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
	}
	return k.apply(ctx, k.claims(r.sb.Agents)...)
}

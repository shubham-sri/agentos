package engine

import (
	"io"
	"os/exec"
	"syscall"
)

// If this process is killed, nobody is left to stop its containers. So a small shell
// waits beside it, on the machine and out of reach of any agent. It reads from a pipe
// that only this process holds: the end of it, and nothing else, means this process is
// gone. No clock is involved, so a laptop that slept is not mistaken for one.
//
// It ends only containers whose names carry this run's id, so it cannot harm a new run.
// It keeps looking for a while, because one may have been about to start.
const watchScript = `
trap '' HUP INT TERM
read -r word && [ "$word" = done ] && exit 0
run=$1 sandbox=$2 context=$3 namespace=$4
list() { podman ps -q --filter "name=[.]$run-" --filter status=running --filter status=paused "$@"; }
n=0 clear=0
while [ $n -lt 300 ] && [ $clear -lt 15 ]; do
  n=$((n+1)) clear=$((clear+1))
  # Agents first: Podman cannot remove a pipe that an agent still depends on.
  ids=$(list --filter label=` + agentLabel + `) && { [ -n "$ids" ] || ids=$(list); } || clear=0
  if [ -n "$ids" ]; then
    clear=0
    podman kill $ids
  fi
  if [ -n "$context" ]; then
    pods=$(kubectl "--context=$context" "--namespace=$namespace" get pods -l "` + kubeLabel + `=$sandbox" -o name) || clear=0
    pods=$(printf '%s\n' "$pods" | grep -e "-$run-")
    if [ -n "$pods" ]; then
      clear=0
      kubectl "--context=$context" "--namespace=$namespace" delete --wait=false $pods
    fi
  fi
  sleep 1
done
`

// watch starts the watchdog. The function it returns sends it away, once every
// container is known to be gone; without that call it does its work.
func watch(run, sandbox string, k *kube) (dismiss func(), err error) {
	in, wait, err := watchPipe(run, sandbox, k)
	return func() {
		io.WriteString(in, "done\n")
		in.Close()
		wait()
	}, err
}

func watchPipe(run, sandbox string, k *kube) (in io.WriteCloser, wait func() error, err error) {
	where := []string{"", ""}
	if k != nil {
		where = []string{k.Context, k.Namespace}
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", watchScript, "agentos-watchdog", run, sandbox}, where...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // closing the terminal must not end it
	if in, err = cmd.StdinPipe(); err != nil {
		return nil, nil, err
	}
	return in, cmd.Wait, cmd.Start()
}

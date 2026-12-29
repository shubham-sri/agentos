#!/bin/sh
# A throwaway Kubernetes cluster with its own registry, for the test in CI:
#   scripts/kind.sh && AGENTOS_E2E=1 AGENTOS_E2E_KUBE=kind-agentos \
#     AGENTOS_E2E_REGISTRY=localhost:5001 go test -run TestKubernetes ./internal/engine/
set -eu
docker run -d --name agentos-registry -p 127.0.0.1:5001:5000 docker.io/library/registry:3
kind create cluster --name agentos --wait 120s --config - <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".registry]
      config_path = "/etc/containerd/certs.d"
YAML
# localhost:5001 means the registry inside the cluster too.
docker network connect kind agentos-registry
for node in $(kind get nodes --name agentos); do
  docker exec "$node" mkdir -p /etc/containerd/certs.d/localhost:5001
  echo '[host."http://agentos-registry:5000"]' |
    docker exec -i "$node" cp /dev/stdin /etc/containerd/certs.d/localhost:5001/hosts.toml
done
kubectl --context kind-agentos create namespace agentos-test
kubectl --context kind-agentos label namespace agentos-test pod-security.kubernetes.io/enforce=privileged

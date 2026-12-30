.PHONY: build pipes test e2e e2e-microvm measure examples release
PIPE = CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w"

build: pipes
	go build -trimpath -o bin/agentos ./cmd/agentos

# The small program inside each pipe container, built into agentos itself.
pipes:
	@mkdir -p bin internal/engine/pipebin
	GOARCH=arm64 $(PIPE) -o internal/engine/pipebin/pipe-arm64 ./cmd/pipe
	GOARCH=amd64 $(PIPE) -o internal/engine/pipebin/pipe-amd64 ./cmd/pipe

test: build
	go vet ./... && go test -race ./...

# Real containers; needs a running Podman.
e2e: build
	AGENTOS_E2E=1 go test -count=1 -v ./internal/engine/

# The same with every agent and all generated code in micro-VMs; needs libkrun.
e2e-microvm: build
	AGENTOS_E2E=1 AGENTOS_E2E_ISOLATION=microvm go test -count=1 -v -timeout 30m ./internal/engine/

# Start time and memory of containers and micro-VMs; needs libkrun.
measure: build
	AGENTOS_MEASURE=1 go test -count=1 -v -run TestMeasureIsolation ./internal/engine/

# Breakout benchmark: every escape, refused by AgentOS and working in a weak container.
bench: build
	AGENTOS_E2E=1 go test -count=1 -v -run TestBreakoutBenchmark ./internal/engine/

# Indirect-prompt-injection benchmark: the outside-content rules and a guard vs. exfiltration.
bench-injection: build
	AGENTOS_E2E=1 go test -count=1 -v -run TestInjectionBenchmark ./internal/engine/

# Every example framework against a pretend provider. Downloads about 3 GB the first time.
examples: build
	AGENTOS_E2E=1 AGENTOS_EXAMPLES=1 go test -count=1 -v -run TestExamples ./internal/engine/

# Downloads for every system, into dist/: make release VERSION=v0.1.0
release: pipes
	./scripts/release.sh "$(VERSION)"

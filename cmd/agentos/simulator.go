package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/shubham-sri/agentos/internal/simulate"
)

func runSimulator(ctx context.Context, port int) error {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	fmt.Printf(`Pretend model provider on http://%[1]s, key "sim-key". Its answers are canned, not from a model.

Add to sandbox.toml:

  [providers.sim]
  format   = "openai"               # or "anthropic", without /v1 in the address
  base_url = "http://%[1]s/v1"
  key_env  = "SIM_KEY"

Then run the sandbox with: SIM_KEY=sim-key agentos run
`, l.Addr())
	srv := &http.Server{Handler: simulate.Handler("sim-key", 40*time.Millisecond), ReadHeaderTimeout: 10 * time.Second}
	context.AfterFunc(ctx, func() { srv.Close() })
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

// alerter tells you about things that need you, on the desktop and by webhook.
type alerter struct {
	sandbox string
	desktop bool
	webhook string
	out     *Output
	recent  *sync.Map // text to the time it was sent
}

func newAlerter(sb *config.Sandbox, opt Options, out *Output) (alerter, error) {
	a := alerter{sb.Name, opt.Desktop && sb.Notify.Desktop, sb.Notify.Webhook, out, &sync.Map{}}
	if k := sb.Notify.WebhookEnv; k != "" {
		a.webhook = os.Getenv(k)
		if err := config.CheckWebhook(a.webhook); err != nil {
			return a, fmt.Errorf("notify.webhook_env: the variable %s %w", k, err)
		}
	}
	return a, nil
}

// send reports something once a minute at most, so an agent cannot bury you in alerts.
func (a alerter) send(agent, text string) {
	text = agent + ": " + text
	if last, ok := a.recent.Load(text); ok && time.Since(last.(time.Time)) < time.Minute {
		return
	}
	a.recent.Store(text, time.Now())
	a.deliver("needs you", text, map[string]any{"kind": "warning", "agent": agent})
}

func (a alerter) stopped(s store.Stop) {
	a.deliver("was stopped", s.Agent+": "+s.Reason, map[string]any{"kind": "stopped", "agent": s.Agent, "guard": s.Guard,
		"reason": s.Reason, "evidence": s.Evidence, "snapshot": s.Snapshot})
}

func (a alerter) deliver(what, text string, body map[string]any) {
	title := a.sandbox + " " + what
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	var wg sync.WaitGroup
	if a.desktop {
		// The text is passed as an argument, never as part of a script.
		cmd := exec.CommandContext(ctx, "notify-send", "--", title, text)
		if runtime.GOOS == "darwin" {
			cmd = exec.CommandContext(ctx, "osascript", "-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)", "-e", "end run", title, text)
		}
		wg.Go(func() { cmd.Run() }) // a machine without a desktop has nothing to show it on
	}
	if a.webhook != "" {
		body["sandbox"], body["at"], body["text"] = a.sandbox, time.Now().UTC().Format(time.RFC3339), title+": "+text
		data, _ := json.Marshal(body)
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, "POST", a.webhook, bytes.NewReader(data))
			if err == nil {
				req.Header.Set("Content-Type", "application/json")
				var res *http.Response
				if res, err = http.DefaultTransport.RoundTrip(req); err == nil {
					res.Body.Close()
					if res.StatusCode >= 300 {
						err = fmt.Errorf("it answered with %d", res.StatusCode)
					}
				}
			}
			if err != nil { // without the address, which may be secret
				a.out.Line("kernel", "the alert webhook did not work")
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); cancel(); close(done) }()
	if body["kind"] == "stopped" {
		<-done // the process may be about to end
	}
}

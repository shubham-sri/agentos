package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/store"
)

const (
	maxCode     = 256 << 10 // code and files together, so all of it can be checked
	maxOpenRuns = 4
	keepRuns    = 20
)

// MainFile is what the code itself is called, by language.
var MainFile = map[string]string{"python": "main.py", "bash": "main.sh", "javascript": "main.js"}

// CodeRequest is code an agent wants to run, with the files it needs.
type CodeRequest struct {
	Language string            `json:"language"`
	Code     string            `json:"code"`
	Files    map[string]string `json:"files"`
}

// CodeResult is how far it got.
type CodeResult struct {
	ID       int64  `json:"id"`
	Status   string `json:"status"` // waiting (for the human) | running | done | refused | failed
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Output   string `json:"output"`
}

// Code runs an agent's code in throwaway containers, after every check.
type Code struct {
	Ctx    context.Context // runs end with it
	Policy func() config.CodeExecution
	Run    func(ctx context.Context, r CodeRequest, c config.CodeExecution) (CodeResult, error)

	mu   sync.Mutex
	last int64
	runs map[int64]*codeRun
}

type codeRun struct {
	result CodeResult // guarded by Code.mu
	ended  chan struct{}
}

func (r CodeRequest) check(c config.CodeExecution) error {
	switch {
	case c.Level == "off":
		return apiError{403, "running code is switched off for this agent"}
	case !slices.Contains(c.Languages, r.Language):
		return apiError{400, "language must be one of: " + strings.Join(c.Languages, ", ")}
	case strings.TrimSpace(r.Code) == "":
		return apiError{400, "code is empty"}
	case len(r.Files) > 50:
		return apiError{400, "at most 50 files"}
	}
	size := len(r.Code)
	if _, taken := r.Files[MainFile[r.Language]]; taken {
		return apiError{400, MainFile[r.Language] + " is where the code itself goes; name the file differently"}
	}
	for name, text := range r.Files {
		size += len(text)
		if name == "" || len(name) > 200 || path.IsAbs(name) || path.Clean(name) != name || name == "." || name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00\n") {
			return apiError{400, fmt.Sprintf("bad file name %q; use a plain relative path", clip(name, 40))}
		}
	}
	if size > maxCode {
		return apiError{http.StatusRequestEntityTooLarge, "code and files together are limited to 256 KB"}
	}
	return nil
}

// whole is everything the code consists of, for a guard or the human to read.
func (r CodeRequest) whole() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s code:\n%s\n", r.Language, r.Code)
	names := make([]string, 0, len(r.Files))
	for n := range r.Files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(&b, "\nfile %s:\n%s\n", n, r.Files[n])
	}
	return b.String()
}

func (a *api) runCode(w http.ResponseWriter, r *http.Request) error {
	if a.x.Code == nil {
		return apiError{403, "running code is switched off for this agent"}
	}
	var in CodeRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return apiError{400, `send JSON with "language", "code" and optionally "files": ` + err.Error()}
	}
	policy := a.x.Code.Policy()
	if err := in.check(policy); err != nil {
		return err
	}
	rule, err := a.x.Rules.code(policy.Level)
	if err != nil {
		return err
	}
	if rule == "block" {
		a.log("code", "refused code with network access, as it may have read text from outside")
		return blockedByRule("code with network access")
	}
	run, err := a.x.Code.open()
	if err != nil {
		return err
	}
	d := a.x.Guard.Check(guard.Event{Kind: "code", Agent: a.agent.Name, Content: in.whole()})
	hold := d.Action == "ask" || (policy.Approval == "always" && d.Allowed())
	if hold && policy.Approval == "never" || !hold && !d.Allowed() {
		a.x.Code.end(run, CodeResult{Status: "refused"})
		return errBlocked
	}
	if rule == "ask" && d.Allowed() {
		if hold = true; d.Reason == "" {
			d.Reason = "it has network access, and the agent may have read text from outside"
		}
	}
	id := int64(0)
	if hold {
		if id, err = a.store.Hold(store.Approval{Agent: a.agent.Name, Kind: "code", To: in.Language, Text: in.whole(), Guard: d.Guard, Reason: d.Reason}); err != nil {
			a.x.Code.end(run, CodeResult{Status: "refused"})
			return err
		}
		a.x.Code.set(run, "waiting")
		a.log("code", fmt.Sprintf("wants to run %s code; it is waiting for you: agentos approve %d", in.Language, id))
		a.x.held(a.agent.Name, fmt.Sprintf("wants to run %s code. Approve or refuse number %d.", in.Language, id))
	}
	go a.execute(run, in, policy, id)
	return a.codeReply(w, r, run)
}

func (a *api) execute(run *codeRun, in CodeRequest, policy config.CodeExecution, approval int64) {
	c := a.x.Code
	if approval != 0 {
		for {
			changed := a.store.Changed()
			held, err := a.store.Approval(approval)
			if err != nil || held.Status == "refused" || held.Status == "expired" {
				c.end(run, CodeResult{Status: "refused"})
				return
			}
			if held.Status == "approved" {
				break
			}
			select {
			case <-changed:
			case <-c.Ctx.Done():
				c.end(run, CodeResult{Status: "refused"})
				return
			}
		}
		c.set(run, "running")
	}
	// The agent may have been marked while this waited.
	if rule, err := a.x.Rules.code(policy.Level); err != nil || rule == "block" || rule == "ask" && approval == 0 {
		a.log("code", "refused code with network access, as the agent may have read text from outside since it asked")
		c.end(run, CodeResult{Status: "refused"})
		return
	}
	a.log("code", fmt.Sprintf("runs %s code (%s): %s", in.Language, policy.Level, clip(strings.Join(strings.Fields(in.Code), " "), 200)))
	res, err := c.Run(c.Ctx, in, policy)
	if err != nil {
		a.log("code", "could not run code: "+err.Error())
		c.end(run, CodeResult{Status: "failed", Output: "the code could not be started"})
		return
	}
	res.Status = "done"
	how := fmt.Sprintf("code ended with exit code %d", res.ExitCode)
	if res.TimedOut {
		how = fmt.Sprintf("code was stopped after %d seconds", policy.TimeoutSec)
	}
	a.log("code", how+": "+clip(strings.Join(strings.Fields(res.Output), " "), 300))
	c.end(run, res)
}

func (a *api) codeResult(w http.ResponseWriter, r *http.Request) error {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if a.x.Code != nil {
		a.x.Code.mu.Lock()
		run := a.x.Code.runs[id]
		a.x.Code.mu.Unlock()
		if run != nil {
			return a.codeReply(w, r, run)
		}
	}
	return apiError{404, "there is no such run"}
}

// codeReply waits a while for the end, so most callers need to ask only once.
func (a *api) codeReply(w http.ResponseWriter, r *http.Request, run *codeRun) error {
	wait, err := waitTime(r, 25)
	if err != nil {
		return err
	}
	select {
	case <-run.ended:
	case <-time.After(wait):
	case <-r.Context().Done():
	}
	a.x.Code.mu.Lock()
	res := run.result
	a.x.Code.mu.Unlock()
	if res.Status == "refused" {
		return errBlocked
	}
	return reply(w, 200, res)
}

func (c *Code) open() (*codeRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs == nil {
		c.runs = map[int64]*codeRun{}
	}
	open := 0
	for id, r := range c.runs {
		select {
		case <-r.ended:
			if id <= c.last-keepRuns {
				delete(c.runs, id)
			}
		default:
			open++
		}
	}
	if open >= maxOpenRuns {
		return nil, apiError{http.StatusTooManyRequests, fmt.Sprintf("%d runs are still open; wait for one to end", open)}
	}
	c.last++
	r := &codeRun{result: CodeResult{ID: c.last, Status: "running"}, ended: make(chan struct{})}
	c.runs[c.last] = r
	return r, nil
}

func (c *Code) set(r *codeRun, status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.result.Status = status
}

func (c *Code) end(r *codeRun, res CodeResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res.ID = r.result.ID
	r.result = res
	close(r.ended)
}

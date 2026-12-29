package engine

import (
	"context"
	"errors"
	"time"

	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/store"
)

// halt stops everything: freeze, save, then kill. Only the first call in a round counts.
func (r *runner) halt(s store.Stop) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop != nil && r.halted == nil {
		r.stop(s)
	}
}

// freezeAndSave leaves the containers paused; the caller kills them, whether or not
// saving worked.
func (r *runner) freezeAndSave(s *store.Stop) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	r.out.Line("kernel", "STOPPING: "+StoppedError{*s}.Error())
	// Recorded first: even if this process dies now, nothing starts again by itself.
	fail := func(what string, err error) {
		if err != nil {
			r.out.Line("kernel", what+": "+err.Error())
		}
	}
	fail("could not record the stop", r.store.SetStopped(s))
	names, err := running(ctx, r.sb.Name) // an automatic snapshot may have frozen some already
	if r.kube != nil {                    // Kubernetes cannot freeze a pod, so end them now
		err = errors.Join(err, r.kube.kill(ctx))
	}
	if err == nil && len(names) > 0 {
		_, err = podman.Run(ctx, append([]string{"pause"}, names...)...)
	}
	if err != nil { // one may just have ended by itself; those that run are killed next
		r.out.Line("kernel", "could not freeze every container: "+err.Error())
	}
	id, err := saveSnapshot(ctx, r.dir, r.sb, r.store, *s, false)
	s.Saved = true
	if err != nil {
		fail("could not save a snapshot", err)
	} else {
		s.Snapshot = id
		r.out.Line("kernel", "saved as snapshot "+id)
	}
	fail("could not record the stop", r.store.SetStopped(s))
	who := s.Agent
	if who != "" {
		r.save(who, "guard", "stopped everything: "+s.Reason)
	}
	if s.Guard != "" {
		r.alerts.stopped(*s)
	}
}

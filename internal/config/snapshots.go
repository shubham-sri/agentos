package config

import (
	"errors"
	"time"
)

// Snapshots says when states are saved by themselves, so that you can go back to them.
type Snapshots struct {
	Every time.Duration // 0: only at a stop, or before going back
	Keep  int
	MaxMB int // of all automatic ones together, on this machine
}

type rawSnapshots struct {
	Every *string `toml:"every"`
	Keep  *int    `toml:"keep"`
	MaxMB *int    `toml:"max_mb"`
}

func buildSnapshots(r rawSnapshots) (s Snapshots, err error) {
	s = Snapshots{Every: 5 * time.Minute, Keep: 5, MaxMB: 2048}
	if r.Every != nil && *r.Every == "off" {
		if r.Keep != nil || r.MaxMB != nil {
			return s, errors.New(`snapshots: keep and max_mb do nothing with every = "off"`)
		}
		return Snapshots{}, nil
	}
	if r.Every != nil {
		if s.Every, err = time.ParseDuration(*r.Every); err != nil || s.Every < 10*time.Second {
			return s, errors.New(`snapshots.every: use a time of at least 10s, such as "5m", or "off"`)
		}
	}
	if r.Keep != nil {
		s.Keep = *r.Keep
	}
	if r.MaxMB != nil {
		s.MaxMB = *r.MaxMB
	}
	if s.Keep < 1 || s.MaxMB < 1 {
		return s, errors.New(`snapshots: keep and max_mb must be at least 1; use every = "off" for none`)
	}
	return s, nil
}

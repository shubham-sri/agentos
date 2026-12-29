package engine

import (
	"archive/tar"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

func TestFindTakesIDsAndTimes(t *testing.T) {
	now := time.Date(2026, 5, 10, 14, 30, 0, 0, time.Local)
	at := func(ago time.Duration, id string) saved {
		return saved{id: id, about: about{Stop: store.Stop{At: now.Add(-ago)}}}
	}
	list := []saved{at(24*time.Hour, "yesterday"), at(time.Hour, "hour"), at(10*time.Minute, "ten")}
	for what, want := range map[string]string{
		"": "ten", "latest": "ten", "hour": "hour", "10m": "ten", "11m": "hour", "14:00": "hour", "14:20:00": "ten",
		"15:00": "yesterday", "2026-05-10 14:19": "hour", "2026-05-09 14:30": "yesterday",
		"2026-05-01 10:00": "", "nonsense": "", "-5m": "", "30h": "",
	} {
		got, err := find(list, what, now)
		if got.id != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v; want %q", what, got.id, err, want)
		}
	}
}

func TestAutomaticSnapshotsNeverPushOutOthers(t *testing.T) {
	t.Setenv("AGENTOS_HOME", filepath.Join(t.TempDir(), "state"))
	sb := &config.Sandbox{Name: "s", Root: "/x", Snapshots: config.Snapshots{Every: time.Minute, Keep: 3, MaxMB: 5}}
	all, err := snapshotDir(sb)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id string, auto bool, mb int, share string) {
		dir := filepath.Join(all, id)
		os.MkdirAll(dir, 0o700)
		data, _ := json.Marshal(about{Auto: auto, Stop: store.Stop{At: time.Now()}})
		os.WriteFile(filepath.Join(dir, "about.json"), data, 0o600)
		if share != "" {
			os.Link(filepath.Join(all, share, "a.tar"), filepath.Join(dir, "a.tar"))
		} else {
			os.WriteFile(filepath.Join(dir, "a.tar"), make([]byte, mb<<20), 0o600)
		}
	}
	left := func() string {
		t.Helper()
		if err := prune(sb); err != nil {
			t.Fatal(err)
		}
		list, _ := savedStates(sb)
		var ids []string
		for _, s := range list {
			ids = append(ids, s.id)
		}
		return strings.Join(ids, " ")
	}
	// The limit is a little above the files, because about.json counts too.
	add("01", false, 1, "")
	add("02", true, 2, "")
	add("03", true, 0, "02") // shares its file, so it costs nothing
	add("04", true, 2, "")
	if got := left(); got != "01 02 03 04" {
		t.Error(got)
	}
	add("05", true, 0, "04")
	if got := left(); got != "01 03 04 05" { // only three
		t.Error(got)
	}
	add("06", true, 4, "") // too large together with any other
	if got := left(); got != "01 06" {
		t.Error(got)
	}
	add("07", true, 9, "") // the newest always stays
	if got := left(); got != "01 07" {
		t.Error(got)
	}
}

func TestFits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.tar")
	f, _ := os.Create(file)
	w := tar.NewWriter(f)
	w.WriteHeader(&tar.Header{Name: "x", Size: 3 << 20, Mode: 0o600, Typeflag: tar.TypeReg})
	w.Write(make([]byte, 3<<20))
	w.Close()
	f.Close()
	if err := fits(file, 0); err != nil {
		t.Error(err)
	}
	if err := fits(file, 3); err != nil {
		t.Error(err)
	}
	if err := fits(file, 2); err == nil || !strings.Contains(err.Error(), "3 MB") {
		t.Error(err)
	}
	os.Truncate(file, 1<<20)
	if err := fits(file, 0); err == nil {
		t.Error("half a file was accepted")
	}
}

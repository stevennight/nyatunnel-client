package update

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeClient simulates the installed client: Start writes the marker the way a starting core does.
type fakeClient struct {
	t         *testing.T
	dir       string
	installed string // version on disk
	backup    string
	connects  bool // whether a started version reaches the server
	failAt    string
	calls     []string
}

func (f *fakeClient) step(name string, fn func()) error {
	f.calls = append(f.calls, name)
	if f.failAt == name {
		return errors.New(name + " failed")
	}
	if fn != nil {
		fn()
	}
	return nil
}

func (f *fakeClient) job(to string) *Job {
	from := f.installed
	return &Job{
		From: from, To: to, StateDir: f.dir,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		HealthTimeout: 300 * time.Millisecond,
		PollInterval:  10 * time.Millisecond,
		Stop:          func() error { return f.step("stop", nil) },
		Backup:        func() error { return f.step("backup", func() { f.backup = f.installed }) },
		Install:       func() error { return f.step("install", func() { f.installed = to }) },
		Restore:       func() error { return f.step("restore", func() { f.installed = f.backup }) },
		Start: func() error {
			return f.step("start", func() {
				if f.installed == "broken" {
					return // crashes before writing anything
				}
				if err := WriteMarker(f.dir, Marker{Version: f.installed, Started: time.Now(), Connected: f.connects}); err != nil {
					f.t.Fatal(err)
				}
			})
		},
	}
}

func newFake(t *testing.T, connected bool) *fakeClient {
	dir := t.TempDir()
	if err := WriteMarker(dir, Marker{Version: "v0.1.4", Started: time.Now().Add(-time.Hour), Connected: connected}); err != nil {
		t.Fatal(err)
	}
	return &fakeClient{t: t, dir: dir, installed: "0.1.4", connects: true}
}

func TestJobInstallsAndConfirmsTheNewVersion(t *testing.T) {
	f := newFake(t, true)
	res := f.job("0.1.5").Run(context.Background())
	if !res.OK || res.RolledBack || f.installed != "0.1.5" {
		t.Fatalf("result %+v installed %s", res, f.installed)
	}
	if got := strings.Join(f.calls, ","); got != "stop,backup,install,start" {
		t.Fatalf("calls %s", got)
	}
	if r, err := ReadResult(f.dir); err != nil || !r.OK || r.To != "0.1.5" {
		t.Fatalf("recorded %+v %v", r, err)
	}
}

func TestJobRestoresWhenTheInstallerFails(t *testing.T) {
	f := newFake(t, true)
	f.failAt = "install"
	res := f.job("0.1.5").Run(context.Background())
	if res.OK || !res.RolledBack || f.installed != "0.1.4" {
		t.Fatalf("result %+v installed %s", res, f.installed)
	}
	// The old version is started again after the restore.
	if got := strings.Join(f.calls, ","); got != "stop,backup,install,stop,restore,start" {
		t.Fatalf("calls %s", got)
	}
	if !RecentlyFailed(f.dir, "v0.1.5") || RecentlyFailed(f.dir, "0.1.6") {
		t.Fatal("a failed version must be held back for a while, other versions not")
	}
}

func TestJobRestoresWhenTheNewVersionDoesNotStart(t *testing.T) {
	f := newFake(t, true)
	res := f.job("broken").Run(context.Background())
	if res.OK || !res.RolledBack || f.installed != "0.1.4" || !strings.Contains(res.Error, "没有启动") {
		t.Fatalf("result %+v installed %s", res, f.installed)
	}
	if m, _ := ReadMarker(f.dir); m.Version != "0.1.4" {
		t.Fatalf("the old version should be running again, marker %+v", m)
	}
}

func TestJobRequiresAReconnectOnlyWhenTheOldVersionWasOnline(t *testing.T) {
	online := newFake(t, true)
	online.connects = false
	if res := online.job("0.1.5").Run(context.Background()); res.OK || !strings.Contains(res.Error, "没有连上服务器") {
		t.Fatalf("online before, offline after must roll back: %+v", res)
	}

	offline := newFake(t, false)
	offline.connects = false
	if res := offline.job("0.1.5").Run(context.Background()); !res.OK {
		t.Fatalf("an unreachable server must not block the update: %+v", res)
	}
}

func TestJobNeverRestoresAFailedBackup(t *testing.T) {
	f := newFake(t, true)
	f.failAt = "backup"
	res := f.job("0.1.5").Run(context.Background())
	if res.OK || f.installed != "0.1.4" {
		t.Fatalf("result %+v installed %s", res, f.installed)
	}
	if got := strings.Join(f.calls, ","); got != "stop,backup,stop,start" {
		t.Fatalf("calls %s", got)
	}
}

func TestJobStartsTheClientEvenIfTheUpdaterPanics(t *testing.T) {
	f := newFake(t, true)
	j := f.job("0.1.5")
	j.Install = func() error { panic("boom") }
	res := j.Run(context.Background())
	if res.OK || !strings.Contains(res.Error, "boom") {
		t.Fatalf("result %+v", res)
	}
	if f.calls[len(f.calls)-1] != "start" {
		t.Fatalf("calls %v: the client must be started", f.calls)
	}
}

func TestJobAcceptsNewVersionStartedDuringInstall(t *testing.T) {
	f := newFake(t, true)
	j := f.job("0.1.5")
	// Simulate the new app starting right after files are swapped while Install is still doing
	// post-install cleanup (e.g. detaching a DMG), so Start() exits via single-instance lock
	// without rewriting running.json.
	j.Install = func() error {
		return f.step("install", func() {
			f.installed = "0.1.5"
			if err := WriteMarker(f.dir, Marker{Version: "v0.1.5", Started: time.Now(), Connected: true}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(1100 * time.Millisecond)
		})
	}
	j.Start = func() error {
		return f.step("start", nil)
	}
	res := j.Run(context.Background())
	if !res.OK || res.RolledBack {
		t.Fatalf("expected update to succeed when new version started during install, got %+v", res)
	}
}

func TestJobRestoresStateDatabaseOnRollback(t *testing.T) {
	f := newFake(t, true)
	dbPath := filepath.Join(f.dir, "nyatunnel.db")
	if err := os.WriteFile(dbPath, []byte("schema-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := f.job("0.1.5")
	j.Start = func() error {
		return f.step("start", func() {
			if f.installed == "0.1.5" {
				// Simulate new version migrating the DB to schema 2 and then failing to connect.
				_ = os.WriteFile(dbPath, []byte("schema-2"), 0o600)
				_ = os.WriteFile(dbPath+"-wal", []byte("wal-2"), 0o600)
				_ = WriteMarker(f.dir, Marker{Version: "v0.1.5", Started: time.Now(), Connected: false})
				return
			}
			// Restored old version requires schema-1.
			got, err := os.ReadFile(dbPath)
			if err != nil || string(got) != "schema-1" {
				t.Errorf("restored db = %q (%v), want schema-1", got, err)
				return
			}
			_ = WriteMarker(f.dir, Marker{Version: f.installed, Started: time.Now(), Connected: true})
		})
	}
	res := j.Run(context.Background())
	if res.OK || !res.RolledBack {
		t.Fatalf("expected rollback, got %+v", res)
	}
	if got, err := os.ReadFile(dbPath); err != nil || string(got) != "schema-1" {
		t.Fatalf("db after rollback = %q (%v), want schema-1", got, err)
	}
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale WAL to be removed, err = %v", err)
	}
	if _, err := os.Stat(dbPath + ".update-bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected backup file to be cleaned up, err = %v", err)
	}
}

func TestJobHoldsUpdateLockDuringInstallAndClearsBeforeStart(t *testing.T) {
	f := newFake(t, true)
	lockPath := filepath.Join(f.dir, "updating.lock")
	j := f.job("0.1.5")
	j.LockPath = lockPath
	origInstall := j.Install
	j.Install = func() error {
		if _, err := os.Stat(lockPath); err != nil {
			t.Errorf("expected lock file during install: %v", err)
		}
		return origInstall()
	}
	origStart := j.Start
	j.Start = func() error {
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected lock file to be cleared before start, err = %v", err)
		}
		return origStart()
	}
	res := j.Run(context.Background())
	if !res.OK {
		t.Fatalf("expected ok, got %+v", res)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected lock file to be removed after run, err = %v", err)
	}
}

func TestJobWritesProgressStatusOnSuccessAndRollback(t *testing.T) {
	f := newFake(t, true)
	statusPath := filepath.Join(f.dir, "update-status.json")
	j := f.job("v0.1.5")
	j.StatusPath = statusPath
	res := j.Run(context.Background())
	if !res.OK {
		t.Fatalf("expected ok, got %+v", res)
	}
	b, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var st ProgressStatus
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !st.Done || !st.OK || st.Progress != 100 || st.To != "0.1.5" {
		t.Fatalf("unexpected success status: %+v", st)
	}

	f2 := newFake(t, true)
	statusPath2 := filepath.Join(f2.dir, "update-status.json")
	j2 := f2.job("broken")
	j2.StatusPath = statusPath2
	res2 := j2.Run(context.Background())
	if res2.OK || !res2.RolledBack {
		t.Fatalf("expected rollback, got %+v", res2)
	}
	b2, err := os.ReadFile(statusPath2)
	if err != nil {
		t.Fatalf("read status2: %v", err)
	}
	var st2 ProgressStatus
	if err := json.Unmarshal(b2, &st2); err != nil {
		t.Fatalf("unmarshal status2: %v", err)
	}
	if !st2.Done || st2.OK || !strings.Contains(st2.Step, "已恢复到 0.1.4") {
		t.Fatalf("unexpected rollback status: %+v", st2)
	}
}

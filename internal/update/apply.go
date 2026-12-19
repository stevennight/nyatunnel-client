package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ProgressStatus is written to StatusPath (update-status.json) so a detached progress HUD can
// display live update steps while the main app exits and restarts.
type ProgressStatus struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Progress int    `json:"progress"`
	Step     string `json:"step"`
	Done     bool   `json:"done,omitempty"`
	OK       bool   `json:"ok,omitempty"`
}

// WriteStatus atomically writes a progress snapshot to path.
func WriteStatus(path string, s ProgressStatus) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Job installs an update unattended and never leaves the machine without a running client: the
// new version must start (and reconnect, when the old one was connected) within HealthTimeout,
// otherwise the backup is restored and the old version started again. The tunnel is often the
// only way into the machine, so every exit path ends with something running.
type Job struct {
	From, To   string
	StateDir   string // where the core writes running.json and the result is recorded
	LockPath   string // optional lock file held while replacing files so manual relaunches yield
	StatusPath string // optional progress JSON polled by the detached update HUD
	Log        *slog.Logger

	Stop    func() error // stop the running client (the app, or the service)
	Backup  func() error // keep what is needed to restore the current version
	Install func() error // put the new version in place
	Start   func() error // start whatever is installed
	Restore func() error // put the backup back

	HealthTimeout time.Duration // default 2 minutes
	PollInterval  time.Duration // default 2 seconds
}

func (j *Job) report(progress int, step string, done, ok bool) {
	if j.StatusPath == "" {
		return
	}
	_ = WriteStatus(j.StatusPath, ProgressStatus{
		From:     strings.TrimPrefix(strings.TrimSpace(j.From), "v"),
		To:       strings.TrimPrefix(strings.TrimSpace(j.To), "v"),
		Progress: progress,
		Step:     step,
		Done:     done,
		OK:       ok,
	})
}

// Run performs the update and records the outcome in StateDir.
func (j *Job) Run(ctx context.Context) (res Result) {
	if j.HealthTimeout == 0 {
		j.HealthTimeout = 2 * time.Minute
	}
	if j.PollInterval == 0 {
		j.PollInterval = 2 * time.Second
	}
	res = Result{From: j.From, To: j.To}
	defer func() {
		clearUpdateLock(j.LockPath)
		// Whatever happens, leave something running.
		if p := recover(); p != nil {
			j.Log.Error("updater crashed; starting what is installed", "panic", p)
			_ = j.Start()
			res = Result{From: j.From, To: j.To, Error: fmt.Sprintf("更新程序出错：%v", p), At: time.Now()}
			j.report(100, res.Error, true, false)
			_ = WriteResult(j.StateDir, res)
		}
	}()
	// Ask for a reconnect only when the old version was online: an offline server must not make
	// every update look broken.
	needConnected := false
	if m, err := ReadMarker(j.StateDir); err == nil && sameVersion(m.Version, j.From) {
		needConnected = m.Connected
	}
	j.Log.Info("update starting", "from", j.From, "to", j.To, "requireReconnect", needConnected)

	changed, dbBak, err := j.attempt(ctx, needConnected)
	defer removeStateDBBackup(dbBak)
	if err == nil {
		res.OK = true
		j.Log.Info("update finished", "version", j.To)
		j.report(100, fmt.Sprintf("已更新到 %s", strings.TrimPrefix(strings.TrimSpace(j.To), "v")), true, true)
	} else {
		res.Error = err.Error()
		j.Log.Error("update failed, restoring the previous version", "err", err, "filesChanged", changed)
		res.RolledBack = j.rollback(ctx, changed, dbBak)
		if res.RolledBack {
			j.report(100, fmt.Sprintf("更新失败，已恢复到 %s：%s", strings.TrimPrefix(strings.TrimSpace(j.From), "v"), err.Error()), true, false)
		} else {
			j.report(100, fmt.Sprintf("更新失败：%s", err.Error()), true, false)
		}
	}
	res.At = time.Now()
	if werr := WriteResult(j.StateDir, res); werr != nil {
		j.Log.Warn("cannot record the update result", "err", werr)
	}
	return res
}

// attempt installs and checks the new version. changed reports whether installed files may have
// been touched, i.e. whether the backup has to be restored.
func (j *Job) attempt(ctx context.Context, needConnected bool) (changed bool, dbBak string, err error) {
	writeUpdateLock(j.LockPath)
	defer clearUpdateLock(j.LockPath)
	j.report(12, "正在关闭旧版本…", false, true)
	if err := j.Stop(); err != nil {
		j.Log.Warn("stopping the running client", "err", err)
	}
	j.report(25, "正在备份当前版本…", false, true)
	if err := j.Backup(); err != nil {
		return false, "", fmt.Errorf("备份当前版本失败：%w", err)
	}
	dbBak, err = backupStateDB(j.StateDir)
	if err != nil {
		j.Log.Warn("backing up state database before update", "err", err)
	}
	// Record `since` before Install: once Install places the new binary on disk, the new version
	// may already start (for example, launched by the user or OS while DMG cleanup finishes), and
	// a subsequent Start() call may exit via single-instance lock without rewriting running.json.
	since := time.Now()
	j.report(45, "正在安装新版本…", false, true)
	if err := j.Install(); err != nil {
		return true, dbBak, fmt.Errorf("安装新版本失败：%w", err)
	}
	clearUpdateLock(j.LockPath)
	j.report(75, "正在启动新版本…", false, true)
	if err := j.Start(); err != nil {
		return true, dbBak, fmt.Errorf("启动新版本失败：%w", err)
	}
	j.report(85, "正在等待新版本就绪…", false, true)
	return true, dbBak, j.waitHealthy(ctx, j.To, since, needConnected, true)
}

// rollback brings the previous version back (restoring its files when changed) and reports
// whether it is installed again.
func (j *Job) rollback(ctx context.Context, changed bool, dbBak string) bool {
	writeUpdateLock(j.LockPath)
	defer clearUpdateLock(j.LockPath)
	j.report(60, "更新失败，正在恢复旧版本…", false, true)
	if err := j.Stop(); err != nil {
		j.Log.Warn("stopping the new version", "err", err)
	}
	restored := true
	if changed {
		if dbBak != "" {
			if err := restoreStateDB(j.StateDir, dbBak); err != nil {
				j.Log.Error("restoring the state database", "err", err)
			}
		}
		if err := j.Restore(); err != nil {
			restored = false
			j.Log.Error("restoring the previous version", "err", err)
		}
	}
	clearUpdateLock(j.LockPath)
	j.report(85, "正在重新启动旧版本…", false, true)
	since := time.Now()
	if err := j.Start(); err != nil {
		j.Log.Error("starting the previous version", "err", err)
		return restored
	}
	// Only logged: versions before automatic updates do not write running.json.
	if err := j.waitHealthy(ctx, j.From, since, false, false); err != nil {
		j.Log.Warn("previous version did not report back", "err", err)
	} else {
		j.Log.Info("previous version running again", "version", j.From)
	}
	return restored
}

func writeUpdateLock(path string) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o644)
}

func clearUpdateLock(path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
}

// backupStateDB copies nyatunnel.db (and its WAL if present) so a rollback after a schema
// migration leaves the previous client with a database it can still open.
func backupStateDB(stateDir string) (string, error) {
	if stateDir == "" {
		return "", nil
	}
	src := filepath.Join(stateDir, "nyatunnel.db")
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	dst := filepath.Join(stateDir, "nyatunnel.db.update-bak")
	removeStateDBBackup(dst)
	if err := copyFile(src, dst); err != nil {
		return "", err
	}
	if _, err := os.Stat(src + "-wal"); err == nil {
		_ = copyFile(src+"-wal", dst+"-wal")
	}
	return dst, nil
}

func restoreStateDB(stateDir, bak string) error {
	if stateDir == "" || bak == "" {
		return nil
	}
	dst := filepath.Join(stateDir, "nyatunnel.db")
	_ = os.Remove(dst + "-wal")
	_ = os.Remove(dst + "-shm")
	if err := copyFile(bak, dst); err != nil {
		return err
	}
	if _, err := os.Stat(bak + "-wal"); err == nil {
		_ = copyFile(bak+"-wal", dst+"-wal")
	}
	return nil
}

func removeStateDBBackup(bak string) {
	if bak == "" {
		return
	}
	_ = os.Remove(bak)
	_ = os.Remove(bak + "-wal")
}

func (j *Job) waitHealthy(ctx context.Context, version string, since time.Time, needConnected, reportProgress bool) error {
	ctx, cancel := context.WithTimeout(ctx, j.HealthTimeout)
	defer cancel()
	t := time.NewTicker(j.PollInterval)
	defer t.Stop()
	started := false
	for {
		if m, err := ReadMarker(j.StateDir); err == nil && sameVersion(m.Version, version) && !m.Started.Before(since.Add(-time.Second)) {
			if !started {
				started = true
				if reportProgress && needConnected && !m.Connected {
					j.report(92, "新版本已启动，正在重连服务器…", false, true)
				}
			}
			if !needConnected || m.Connected {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			if started {
				return fmt.Errorf("新版本 %s 已启动，但 %s 内没有连上服务器", version, j.HealthTimeout)
			}
			return fmt.Errorf("新版本 %s 在 %s 内没有启动", version, j.HealthTimeout)
		case <-t.C:
		}
	}
}

package ghexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/gitcache"
	"github.com/HMetcalfeW/doorman/internal/transportguard"
)

// testFailsafe only bounds a failing test. It is long because a loaded machine
// can take seconds to start a shell, and a test that gives up before Run has
// detached leaves Close waiting for that child.
const testFailsafe = time.Minute

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 1 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeTimer struct {
	clock    *fakeClock
	deadline time.Time
	ch       chan time.Time
	stopped  bool
	fired    bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	active := !t.stopped && !t.fired
	t.stopped = true
	return active
}

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeTimer
	created chan time.Duration
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:     start,
		created: make(chan time.Duration, 64),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	t := &fakeTimer{
		clock:    c,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	if d <= 0 {
		t.fired = true
		t.ch <- c.now
	} else {
		c.timers = append(c.timers, t)
	}
	c.mu.Unlock()
	select {
	case c.created <- d:
	default:
	}
	return t
}

func (c *fakeClock) WaitForTimer(t *testing.T, want time.Duration) {
	t.Helper()
	deadline := time.After(testFailsafe)
	for {
		select {
		case got := <-c.created:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for timer of duration %v", want)
		}
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var toFire []*fakeTimer
	remaining := c.timers[:0]
	for _, tm := range c.timers {
		if tm.stopped || tm.fired {
			continue
		}
		if !tm.deadline.After(now) {
			tm.fired = true
			toFire = append(toFire, tm)
		} else {
			remaining = append(remaining, tm)
		}
	}
	c.timers = remaining
	c.mu.Unlock()

	for _, tm := range toFire {
		tm.ch <- now
	}
}

func writeFakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	writeExecutable(t, p, "#!/bin/sh\n"+body+"\n")
	return p
}

// writeExecutable writes a file that a test goes on to run. A child forked while
// the file is open for writing inherits the descriptor, and Linux then fails the
// exec with ETXTBSY, so forks are held off until the file is closed.
func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatalf("write executable: %v", err)
	}
}

func waitCondition(t *testing.T, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(testFailsafe)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within deadline: %s", desc)
}

func TestResolveGHBinary(t *testing.T) {
	t.Parallel()

	t.Run("prefers homebrew standard path", func(t *testing.T) {
		t.Parallel()
		stat := func(p string) (os.FileInfo, error) {
			if p == "/opt/homebrew/bin/gh" {
				return fakeFileInfo{name: "gh", mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		}
		got, err := ResolveGHBinary("/usr/bin", stat)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/opt/homebrew/bin/gh" {
			t.Fatalf("got %q, want /opt/homebrew/bin/gh", got)
		}
	})

	t.Run("falls back to usr local and absolute PATH entries only", func(t *testing.T) {
		t.Parallel()
		stat := func(p string) (os.FileInfo, error) {
			switch p {
			case "/opt/homebrew/bin/gh":
				return fakeFileInfo{name: "gh", mode: fs.ModeDir | 0o755}, nil
			case "/usr/local/bin/gh":
				return fakeFileInfo{name: "gh", mode: 0o644}, nil
			case "relative/bin/gh":
				return fakeFileInfo{name: "gh", mode: 0o755}, nil
			case "/custom/bin/gh":
				return fakeFileInfo{name: "gh", mode: 0o755}, nil
			default:
				return nil, os.ErrNotExist
			}
		}
		got, err := ResolveGHBinary("relative/bin::/custom/bin", stat)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/custom/bin/gh" {
			t.Fatalf("got %q, want /custom/bin/gh", got)
		}
	})

	t.Run("rejects relative PATH and returns ErrGHNotFound", func(t *testing.T) {
		t.Parallel()
		stat := func(p string) (os.FileInfo, error) {
			if !filepath.IsAbs(p) {
				t.Errorf("stat called on relative path %q", p)
			}
			return nil, os.ErrNotExist
		}
		_, err := ResolveGHBinary("./bin:../tools:/bad\x00path", stat)
		if !errors.Is(err, ErrGHNotFound) {
			t.Fatalf("got %v, want ErrGHNotFound", err)
		}
	})
}

func TestEnsureSupportDir(t *testing.T) {
	t.Parallel()

	t.Run("creates verified 0700 directory", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		dir, err := EnsureSupportDir(home)
		if err != nil {
			t.Fatalf("EnsureSupportDir failed: %v", err)
		}
		want := filepath.Join(home, "Library", "Application Support", "doorman")
		if dir != want {
			t.Fatalf("got %q, want %q", dir, want)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("Lstat failed: %v", err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("mode = %04o, want 0700", info.Mode().Perm())
		}
		// Calling a second time on an existing verified directory succeeds.
		if _, err := EnsureSupportDir(home); err != nil {
			t.Fatalf("second EnsureSupportDir failed: %v", err)
		}
	})

	t.Run("rejects relative or NUL home directory", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"", "relative/home", "/tmp/bad\x00home"} {
			if _, err := EnsureSupportDir(bad); !errors.Is(err, ErrInsecureSupportDir) {
				t.Errorf("home %q: got %v, want ErrInsecureSupportDir", bad, err)
			}
		}
	})

	t.Run("rejects symlinked support directory", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		parent := filepath.Join(home, "Library", "Application Support")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatalf("mkdir parent: %v", err)
		}
		target := filepath.Join(home, "real-target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(parent, "doorman")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := EnsureSupportDir(home); !errors.Is(err, ErrInsecureSupportDir) {
			t.Fatalf("got %v, want ErrInsecureSupportDir", err)
		}
	})

	t.Run("rejects permissive 0755 support directory", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		dir := filepath.Join(home, "Library", "Application Support", "doorman")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if _, err := EnsureSupportDir(home); !errors.Is(err, ErrInsecureSupportDir) {
			t.Fatalf("got %v, want ErrInsecureSupportDir", err)
		}
	})

	t.Run("rejects regular file at support directory path", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		parent := filepath.Join(home, "Library", "Application Support")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatalf("mkdir parent: %v", err)
		}
		if err := os.WriteFile(filepath.Join(parent, "doorman"), []byte("x"), 0o700); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if _, err := EnsureSupportDir(home); !errors.Is(err, ErrInsecureSupportDir) {
			t.Fatalf("got %v, want ErrInsecureSupportDir", err)
		}
	})
}

func TestBuildEnv(t *testing.T) {
	t.Parallel()

	t.Run("allowlist telemetry-off and trimmed GH_TOKEN", func(t *testing.T) {
		t.Parallel()
		home := "/tmp/doorman-home"
		ambient := map[string]string{
			"GH_CONFIG_DIR":   "/tmp/gh-cfg",
			"XDG_CONFIG_HOME": "/tmp/xdg-cfg",
			"XDG_STATE_HOME":  "/tmp/xdg-state",
			"GH_TOKEN":        "  tok_abc123 \t\n",
			"GITHUB_TOKEN":    "should-not-leak",
			"HTTP_PROXY":      "http://evil.invalid",
			"SECRET_VAR":      "dropped",
		}
		env, hasToken, err := BuildEnv(home, ambient)
		if err != nil {
			t.Fatalf("BuildEnv failed: %v", err)
		}
		if !hasToken {
			t.Fatalf("expected hasToken=true")
		}
		got := AmbientEnvMap(env)
		wantExact := map[string]string{
			"HOME":                            home,
			"PATH":                            fixedPathEnv,
			"GH_PROMPT_DISABLED":              "1",
			"NO_COLOR":                        "1",
			"GH_TELEMETRY":                    "0",
			"GH_NO_UPDATE_NOTIFIER":           "1",
			"GH_NO_EXTENSION_UPDATE_NOTIFIER": "1",
			"GH_CONFIG_DIR":                   "/tmp/gh-cfg",
			"XDG_CONFIG_HOME":                 "/tmp/xdg-cfg",
			"XDG_STATE_HOME":                  "/tmp/xdg-state",
			"GH_TOKEN":                        "tok_abc123",
		}
		if len(got) != len(wantExact) {
			t.Fatalf("env len = %d (%v), want %d", len(got), got, len(wantExact))
		}
		for k, want := range wantExact {
			if got[k] != want {
				t.Errorf("env[%s] = %q, want %q", k, got[k], want)
			}
		}
	})

	t.Run("omits GH_TOKEN when unset or whitespace only", func(t *testing.T) {
		t.Parallel()
		for _, tok := range []string{"", "   ", "\t\r\n"} {
			env, hasToken, err := BuildEnv("/tmp/home", map[string]string{"GH_TOKEN": tok})
			if err != nil {
				t.Fatalf("tok %q: unexpected error: %v", tok, err)
			}
			if hasToken {
				t.Errorf("tok %q: expected hasToken=false", tok)
			}
			got := AmbientEnvMap(env)
			if _, exists := got["GH_TOKEN"]; exists {
				t.Errorf("tok %q: GH_TOKEN must be omitted completely", tok)
			}
		}
	})

	t.Run("rejects relative or NUL path variables and bad HOME", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			home    string
			ambient map[string]string
		}{
			{"relative_home", "relative", nil},
			{"nul_home", "/tmp/a\x00b", nil},
			{"relative_gh_config_dir", "/tmp/home", map[string]string{"GH_CONFIG_DIR": "relative/dir"}},
			{"nul_gh_config_dir", "/tmp/home", map[string]string{"GH_CONFIG_DIR": "/tmp/a\x00b"}},
			{"relative_xdg_config", "/tmp/home", map[string]string{"XDG_CONFIG_HOME": "./cfg"}},
			{"relative_xdg_state", "/tmp/home", map[string]string{"XDG_STATE_HOME": "../state"}},
			{"nul_gh_token", "/tmp/home", map[string]string{"GH_TOKEN": "tok\x00bad"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if _, _, err := BuildEnv(tc.home, tc.ambient); !errors.Is(err, ErrInvalidEnv) {
					t.Fatalf("got %v, want ErrInvalidEnv", err)
				}
			})
		}
	})
}

func TestSupervisorBasicEnvCwdAndExitError(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	script := writeFakeScript(t, binDir, "gh", `
printf 'PWD=%s\n' "$(pwd -P)"
printf 'GH_TELEMETRY=%s\n' "${GH_TELEMETRY:-}"
printf 'GH_NO_UPDATE_NOTIFIER=%s\n' "${GH_NO_UPDATE_NOTIFIER:-}"
printf 'GH_NO_EXTENSION_UPDATE_NOTIFIER=%s\n' "${GH_NO_EXTENSION_UPDATE_NOTIFIER:-}"
printf 'GH_TOKEN_SET=%s\n' "${GH_TOKEN+yes}"
printf 'LEAKED=%s\n' "${LEAKED_SECRET:-}"
if [ "${1:-}" = "fail" ]; then
  printf 'http-body-on-error\n'
  printf 'stderr-detail\n' >&2
  exit 1
fi
`)

	sup := NewSupervisor(Options{
		GHBinary: script,
		HomeDir:  home,
		AmbientEnv: map[string]string{
			"GH_TOKEN":      "   ",
			"LEAKED_SECRET": "must-not-appear",
		},
	})
	t.Cleanup(sup.Close)

	res, err := sup.Run(context.Background(), []string{"ok"})
	if err != nil {
		t.Fatalf("Run ok failed: %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(filepath.Join(home, "Library", "Application Support", "doorman"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	out := string(res.Stdout)
	for _, needle := range []string{
		"PWD=" + wantDir,
		"GH_TELEMETRY=0",
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_NO_EXTENSION_UPDATE_NOTIFIER=1",
		"GH_TOKEN_SET=\n",
		"LEAKED=\n",
	} {
		if !strings.Contains(out, needle) {
			t.Errorf("stdout missing %q:\n%s", needle, out)
		}
	}

	failRes, err := sup.Run(context.Background(), []string{"fail"})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 {
		t.Fatalf("got err %v, want ExitError(1)", err)
	}
	if !strings.Contains(string(failRes.Stdout), "http-body-on-error") {
		t.Errorf("expected stdout preserved on non-zero exit, got %q", string(failRes.Stdout))
	}
	if !strings.Contains(string(failRes.Stderr), "stderr-detail") {
		t.Errorf("expected stderr preserved on non-zero exit, got %q", string(failRes.Stderr))
	}
}

func TestSupervisorOversizeDrainsWithoutSIGPIPE(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "finished")
	// Emit 128 KiB (> 16 KiB test limit) and write a marker file after writing completes
	// to prove the supervisor drained overflow without causing SIGPIPE.
	script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\0' 'a'
status=$?
printf '%%d' "$status" > %q
`, marker))

	sup := NewSupervisor(Options{
		GHBinary:        script,
		HomeDir:         home,
		AmbientEnv:      map[string]string{},
		MaxCaptureBytes: 16 * 1024,
	})
	t.Cleanup(sup.Close)

	res, err := sup.Run(context.Background(), nil)
	if !errors.Is(err, ErrResponseOversize) {
		t.Fatalf("got err %v, want ErrResponseOversize", err)
	}
	if !res.Oversize || len(res.Stdout) != 16*1024 {
		t.Fatalf("oversize=%v len=%d, want true and 16384", res.Oversize, len(res.Stdout))
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("marker file not written (child may have died on SIGPIPE): %v", err)
	}
	if string(raw) != "0" {
		t.Fatalf("child pipeline status = %q, want 0", string(raw))
	}
}

func TestSupervisorDescendantGraceReclaimsDrainSlot(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "desc.pid")
	// Parent prints payload and exits immediately while spawning a background
	// descendant that keeps stdout open.
	script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
printf 'parent-done'
sleep 30 &
echo $! > %q
exit 0
`, pidFile))

	clk := newFakeClock(time.Unix(1700000000, 0))
	sup := NewSupervisor(Options{
		GHBinary:        script,
		HomeDir:         home,
		AmbientEnv:      map[string]string{},
		Clock:           clk,
		CallerTimeout:   30 * time.Second,
		DescendantGrace: 5 * time.Second,
	})
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		sup.Close()
	})

	type runOut struct {
		res Result
		err error
	}
	done := make(chan runOut, 1)
	go func() {
		r, err := sup.Run(context.Background(), nil)
		done <- runOut{r, err}
	}()

	// Wait until the parent exited (activeGHSlots == 0) while the descendant
	// still holds stdout open (activeDrainSlots == 1) and the 5s grace timer is armed.
	clk.WaitForTimer(t, 5*time.Second)
	waitCondition(t, "parent exited while drain slot still held", func() bool {
		st := sup.Stats()
		return st.ActiveGHSlots == 0 && st.ActiveDrainSlots == 1
	})

	// Advance fake clock by 5s -> parent closes read FDs and reclaims drain slot.
	clk.Advance(5 * time.Second)

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("Run returned error: %v", out.err)
		}
		if string(out.res.Stdout) != "parent-done" {
			t.Fatalf("stdout = %q, want parent-done", string(out.res.Stdout))
		}
	case <-time.After(testFailsafe):
		t.Fatal("timed out waiting for Run to finish after descendant grace")
	}

	waitCondition(t, "all slots released", func() bool {
		st := sup.Stats()
		return st.ActiveGHSlots == 0 && st.ActiveDrainSlots == 0
	})
}

func TestSupervisorTokenModeHardTimeoutAndSignalEscalation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	// Trap SIGTERM and block on a FIFO inside the shell process itself (no forked
	// child) so SIGTERM -> 2s -> SIGKILL escalation is deterministic without sleeps.
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	fifoPath := filepath.Join(workDir, "block.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// Open FIFO read-write in test so child open(O_RDONLY) blocks on read instead of
	// blocking before signaling readiness, and close on cleanup.
	fifoKeepOpen, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open fifo: %v", err)
	}
	t.Cleanup(func() { _ = fifoKeepOpen.Close() })

	script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
trap '' TERM
: > %q
while IFS= read -r _ < %q; do :; done
`, readyFile, fifoPath))

	clk := newFakeClock(time.Unix(1700000000, 0))
	var sigMu sync.Mutex
	type sigEvent struct {
		pid  int
		pgid bool
		sig  syscall.Signal
	}
	var signals []sigEvent

	sup := NewSupervisor(Options{
		GHBinary:      script,
		HomeDir:       home,
		AmbientEnv:    map[string]string{"GH_TOKEN": "tok_test"},
		Clock:         clk,
		CallerTimeout: 30 * time.Second,
		KillGrace:     2 * time.Second,
		SignalProcess: func(pid int, pgid bool, sig syscall.Signal) error {
			sigMu.Lock()
			signals = append(signals, sigEvent{pid: pid, pgid: pgid, sig: sig})
			sigMu.Unlock()
			return defaultSignalProcess(pid, pgid, sig)
		},
	})
	t.Cleanup(sup.Close)

	errCh := make(chan error, 1)
	go func() {
		_, err := sup.Run(context.Background(), nil)
		errCh <- err
	}()

	waitCondition(t, "child trapped SIGTERM", func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	})
	clk.WaitForTimer(t, 30*time.Second)

	// Fire 30s caller timeout -> immediate SIGTERM to -pgid and caller gets ErrTimedOut.
	clk.Advance(30 * time.Second)
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrTimedOut) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got err %v, want ErrTimedOut wrapping DeadlineExceeded", err)
		}
	case <-time.After(testFailsafe):
		t.Fatal("timed out waiting for Run to return on caller timeout")
	}

	sigMu.Lock()
	if len(signals) != 1 || !signals[0].pgid || signals[0].sig != syscall.SIGTERM {
		sigMu.Unlock()
		t.Fatalf("signals after 30s = %+v, want [SIGTERM pgid=true]", signals)
	}
	sigMu.Unlock()

	// Wait for 2s kill timer, advance clock -> SIGKILL to -pgid -> process exits and slots free.
	clk.WaitForTimer(t, 2*time.Second)
	clk.Advance(2 * time.Second)

	waitCondition(t, "slots released after SIGKILL", func() bool {
		st := sup.Stats()
		return st.ActiveGHSlots == 0 && st.ActiveDrainSlots == 0
	})

	sigMu.Lock()
	if len(signals) < 2 || !signals[1].pgid || signals[1].sig != syscall.SIGKILL {
		sigMu.Unlock()
		t.Fatalf("signals after 32s = %+v, want SIGKILL pgid=true", signals)
	}
	sigMu.Unlock()

	if err := sup.WaitBackground(context.Background()); err != nil {
		t.Fatalf("WaitBackground: %v", err)
	}
}

func TestSupervisorStoredAuthDetachSlotCapAndOuterReaperCeiling(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	binDir := t.TempDir()
	workDir := t.TempDir()
	fifoPath := filepath.Join(workDir, "stored.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	fifoKeepOpen, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open fifo: %v", err)
	}
	t.Cleanup(func() { _ = fifoKeepOpen.Close() })

	script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
trap '' TERM
while IFS= read -r _ < %q; do :; done
`, fifoPath))

	clk := newFakeClock(time.Unix(1700000000, 0))
	var sigMu sync.Mutex
	var sigs []syscall.Signal

	sup := NewSupervisor(Options{
		GHBinary:           script,
		HomeDir:            home,
		AmbientEnv:         map[string]string{}, // Stored-auth mode (no GH_TOKEN).
		Clock:              clk,
		MaxActiveGH:        2,
		MaxDrainSlots:      4,
		CallerTimeout:      30 * time.Second,
		OuterReaperCeiling: 300 * time.Second,
		KillGrace:          2 * time.Second,
		SignalProcess: func(pid int, pgid bool, sig syscall.Signal) error {
			if pgid {
				t.Errorf("stored-auth mode must not signal process group")
			}
			sigMu.Lock()
			sigs = append(sigs, sig)
			sigMu.Unlock()
			return defaultSignalProcess(pid, pgid, sig)
		},
	})
	t.Cleanup(sup.Close)

	// Launch 2 hung stored-auth gh invocations and detach both at 30s.
	for i := 0; i < 2; i++ {
		errCh := make(chan error, 1)
		go func() {
			_, err := sup.Run(context.Background(), nil)
			errCh <- err
		}()
		clk.WaitForTimer(t, 300*time.Second)
		clk.Advance(30 * time.Second)
		select {
		case err := <-errCh:
			if !errors.Is(err, ErrTimedOut) {
				t.Fatalf("run %d: got %v, want ErrTimedOut", i, err)
			}
		case <-time.After(testFailsafe):
			t.Fatalf("run %d: timed out waiting for detach", i)
		}
	}

	// Zero signals must have been sent at 30s/60s, and both GH slots are occupied.
	sigMu.Lock()
	if len(sigs) != 0 {
		sigMu.Unlock()
		t.Fatalf("stored-auth mode sent premature signals: %v", sigs)
	}
	sigMu.Unlock()

	st := sup.Stats()
	if st.ActiveGHSlots != 2 || len(st.ActivePIDs) != 2 {
		t.Fatalf("stats = %+v, want 2 active GH slots and 2 PIDs", st)
	}

	// 3rd call must immediately fail with ErrSlotsExhausted.
	if _, err := sup.Run(context.Background(), nil); !errors.Is(err, ErrSlotsExhausted) {
		t.Fatalf("3rd call got %v, want ErrSlotsExhausted", err)
	}

	// Advance fake clock past 300s outer reaper ceiling -> SIGTERM, then +2s -> SIGKILL.
	clk.Advance(270 * time.Second)
	waitCondition(t, "SIGTERM sent at outer reaper ceiling", func() bool {
		sigMu.Lock()
		defer sigMu.Unlock()
		return len(sigs) >= 2
	})
	clk.Advance(2 * time.Second)

	waitCondition(t, "all detached children reaped after outer ceiling", func() bool {
		st := sup.Stats()
		return st.ActiveGHSlots == 0 && st.ActiveDrainSlots == 0
	})
}

func TestSupervisorErrorPathsAndContextCancel(t *testing.T) {
	t.Parallel()

	t.Run("ExitError formatting is body-free", func(t *testing.T) {
		t.Parallel()
		e1 := &ExitError{ExitCode: 1}
		if e1.Error() != "gh exited with status 1" {
			t.Errorf("got %q", e1.Error())
		}
		e2 := &ExitError{ExitCode: 2, Stderr: []byte("raw stderr prose must not leak\n")}
		if e2.Error() != "gh exited with status 2" {
			t.Errorf("got %q, want body-free status only", e2.Error())
		}
		if strings.Contains(e2.Error(), "prose") {
			t.Errorf("ExitError.Error leaked stderr: %q", e2.Error())
		}
	})

	t.Run("rejects bad env missing binary and cancelled context", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		supBadEnv := NewSupervisor(Options{
			HomeDir:    home,
			AmbientEnv: map[string]string{"GH_CONFIG_DIR": "relative"},
		})
		if _, err := supBadEnv.Run(context.Background(), nil); !errors.Is(err, ErrInvalidEnv) {
			t.Fatalf("bad env got %v, want ErrInvalidEnv", err)
		}

		supRelBin := NewSupervisor(Options{
			GHBinary:   "./relative-gh",
			HomeDir:    home,
			AmbientEnv: map[string]string{},
		})
		if _, err := supRelBin.Run(context.Background(), nil); !errors.Is(err, ErrGHNotFound) {
			t.Fatalf("relative GHBinary got %v, want ErrGHNotFound", err)
		}

		supNoBin := NewSupervisor(Options{
			GHBinary:   filepath.Join(home, "nonexistent-gh"),
			HomeDir:    home,
			AmbientEnv: map[string]string{},
		})
		if _, err := supNoBin.Run(context.Background(), nil); !errors.Is(err, ErrGHNotFound) {
			t.Fatalf("missing bin got %v, want ErrGHNotFound", err)
		}

		binDir := t.TempDir()
		script := writeFakeScript(t, binDir, "gh", `printf 'ok'`)
		sup := NewSupervisor(Options{
			GHBinary:   script,
			HomeDir:    home,
			SupportDir: filepath.Join(home, "custom-support"),
			AmbientEnv: map[string]string{},
		})
		t.Cleanup(sup.Close)

		// Pre-cancelled context fails cleanly without consuming slots.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := sup.Run(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled ctx got %v, want context.Canceled", err)
		}
		if st := sup.Stats(); st.ActiveGHSlots != 0 || st.ActiveDrainSlots != 0 {
			t.Fatalf("slots leaked after pre-cancel: %+v", st)
		}

		// Explicit SupportDir works and runs cleanly.
		res, err := sup.Run(context.Background(), nil)
		if err != nil || string(res.Stdout) != "ok" {
			t.Fatalf("explicit support dir got (%q, %v)", string(res.Stdout), err)
		}
	})

	t.Run("context cancel mid-run detaches cleanly and Close reaps", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := t.TempDir()
		workDir := t.TempDir()
		ready := filepath.Join(workDir, "ready")
		fifoPath := filepath.Join(workDir, "cancel.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		fifoKeep, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open fifo: %v", err)
		}
		t.Cleanup(func() { _ = fifoKeep.Close() })

		script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
: > %q
while IFS= read -r _ < %q; do :; done
`, ready, fifoPath))

		sup := NewSupervisor(Options{
			GHBinary:   script,
			HomeDir:    home,
			AmbientEnv: map[string]string{},
		})
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := sup.Run(ctx, nil)
			errCh <- err
		}()
		waitCondition(t, "child started", func() bool {
			_, err := os.Stat(ready)
			return err == nil
		})
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}

		// WaitBackground with already-expired context returns DeadlineExceeded.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer shortCancel()
		_ = sup.WaitBackground(shortCtx)

		sup.Close()
		if st := sup.Stats(); st.ActiveGHSlots != 0 || st.ActiveDrainSlots != 0 {
			t.Fatalf("after Close slots = %+v, want 0/0", st)
		}
	})
}

func parseGHVersion(output string) (major, minor, patch int, ok bool) {
	re := regexp.MustCompile(`gh version (\d+)\.(\d+)\.(\d+)`)
	m := re.FindStringSubmatch(output)
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return maj, min, pat, true
}

func TestRealGHUnixSocketTransport(t *testing.T) {
	ghPath, err := ResolveGHBinary(os.Getenv("PATH"), os.Stat)
	if err != nil {
		t.Skip("gh binary not installed; skipping real gh unix socket transport test")
	}

	home := t.TempDir()
	probeSup := NewSupervisor(Options{
		GHBinary:   ghPath,
		HomeDir:    home,
		AmbientEnv: map[string]string{},
	})
	t.Cleanup(probeSup.Close)

	verRes, err := probeSup.Run(context.Background(), []string{"--version"})
	if err != nil {
		t.Fatalf("gh --version failed: %v", err)
	}
	maj, min, _, ok := parseGHVersion(string(verRes.Stdout))
	if !ok || maj < 2 || (maj == 2 && min < 106) {
		t.Skipf("gh version %q is below 2.106.0; skipping real gh transport test", strings.TrimSpace(string(verRes.Stdout)))
	}

	// Create a short Unix socket path under /tmp/dm-XXXXXX/gh.sock for Darwin AF_UNIX 104-byte limit.
	sockDir, err := os.MkdirTemp("/tmp", "dm-*")
	if err != nil {
		t.Fatalf("mkdirtemp /tmp/dm-*: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "gh.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	policyRaw := []byte(`{"schema":"doorman.config.v1","threads":{"outdated_policy":"block"}}`)
	policyOID := gitcache.GitBlobOID(policyRaw)
	policyB64 := base64.StdEncoding.EncodeToString(policyRaw)

	mux := http.NewServeMux()
	mux.HandleFunc("/oversize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"`))
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		for i := 0; i < 70; i++ { // > 4 MiB
			if _, werr := w.Write(chunk); werr != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`"}`))
	})
	mux.HandleFunc("/sanitizer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Return raw ESC (\u001b), literal "^[", and zero-width space (\u200b).
		_, _ = w.Write([]byte("{\"esc\":\"bad\\u001b[31mred\",\"caret\":\"bad^[literal\",\"zwsp\":\"hello\\u200bworld\"}"))
	})
	mux.HandleFunc("/repos/owner/repo/git/blobs/"+policyOID, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha":      policyOID,
			"encoding": "base64",
			"content":  policyB64 + "\n",
		})
	})
	mux.HandleFunc("/repos/owner/repo/compare/1111111111111111111111111111111111111111...2222222222222222222222222222222222222222", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"merge_base_commit": map[string]any{"sha": "4444444444444444444444444444444444444444"},
		})
	})
	mux.HandleFunc("/repos/owner/repo/compare/1111111111111111111111111111111111111111...3333333333333333333333333333333333333333", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":           "You have exceeded a secondary rate limit.",
			"documentation_url": "https://docs.github.com/rest/overview/resources-in-the-rest-api#secondary-rate-limits",
		})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ghConfigDir := filepath.Join(home, "gh-config")
	if err := os.MkdirAll(ghConfigDir, 0o700); err != nil {
		t.Fatalf("mkdir gh config dir: %v", err)
	}
	cfgYAML := fmt.Sprintf("version: 1\nhttp_unix_socket: %s\n", sockPath)
	if err := os.WriteFile(filepath.Join(ghConfigDir, "config.yml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yml: %v", err)
	}

	sup := NewSupervisor(Options{
		GHBinary: ghPath,
		HomeDir:  home,
		AmbientEnv: map[string]string{
			"GH_CONFIG_DIR": ghConfigDir,
			"GH_TOKEN":      "synthetic-test-token",
		},
		MaxCaptureBytes: DefaultMaxCaptureBytes,
		CallerTimeout:   15 * time.Second,
	})
	t.Cleanup(sup.Close)

	t.Run("oversize_response", func(t *testing.T) {
		res, err := sup.Run(context.Background(), []string{
			"api", "--hostname", "github.com", "--include", "oversize",
		})
		if !errors.Is(err, ErrResponseOversize) {
			t.Fatalf("got err %v, want ErrResponseOversize", err)
		}
		if !res.Oversize || len(res.Stdout) != DefaultMaxCaptureBytes {
			t.Fatalf("oversize=%v len=%d", res.Oversize, len(res.Stdout))
		}
	})

	t.Run("asciisanitizer_and_zwsp", func(t *testing.T) {
		res, err := sup.Run(context.Background(), []string{
			"api", "--hostname", "github.com", "sanitizer",
		})
		if err != nil {
			t.Fatalf("gh api sanitizer failed: %v (stderr=%s)", err, string(res.Stderr))
		}
		var payload struct {
			Esc   string `json:"esc"`
			Caret string `json:"caret"`
			ZWSP  string `json:"zwsp"`
		}
		if err := json.Unmarshal(res.Stdout, &payload); err != nil {
			t.Fatalf("unmarshal sanitizer output %q: %v", string(res.Stdout), err)
		}
		// Real gh v2.106.1 rewrites \u001b to "^[" so both esc and caret trigger HasCaretControlAmbiguity.
		if !strings.Contains(payload.Esc, "^[") {
			t.Fatalf("expected real gh asciisanitizer to rewrite ESC to ^[, got %q", payload.Esc)
		}
		if !transportguard.HasCaretControlAmbiguity(payload.Esc) {
			t.Errorf("expected HasCaretControlAmbiguity(esc)=true for %q", payload.Esc)
		}
		if !transportguard.HasCaretControlAmbiguity(payload.Caret) {
			t.Errorf("expected HasCaretControlAmbiguity(caret)=true for %q", payload.Caret)
		}
		// U+200B is preserved across gh transport (not converted to caret control)
		// and stripped exclusively at display sanitization boundaries.
		if !strings.ContainsRune(payload.ZWSP, '\u200b') {
			t.Fatalf("expected U+200B preserved in JSON transport, got %q", payload.ZWSP)
		}
		if transportguard.HasCaretControlAmbiguity(payload.ZWSP) {
			t.Errorf("unexpected caret ambiguity on ZWSP string %q", payload.ZWSP)
		}
		if filtered := externalwire.Filter(payload.ZWSP); filtered != "helloworld" {
			t.Errorf("externalwire.Filter(ZWSP) = %q, want helloworld", filtered)
		}
	})

	t.Run("git_blobs_sha1", func(t *testing.T) {
		res, err := sup.Run(context.Background(), []string{
			"api", "--hostname", "github.com", "-H", "Accept: application/vnd.github+json",
			"repos/owner/repo/git/blobs/" + policyOID,
		})
		if err != nil {
			t.Fatalf("gh api git/blobs failed: %v (stderr=%s)", err, string(res.Stderr))
		}
		var blob struct {
			Encoding string `json:"encoding"`
			Content  string `json:"content"`
		}
		if err := json.Unmarshal(res.Stdout, &blob); err != nil {
			t.Fatalf("unmarshal blob response: %v", err)
		}
		decoded, err := gitcache.DecodeAndVerifyGitBlob(policyOID, blob.Encoding, blob.Content, gitcache.DefaultMaxBlobBytes)
		if err != nil {
			t.Fatalf("DecodeAndVerifyGitBlob failed: %v", err)
		}
		if !bytes.Equal(decoded, policyRaw) {
			t.Fatalf("decoded blob mismatch: got %q, want %q", string(decoded), string(policyRaw))
		}
	})

	t.Run("compare_jq_200_and_403", func(t *testing.T) {
		jqExpr := "{merge_base_sha: .merge_base_commit.sha, message: .message, documentation_url: .documentation_url}"
		res200, err := sup.Run(context.Background(), []string{
			"api", "--include", "--hostname", "github.com",
			"repos/owner/repo/compare/1111111111111111111111111111111111111111...2222222222222222222222222222222222222222?per_page=1",
			"--jq", jqExpr,
		})
		if err != nil {
			t.Fatalf("compare 200 failed: %v (stdout=%q stderr=%q)", err, string(res200.Stdout), string(res200.Stderr))
		}
		if !strings.Contains(string(res200.Stdout), "HTTP/") || !strings.Contains(string(res200.Stdout), "4444444444444444444444444444444444444444") {
			t.Fatalf("unexpected compare 200 stdout: %q", string(res200.Stdout))
		}

		res403, err := sup.Run(context.Background(), []string{
			"api", "--include", "--hostname", "github.com",
			"repos/owner/repo/compare/1111111111111111111111111111111111111111...3333333333333333333333333333333333333333?per_page=1",
			"--jq", jqExpr,
		})
		var exitErr *ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("compare 403 expected ExitError, got %v", err)
		}
		if !strings.Contains(string(res403.Stdout), "403") || !strings.Contains(string(res403.Stdout), "secondary rate limit") {
			t.Fatalf("compare 403 did not preserve headers and secondary-limit message: stdout=%q stderr=%q", string(res403.Stdout), string(res403.Stderr))
		}
	})

	if (realClock{}).Now().IsZero() {
		t.Fatal("realClock.Now returned zero time")
	}
}

func TestShutdownForExitAndReapedSignalSafety(t *testing.T) {
	t.Parallel()

	t.Run("ShutdownForExit never kills detached stored-auth child", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := t.TempDir()
		workDir := t.TempDir()
		fifoPath := filepath.Join(workDir, "stored.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		fifoKeep, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open fifo: %v", err)
		}
		t.Cleanup(func() { _ = fifoKeep.Close() })

		script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
while IFS= read -r _ < %q; do :; done
`, fifoPath))

		clk := newFakeClock(time.Unix(1700000000, 0))
		var sigMu sync.Mutex
		var sigs []syscall.Signal

		sup := NewSupervisor(Options{
			GHBinary:           script,
			HomeDir:            home,
			AmbientEnv:         map[string]string{},
			Clock:              clk,
			CallerTimeout:      30 * time.Second,
			OuterReaperCeiling: 300 * time.Second,
			SignalProcess: func(pid int, pgid bool, sig syscall.Signal) error {
				sigMu.Lock()
				sigs = append(sigs, sig)
				sigMu.Unlock()
				return defaultSignalProcess(pid, pgid, sig)
			},
		})
		t.Cleanup(sup.Close)

		errCh := make(chan error, 1)
		go func() {
			_, err := sup.Run(context.Background(), nil)
			errCh <- err
		}()
		clk.WaitForTimer(t, 300*time.Second)
		clk.Advance(30 * time.Second)
		if err := <-errCh; !errors.Is(err, ErrTimedOut) {
			t.Fatalf("got %v, want ErrTimedOut", err)
		}

		// ShutdownForExit must return promptly without sending any signal to the stored-auth child.
		sup.ShutdownForExit()

		sigMu.Lock()
		gotSigs := append([]syscall.Signal(nil), sigs...)
		sigMu.Unlock()
		if len(gotSigs) != 0 {
			t.Fatalf("ShutdownForExit signaled stored-auth child: %v", gotSigs)
		}
		if st := sup.Stats(); st.ActiveGHSlots != 1 {
			t.Fatalf("expected stored-auth child still alive after ShutdownForExit, stats=%+v", st)
		}
		// Further Run calls after ShutdownForExit fail cleanly.
		if _, err := sup.Run(context.Background(), nil); !errors.Is(err, ErrSlotsExhausted) {
			t.Fatalf("Run after ShutdownForExit got %v, want ErrSlotsExhausted", err)
		}
	})

	t.Run("ShutdownForExit force-reaps detached token-mode child", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := t.TempDir()
		workDir := t.TempDir()
		ready := filepath.Join(workDir, "ready")
		fifoPath := filepath.Join(workDir, "tok.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		fifoKeep, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open fifo: %v", err)
		}
		t.Cleanup(func() { _ = fifoKeep.Close() })

		script := writeFakeScript(t, binDir, "gh", fmt.Sprintf(`
trap '' TERM
: > %q
while IFS= read -r _ < %q; do :; done
`, ready, fifoPath))

		clk := newFakeClock(time.Unix(1700000000, 0))
		sup := NewSupervisor(Options{
			GHBinary:      script,
			HomeDir:       home,
			AmbientEnv:    map[string]string{"GH_TOKEN": "tok_test"},
			Clock:         clk,
			CallerTimeout: 30 * time.Second,
		})
		t.Cleanup(sup.Close)

		errCh := make(chan error, 1)
		go func() {
			_, err := sup.Run(context.Background(), nil)
			errCh <- err
		}()
		waitCondition(t, "token child ready", func() bool {
			_, err := os.Stat(ready)
			return err == nil
		})
		clk.WaitForTimer(t, 30*time.Second)
		clk.Advance(30 * time.Second)
		if err := <-errCh; !errors.Is(err, ErrTimedOut) {
			t.Fatalf("got %v, want ErrTimedOut", err)
		}

		sup.ShutdownForExit()
		if st := sup.Stats(); st.ActiveGHSlots != 0 || st.ActiveDrainSlots != 0 {
			t.Fatalf("expected token-mode child reaped by ShutdownForExit, stats=%+v", st)
		}
	})

	// The parent exits at once and leaves a descendant holding stdout until the
	// gate opens. The fake clock is never advanced past the descendant grace.
	runWithHeldPipe := func(t *testing.T, ambient map[string]string) (*Supervisor, *os.File, <-chan Result) {
		t.Helper()
		path, gate := newGate(t)
		pidFile := filepath.Join(t.TempDir(), "desc.pid")
		script := writeFakeScript(t, t.TempDir(), "gh", fmt.Sprintf(`
printf 'parent'
( IFS= read -r _ < %q; printf ' late' ) &
echo $! > %q
`, path, pidFile))
		clk := newFakeClock(time.Unix(1700000000, 0))
		sup := NewSupervisor(Options{
			GHBinary:   script,
			HomeDir:    t.TempDir(),
			AmbientEnv: ambient,
			Clock:      clk,
		})
		t.Cleanup(func() {
			killFromPIDFile(pidFile)
			sup.Close()
		})
		done := make(chan Result, 1)
		go func() {
			res, err := sup.Run(context.Background(), nil)
			if err != nil {
				t.Errorf("Run: %v", err)
			}
			done <- res
		}()
		clk.WaitForTimer(t, DefaultDescendantGrace)
		return sup, gate, done
	}
	awaitResult := func(t *testing.T, done <-chan Result) Result {
		t.Helper()
		select {
		case res := <-done:
			return res
		case <-time.After(testFailsafe):
			t.Fatal("Run did not return")
			return Result{}
		}
	}

	t.Run("ShutdownForExit closes the pipes of a reaped token-mode child", func(t *testing.T) {
		t.Parallel()
		sup, _, done := runWithHeldPipe(t, map[string]string{"GH_TOKEN": "tok_test"})
		shutdownForExit(t, sup)
		awaitResult(t, done)
		requireSlotsFree(t, sup)
	})

	t.Run("ShutdownForExit leaves a reaped stored-auth child's pipes open", func(t *testing.T) {
		t.Parallel()
		sup, gate, done := runWithHeldPipe(t, map[string]string{})
		shutdownForExit(t, sup)
		openGate(t, gate)
		if res := awaitResult(t, done); string(res.Stdout) != "parent late" {
			t.Fatalf("stdout = %q, want the descendant's later output", res.Stdout)
		}
	})

	t.Run("signalIfAlive never signals an already-reaped child", func(t *testing.T) {
		t.Parallel()
		called := 0
		p := &childProc{pid: 99999, processGroup: true, waitDone: make(chan struct{})}
		p.markReaped(nil)
		p.signalIfAlive(syscall.SIGKILL, func(int, bool, syscall.Signal) error {
			called++
			return nil
		})
		if called != 0 {
			t.Fatalf("signalFn called %d times on already-reaped child, want 0", called)
		}
	})

	t.Run("back-to-back 1-slot Runs never hit spurious ErrSlotsExhausted", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := t.TempDir()
		script := writeFakeScript(t, binDir, "gh", `printf 'ok'`)
		sup := NewSupervisor(Options{
			GHBinary:      script,
			HomeDir:       home,
			AmbientEnv:    map[string]string{},
			MaxActiveGH:   1,
			MaxDrainSlots: 1,
		})
		t.Cleanup(sup.Close)
		for i := 0; i < 10; i++ {
			res, err := sup.Run(context.Background(), nil)
			if err != nil || string(res.Stdout) != "ok" {
				t.Fatalf("iteration %d: got (%q, %v), want (ok, nil)", i, string(res.Stdout), err)
			}
		}
	})

	t.Run("concurrent Run and Close never races WaitGroup", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		binDir := t.TempDir()
		script := writeFakeScript(t, binDir, "gh", `printf 'ok'`)
		for i := 0; i < 5; i++ {
			sup := NewSupervisor(Options{
				GHBinary:   script,
				HomeDir:    home,
				AmbientEnv: map[string]string{},
			})
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = sup.Run(context.Background(), nil)
				}()
			}
			sup.Close()
			wg.Wait()
		}
	})
}

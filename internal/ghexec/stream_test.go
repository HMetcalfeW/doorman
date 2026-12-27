package ghexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type sentSignal struct {
	group bool
	sig   syscall.Signal
}

type signalLog struct {
	mu   sync.Mutex
	sent []sentSignal
}

func (l *signalLog) signal(pid int, group bool, sig syscall.Signal) error {
	l.mu.Lock()
	l.sent = append(l.sent, sentSignal{group: group, sig: sig})
	l.mu.Unlock()
	return defaultSignalProcess(pid, group, sig)
}

func (l *signalLog) all() []sentSignal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sent)
}

// newGate returns a FIFO path that a fake gh can block reading, and the writer
// that releases it.
func newGate(t *testing.T) (string, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gate.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open fifo: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return path, f
}

func openGate(t *testing.T, gate *os.File) {
	t.Helper()
	if _, err := gate.WriteString("go\n"); err != nil {
		t.Fatalf("release fake gh: %v", err)
	}
}

func killFromPIDFile(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func newStreamSupervisor(t *testing.T, body string, mutate func(*Options)) *Supervisor {
	t.Helper()
	opts := Options{
		GHBinary:   writeFakeScript(t, t.TempDir(), "gh", body),
		HomeDir:    t.TempDir(),
		AmbientEnv: map[string]string{},
	}
	if mutate != nil {
		mutate(&opts)
	}
	sup := NewSupervisor(opts)
	t.Cleanup(sup.Close)
	return sup
}

func tokenMode(o *Options) { o.AmbientEnv = map[string]string{"GH_TOKEN": "tok_test"} }

func startStream(ctx context.Context, t *testing.T, sup *Supervisor, args ...string) Stream {
	t.Helper()
	st, err := sup.Start(ctx, args)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return st
}

func waitDone(t *testing.T, st Stream) {
	t.Helper()
	select {
	case <-st.Done():
	case <-time.After(testFailsafe):
		t.Fatal("stream did not finish")
	}
}

func nextLine(t *testing.T, st Stream) string {
	t.Helper()
	select {
	case line, ok := <-st.Lines():
		if !ok {
			t.Fatal("lines closed early")
		}
		return string(line)
	case <-time.After(testFailsafe):
		t.Fatal("no line arrived")
		return ""
	}
}

// restOfLines collects what is still buffered once stdout has ended.
func restOfLines(t *testing.T, st Stream) []string {
	t.Helper()
	var lines []string
	for {
		select {
		case line, ok := <-st.Lines():
			if !ok {
				return lines
			}
			lines = append(lines, string(line))
		case <-time.After(testFailsafe):
			t.Fatal("lines were not closed")
		}
	}
}

func requireSlotsFree(t *testing.T, sup *Supervisor) {
	t.Helper()
	if st := sup.Stats(); st.ActiveGHSlots != 0 || st.ActiveDrainSlots != 0 {
		t.Fatalf("slots still held: %+v", st)
	}
}

func shutdownForExit(t *testing.T, sup *Supervisor) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		sup.ShutdownForExit()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(testFailsafe):
		t.Fatal("ShutdownForExit did not return")
	}
}

func TestStreamLinesStatusAndStderr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		body       string
		wantLines  []string
		wantStatus int
		wantStderr string
	}{
		{"lease end", "printf 'one\\ntwo\\n'; printf 'listening\\n' >&2; exit 8", []string{"one", "two"}, 8, "listening\n"},
		{"success with no output", "exit 0", nil, 0, ""},
		{"failure", "printf 'boom\\n' >&2; exit 1", nil, 1, "boom\n"},
		{"killed by a signal", "kill -KILL $$", nil, -1, ""},
		{"unterminated last line and empty line", "printf '\\nlast'", []string{"", "last"}, 0, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sup := newStreamSupervisor(t, tc.body, nil)
			st := startStream(context.Background(), t, sup)
			waitDone(t, st)
			requireSlotsFree(t, sup)

			if got := restOfLines(t, st); !slices.Equal(got, tc.wantLines) {
				t.Errorf("lines = %q, want %q", got, tc.wantLines)
			}
			status, stderr := st.Exit()
			if status != tc.wantStatus || string(stderr) != tc.wantStderr {
				t.Errorf("Exit = (%d, %q), want (%d, %q)", status, stderr, tc.wantStatus, tc.wantStderr)
			}
		})
	}
}

func TestStreamExitBeforeDone(t *testing.T) {
	t.Parallel()

	path, gate := newGate(t)
	sup := newStreamSupervisor(t, fmt.Sprintf("echo up >&2; echo up; IFS= read -r _ < %q; exit 8", path), nil)
	st := startStream(context.Background(), t, sup)
	nextLine(t, st)

	if status, stderr := st.Exit(); status != -1 || stderr != nil {
		t.Errorf("Exit while running = (%d, %q), want (-1, nil)", status, stderr)
	}
	openGate(t, gate)
	waitDone(t, st)
	status, stderr := st.Exit()
	if status != 8 || string(stderr) != "up\n" {
		t.Errorf("Exit = (%d, %q), want (8, %q)", status, stderr, "up\n")
	}
	stderr[0] = 'X'
	if _, again := st.Exit(); string(again) != "up\n" {
		t.Errorf("Exit shares its buffer with the caller: %q", again)
	}
}

func TestStreamForwardsEnvironmentDirectoryAndArgsAsRun(t *testing.T) {
	t.Parallel()

	sup := newStreamSupervisor(t, `printf '%s|%s|%s\n' "$*" "$(pwd -P)" "$(env | sort | tr '\n' ' ')"`, func(o *Options) {
		o.AmbientEnv = map[string]string{
			"GH_TOKEN":      " tok_test ",
			"GH_CONFIG_DIR": "/tmp/gh-cfg",
			"LEAKED_SECRET": "must-not-appear",
		}
	})
	res, err := sup.Run(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	st := startStream(context.Background(), t, sup, "a", "b")
	got := nextLine(t, st)
	waitDone(t, st)

	if want := strings.TrimSuffix(string(res.Stdout), "\n"); got != want {
		t.Errorf("stream child saw\n%s\nRun child saw\n%s", got, want)
	}
	for _, needle := range []string{"a b|", "GH_TOKEN=tok_test ", "GH_CONFIG_DIR=/tmp/gh-cfg ", "GH_PROMPT_DISABLED=1 "} {
		if !strings.Contains(got, needle) {
			t.Errorf("missing %q in %s", needle, got)
		}
	}
	if strings.Contains(got, "LEAKED_SECRET") {
		t.Errorf("ambient variable leaked: %s", got)
	}
}

func TestStreamDropsOversizedLines(t *testing.T) {
	t.Parallel()

	sup := newStreamSupervisor(t, fmt.Sprintf(`
line() { head -c "$1" /dev/zero | tr '\0' a; echo; }
line %d
line %d
line %d
echo after
head -c %d /dev/zero | tr '\0' b`,
		maxStreamLineBytes, maxStreamLineBytes+1, 4*maxStreamLineBytes, maxStreamLineBytes+1), nil)
	st := startStream(context.Background(), t, sup)
	waitDone(t, st)

	got := restOfLines(t, st)
	if len(got) != 2 || got[0] != strings.Repeat("a", maxStreamLineBytes) || got[1] != "after" {
		lengths := make([]int, len(got))
		for i, line := range got {
			lengths[i] = len(line)
		}
		t.Fatalf("line lengths = %v, want [%d 5]", lengths, maxStreamLineBytes)
	}
	if status, _ := st.Exit(); status != 0 {
		t.Errorf("status = %d, want 0", status)
	}
}

func TestStreamDropsLinesWhenNobodyReads(t *testing.T) {
	t.Parallel()

	sup := newStreamSupervisor(t, `
i=1
while [ "$i" -le 500 ]; do echo "$i"; i=$((i+1)); done
exit 8`, nil)
	st := startStream(context.Background(), t, sup)
	waitDone(t, st)
	requireSlotsFree(t, sup)

	got := restOfLines(t, st)
	if len(got) != streamLineBuffer || got[0] != "1" || got[len(got)-1] != "16" {
		t.Fatalf("lines = %q, want the first %d", got, streamLineBuffer)
	}
	if status, _ := st.Exit(); status != 8 {
		t.Errorf("status = %d, want 8", status)
	}
}

func TestStreamKeepsStderrTailAndDrainsFlood(t *testing.T) {
	t.Parallel()

	sup := newStreamSupervisor(t, `
head -c 1048576 /dev/zero | tr '\0' x >&2 || exit 2
echo END >&2
exit 8`, nil)
	st := startStream(context.Background(), t, sup)
	waitDone(t, st)

	status, tail := st.Exit()
	if status != 8 {
		t.Fatalf("status = %d, want 8", status)
	}
	if len(tail) != maxStreamStderrBytes || !strings.HasSuffix(string(tail), "xxxEND\n") {
		t.Fatalf("tail len = %d, want %d ending in END", len(tail), maxStreamStderrBytes)
	}
}

func TestTailBuffer(t *testing.T) {
	t.Parallel()

	full := strings.Repeat("a", maxStreamStderrBytes)
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{"short writes are kept whole", []string{"one ", "two"}, "one two"},
		{"exactly full", []string{full}, full},
		{"overflow drops the oldest bytes", []string{full, "bc"}, full[2:] + "bc"},
		{"one write over the limit keeps its end", []string{"old", full + "z"}, full[1:] + "z"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var tail tailBuffer
			for _, w := range tc.writes {
				if n, err := tail.Write([]byte(w)); n != len(w) || err != nil {
					t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(w))
				}
			}
			if string(tail.buf) != tc.want {
				t.Fatalf("tail len %d, want len %d", len(tail.buf), len(tc.want))
			}
		})
	}
}

func TestStreamTokenModeStop(t *testing.T) {
	t.Parallel()

	// The shell itself blocks, so no forked child can keep a pipe open.
	stubborn := func(path string) string {
		return fmt.Sprintf("trap '' TERM\necho ready\nwhile IFS= read -r _ < %q; do :; done", path)
	}

	t.Run("cancel escalates from SIGTERM to SIGKILL on the group", func(t *testing.T) {
		t.Parallel()
		path, _ := newGate(t)
		clk := newFakeClock(time.Unix(1700000000, 0))
		log := &signalLog{}
		sup := newStreamSupervisor(t, stubborn(path), func(o *Options) {
			tokenMode(o)
			o.Clock = clk
			o.SignalProcess = log.signal
		})
		ctx, cancel := context.WithCancel(context.Background())
		st := startStream(ctx, t, sup)
		nextLine(t, st)

		cancel()
		clk.WaitForTimer(t, DefaultKillGrace)
		if got := log.all(); !slices.Equal(got, []sentSignal{{true, syscall.SIGTERM}}) {
			t.Fatalf("signals after cancel = %+v", got)
		}
		clk.Advance(DefaultKillGrace)
		waitDone(t, st)

		if got := log.all(); !slices.Equal(got, []sentSignal{{true, syscall.SIGTERM}, {true, syscall.SIGKILL}}) {
			t.Errorf("signals = %+v", got)
		}
		if status, _ := st.Exit(); status != -1 {
			t.Errorf("status = %d, want -1", status)
		}
		requireSlotsFree(t, sup)
	})

	for _, cancelFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("ShutdownForExit reaps at once, cancelled first %v", cancelFirst), func(t *testing.T) {
			t.Parallel()
			path, _ := newGate(t)
			log := &signalLog{}
			sup := newStreamSupervisor(t, stubborn(path), func(o *Options) {
				tokenMode(o)
				o.Clock = newFakeClock(time.Unix(1700000000, 0))
				o.SignalProcess = log.signal
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			st := startStream(ctx, t, sup)
			nextLine(t, st)

			if cancelFirst {
				cancel()
			}
			shutdownForExit(t, sup)

			got := log.all()
			if len(got) == 0 || got[len(got)-1] != (sentSignal{true, syscall.SIGKILL}) {
				t.Errorf("signals = %+v, want a final group SIGKILL", got)
			}
			waitDone(t, st)
			requireSlotsFree(t, sup)
		})
	}

	t.Run("cancel with a full channel still reaps", func(t *testing.T) {
		t.Parallel()
		path, _ := newGate(t)
		sup := newStreamSupervisor(t, fmt.Sprintf(`
i=1
while [ "$i" -le 100 ]; do echo "$i"; i=$((i+1)); done
while IFS= read -r _ < %q; do :; done`, path), tokenMode)
		ctx, cancel := context.WithCancel(context.Background())
		st := startStream(ctx, t, sup)
		waitCondition(t, "channel full", func() bool { return len(st.Lines()) == streamLineBuffer })

		cancel()
		waitDone(t, st)
		requireSlotsFree(t, sup)
	})

	t.Run("no signal for a child that ended by itself", func(t *testing.T) {
		t.Parallel()
		log := &signalLog{}
		sup := newStreamSupervisor(t, "exit 8", func(o *Options) {
			tokenMode(o)
			o.SignalProcess = log.signal
		})
		ctx, cancel := context.WithCancel(context.Background())
		st := startStream(ctx, t, sup)
		waitDone(t, st)
		cancel()
		shutdownForExit(t, sup)

		if got := log.all(); len(got) != 0 {
			t.Errorf("signalled a reaped child: %+v", got)
		}
	})
}

func TestStreamStoredAuthStop(t *testing.T) {
	t.Parallel()

	t.Run("cancel and ShutdownForExit never signal", func(t *testing.T) {
		t.Parallel()
		path, gate := newGate(t)
		log := &signalLog{}
		sup := newStreamSupervisor(t, fmt.Sprintf("echo ready\nIFS= read -r _ < %q\necho late\nexit 8", path), func(o *Options) {
			o.SignalProcess = log.signal
		})
		ctx, cancel := context.WithCancel(context.Background())
		st := startStream(ctx, t, sup)
		nextLine(t, st)

		cancel()
		shutdownForExit(t, sup)
		if stats := sup.Stats(); stats.ActiveGHSlots != 1 {
			t.Fatalf("stored-auth child did not outlive the stop: %+v", stats)
		}

		openGate(t, gate)
		waitDone(t, st)
		if got := restOfLines(t, st); !slices.Equal(got, []string{"late"}) {
			t.Errorf("lines = %q, want the output written after the stop", got)
		}
		if status, _ := st.Exit(); status != 8 {
			t.Errorf("status = %d, want the child's own 8", status)
		}
		if got := log.all(); len(got) != 0 {
			t.Errorf("signalled a stored-auth child: %+v", got)
		}
	})

	t.Run("Close kills and reaps", func(t *testing.T) {
		t.Parallel()
		path, _ := newGate(t)
		log := &signalLog{}
		sup := newStreamSupervisor(t, fmt.Sprintf("echo ready\nwhile IFS= read -r _ < %q; do :; done", path), func(o *Options) {
			o.SignalProcess = log.signal
		})
		st := startStream(context.Background(), t, sup)
		nextLine(t, st)

		sup.Close()
		waitDone(t, st)
		requireSlotsFree(t, sup)
		if got := log.all(); !slices.Equal(got, []sentSignal{{false, syscall.SIGKILL}}) {
			t.Errorf("signals = %+v", got)
		}
	})
}

func TestStreamDescendantHoldingPipe(t *testing.T) {
	t.Parallel()

	start := func(t *testing.T, mutate func(*Options)) (*Supervisor, *fakeClock, Stream) {
		t.Helper()
		pidFile := filepath.Join(t.TempDir(), "desc.pid")
		clk := newFakeClock(time.Unix(1700000000, 0))
		sup := newStreamSupervisor(t, fmt.Sprintf("echo parent\nsleep 30 &\necho $! > %q\nexit 8", pidFile), func(o *Options) {
			o.Clock = clk
			if mutate != nil {
				mutate(o)
			}
		})
		t.Cleanup(func() { killFromPIDFile(pidFile) })
		st := startStream(context.Background(), t, sup)
		if got := nextLine(t, st); got != "parent" {
			t.Fatalf("line = %q", got)
		}
		clk.WaitForTimer(t, DefaultDescendantGrace)
		select {
		case <-st.Done():
			t.Fatal("done before the pipes were drained or closed")
		default:
		}
		if stats := sup.Stats(); stats.ActiveGHSlots != 0 || stats.ActiveDrainSlots != 1 {
			t.Fatalf("stats = %+v, want only the drain slot held", stats)
		}
		return sup, clk, st
	}
	requireReaped := func(t *testing.T, sup *Supervisor, st Stream) {
		t.Helper()
		waitDone(t, st)
		requireSlotsFree(t, sup)
		if status, _ := st.Exit(); status != 8 {
			t.Errorf("status = %d, want 8", status)
		}
	}

	t.Run("pipes close after the grace and the slot is reclaimed", func(t *testing.T) {
		t.Parallel()
		sup, clk, st := start(t, nil)
		clk.Advance(DefaultDescendantGrace)
		requireReaped(t, sup, st)
	})

	t.Run("token mode exit does not wait for the grace", func(t *testing.T) {
		t.Parallel()
		sup, _, st := start(t, tokenMode)
		shutdownForExit(t, sup)
		requireReaped(t, sup, st)
	})
}

func TestStreamHoldsASupervisorSlot(t *testing.T) {
	t.Parallel()

	path, gate := newGate(t)
	sup := newStreamSupervisor(t, fmt.Sprintf("[ \"$1\" = run ] && exit 0\necho ready\nIFS= read -r _ < %q", path), func(o *Options) {
		o.MaxActiveGH = 1
		o.MaxDrainSlots = 1
	})
	st := startStream(context.Background(), t, sup)
	nextLine(t, st)

	if _, err := sup.Run(context.Background(), []string{"run"}); !errors.Is(err, ErrSlotsExhausted) {
		t.Fatalf("Run beside a stream = %v, want ErrSlotsExhausted", err)
	}
	if second, err := sup.Start(context.Background(), nil); !errors.Is(err, ErrSlotsExhausted) || second != nil {
		t.Fatalf("second Start = (%v, %v), want (nil, ErrSlotsExhausted)", second, err)
	}

	openGate(t, gate)
	waitDone(t, st)
	if _, err := sup.Run(context.Background(), []string{"run"}); err != nil {
		t.Fatalf("Run after the stream ended: %v", err)
	}
}

func TestStreamStartFailures(t *testing.T) {
	t.Parallel()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	notExecutable := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(notExecutable, []byte("#!/nonexistent/interpreter\n"), 0o700); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	tests := []struct {
		name    string
		ctx     context.Context
		mutate  func(*Options)
		prepare func(*Supervisor)
		wantErr error
		wantMsg string
	}{
		{name: "cancelled context", ctx: cancelled, wantErr: context.Canceled},
		{name: "bad environment", mutate: func(o *Options) {
			o.AmbientEnv = map[string]string{"GH_CONFIG_DIR": "relative"}
		}, wantErr: ErrInvalidEnv},
		{name: "missing binary", mutate: func(o *Options) { o.GHBinary = "./gh" }, wantErr: ErrGHNotFound},
		{name: "exec failure", mutate: func(o *Options) { o.GHBinary = notExecutable }, wantMsg: "start gh"},
		{name: "after ShutdownForExit", prepare: (*Supervisor).ShutdownForExit, wantErr: ErrSlotsExhausted},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sup := newStreamSupervisor(t, "exit 0", tc.mutate)
			if tc.prepare != nil {
				tc.prepare(sup)
			}
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			st, err := sup.Start(ctx, nil)
			if st != nil || err == nil {
				t.Fatalf("Start = (%v, %v), want a nil stream and an error", st, err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("err = %v, want %q", err, tc.wantMsg)
			}
			requireSlotsFree(t, sup)
		})
	}
}

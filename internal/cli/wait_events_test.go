package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/events"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

const (
	rigStart = int64(1700000000)
	// rigFailsafe bounds a hand-off that only a broken loop leaves waiting.
	rigFailsafe = 30 * time.Second
	wakeLine    = `{"type":"com.github.pull_request.state.changed.v1"}`
)

type prState = func(*eval.PRSnapshot)

func statePending(s *eval.PRSnapshot) {
	s.HeadCommit.CheckRuns[0].Status = "IN_PROGRESS"
	s.HeadCommit.CheckRuns[0].Conclusion = ""
}

func stateGreen(*eval.PRSnapshot) {}

func stateFailed(s *eval.PRSnapshot) { s.HeadCommit.CheckRuns[0].Conclusion = "FAILURE" }

// stateFailedPending has a failure that the review phase withholds.
func stateFailedPending(s *eval.PRSnapshot) {
	stateFailed(s)
	running := s.HeadCommit.CheckRuns[0]
	running.ID, running.Name = "CR_2", "CI / lint"
	running.Status, running.Conclusion = "IN_PROGRESS", ""
	s.HeadCommit.CheckRuns = append(s.HeadCommit.CheckRuns, running)
}

func stateMerged(s *eval.PRSnapshot) { s.State, s.MergeCommitOID = "MERGED", cliMergeOID }

func stateConflict(s *eval.PRSnapshot) { s.Mergeable = "CONFLICTING" }

func stateChanges(s *eval.PRSnapshot) {
	s.ReviewThreads = []eval.ReviewThread{{
		ID:                "PRRT_1",
		Path:              "a.go",
		Author:            &eval.Actor{TypeName: "Bot", Login: "bot", DatabaseID: 77},
		AuthorAssociation: "NONE",
	}}
}

type clockStep struct {
	at time.Duration
	// atEnd also runs the step in a sleep that ends exactly at its time.
	atEnd bool
	// run reports whether the sleep is now cut short.
	run func() bool
}

// scriptClock moves only inside Sleep, running the steps that fall in it.
type scriptClock struct {
	t      *testing.T
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
	steps  []clockStep
	// sleeping is the context of the latest sleep.
	sleeping context.Context
	// short is how far the next sleep that runs out stops before its end.
	short time.Duration
}

func (c *scriptClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *scriptClock) elapsed() time.Duration {
	return c.Now().Sub(time.Unix(rigStart, 0))
}

func (c *scriptClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.sleeping = ctx
	end := c.now.Add(d)
	for len(c.steps) > 0 {
		step := c.steps[0]
		at := time.Unix(rigStart, 0).Add(step.at)
		if at.After(end) || (!step.atEnd && at.Equal(end)) {
			break
		}
		c.steps = c.steps[1:]
		if at.After(c.now) {
			c.now = at.UTC()
		}
		c.mu.Unlock()
		if step.run() {
			select {
			case <-ctx.Done():
			case <-time.After(rigFailsafe):
				c.t.Errorf("sleep was not cut at %v", step.at)
			}
			return ctx.Err()
		}
		c.mu.Lock()
	}
	c.now = end.Add(-c.short)
	c.short = 0
	c.mu.Unlock()
	return ctx.Err()
}

// stepBack moves the wall clock back, as a time correction would.
func (c *scriptClock) stepBack(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(-d)
}

// holdForLine holds time still until the listener's buffered lines have been
// taken in, and reports whether one of them cut the sleep. The junk line queued
// behind them is taken only if none did.
func (c *scriptClock) holdForLine(lines chan []byte) bool {
	c.mu.Lock()
	ctx := c.sleeping
	c.mu.Unlock()
	lines <- []byte("junk")
	for deadline := time.Now().Add(rigFailsafe); len(lines) > 0 && ctx.Err() == nil; runtime.Gosched() {
		if time.Now().After(deadline) {
			c.t.Error("buffered lines were never taken")
			break
		}
	}
	return ctx.Err() != nil
}

// awaitCut holds time still while pending input cuts a poll sleep. Input taken
// before Sleep was entered has already left the loop in the shorter delay.
func (c *scriptClock) awaitCut() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sleeps[len(c.sleeps)-1] > eventReadDelay
}

type fakeStream struct {
	lines  chan []byte
	done   chan struct{}
	mu     sync.Mutex
	status int
	stderr []byte
}

func (s *fakeStream) Lines() <-chan []byte  { return s.lines }
func (s *fakeStream) Done() <-chan struct{} { return s.done }

func (s *fakeStream) Exit() (int, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.stderr
}

func (s *fakeStream) end(status int, stderr string) {
	s.mu.Lock()
	s.status, s.stderr = status, []byte(stderr)
	s.mu.Unlock()
	close(s.done)
}

type fakeSource struct {
	t        *testing.T
	clk      *scriptClock
	buffer   int
	startErr error
	onStart  func(ctx context.Context) error

	mu        sync.Mutex
	starts    []time.Duration
	args      []string
	streams   []*fakeStream
	shutdowns int
}

func (f *fakeSource) Start(ctx context.Context, args []string) (ghexec.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, f.clk.elapsed())
	f.args = args
	if f.startErr != nil {
		return nil, f.startErr
	}
	if f.onStart != nil {
		return nil, f.onStart(ctx)
	}
	if n := len(f.streams); n > 0 {
		select {
		case <-f.streams[n-1].done:
		default:
			f.t.Error("two listeners alive at once")
		}
	}
	st := &fakeStream{lines: make(chan []byte, f.buffer), done: make(chan struct{})}
	f.streams = append(f.streams, st)
	return st, nil
}

func (f *fakeSource) ShutdownForExit() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdowns++
}

func (f *fakeSource) current() *fakeStream {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.streams) == 0 {
		f.t.Error("no listener was started")
		return &fakeStream{lines: make(chan []byte, 1), done: make(chan struct{})}
	}
	return f.streams[len(f.streams)-1]
}

// fakeReads is the event fetcher. A read hangs until a step releases it.
type fakeReads struct {
	*fakeFetcher
	entered chan struct{}
	release chan struct{}
	answer  func(req github.FetchRequest) (github.FetchResult, error)

	mu       sync.Mutex
	ctxs     []context.Context
	requests []github.FetchRequest
}

func (f *fakeReads) FetchPRSnapshot(ctx context.Context, req github.FetchRequest) (github.FetchResult, error) {
	f.mu.Lock()
	f.ctxs = append(f.ctxs, ctx)
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	for _, ch := range []struct {
		send, receive chan struct{}
	}{{send: f.entered}, {receive: f.release}} {
		select {
		case ch.send <- struct{}{}:
		case <-ch.receive:
		case <-ctx.Done():
			return github.FetchResult{}, ctx.Err()
		}
	}
	return f.answer(req)
}

func (f *fakeReads) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ctxs)
}

type waitRig struct {
	t      *testing.T
	home   string
	clk    *scriptClock
	source *fakeSource
	reads  *fakeReads
	deps   Dependencies
	signal chan os.Signal

	// pollState and readState give what a poll or an event read sees.
	pollState func(at time.Duration) (prState, error)
	readState func(at time.Duration) (prState, error)
	policy    func(*config.EffectivePolicy)

	factoryCalls   int
	readsClosed    int
	pollAt         []time.Duration
	stdout, stderr bytes.Buffer
}

func newWaitRig(t *testing.T) *waitRig {
	t.Helper()
	r := &waitRig{t: t, home: t.TempDir(), signal: make(chan os.Signal, 1)}
	r.clk = &scriptClock{t: t, now: time.Unix(rigStart, 0).UTC()}
	r.source = &fakeSource{t: t, clk: r.clk}
	r.pollState = always(statePending)
	r.readState = always(stateMerged)

	answer := func(state func(time.Duration) (prState, error), req github.FetchRequest) (github.FetchResult, error) {
		mut, err := state(r.clk.elapsed())
		if err != nil {
			return github.FetchResult{}, err
		}
		res := makeGreenFetchResult(t, req, mut)
		if r.policy != nil {
			r.policy(&res.Policy)
		}
		return res, nil
	}
	poll := &fakeFetcher{fetchPRFn: func(_ context.Context, req github.FetchRequest) (github.FetchResult, error) {
		r.pollAt = append(r.pollAt, r.clk.elapsed())
		r.reads.mu.Lock()
		for i, ctx := range r.reads.ctxs {
			if ctx.Err() == nil {
				t.Errorf("event read %d is live during a poll", i)
			}
		}
		r.reads.mu.Unlock()
		return answer(r.pollState, req)
	}}
	r.reads = &fakeReads{
		fakeFetcher: &fakeFetcher{},
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
		answer: func(req github.FetchRequest) (github.FetchResult, error) {
			return answer(r.readState, req)
		},
	}

	r.deps = makeTestDeps(t, r.home, r.clk, poll)
	r.deps.SignalCh = r.signal
	r.deps.EventSource = r.source
	r.deps.EventFetcherFactory = func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
		r.factoryCalls++
		return r.reads, func() { r.readsClosed++ }, nil
	}
	return r
}

func always(mut prState) func(time.Duration) (prState, error) {
	return func(time.Duration) (prState, error) { return mut, nil }
}

// changing is before until the time at, and after from then on.
func changing(at time.Duration, before, after prState) func(time.Duration) (prState, error) {
	return func(now time.Duration) (prState, error) {
		if now < at {
			return before, nil
		}
		return after, nil
	}
}

func failing(err error) func(time.Duration) (prState, error) {
	return func(time.Duration) (prState, error) { return nil, err }
}

func (r *waitRig) step(at time.Duration, atEnd bool, run func() bool) {
	r.clk.steps = append(r.clk.steps, clockStep{at: at, atEnd: atEnd, run: run})
}

func (r *waitRig) send(ch chan struct{}, what string) {
	select {
	case ch <- struct{}{}:
	case <-time.After(rigFailsafe):
		r.t.Errorf("no event read to %s", what)
	}
}

func (r *waitRig) awaitRead() {
	select {
	case <-r.reads.entered:
	case <-time.After(rigFailsafe):
		r.t.Errorf("no event read started by %v", r.clk.elapsed())
	}
}

func (r *waitRig) line(at time.Duration, text string) {
	r.step(at, true, func() bool {
		select {
		case r.source.current().lines <- []byte(text):
		case <-time.After(rigFailsafe):
			r.t.Errorf("line at %v was not taken", at)
		}
		return events.Wakes([]byte(text))
	})
}

func (r *waitRig) event(at time.Duration) { r.line(at, wakeLine) }

func (r *waitRig) exit(at time.Duration, status int, stderr string) {
	r.step(at, true, func() bool {
		st := r.source.current()
		close(st.lines)
		st.end(status, stderr)
		return true
	})
}

// hang expects a read to have started at the time at and leaves it hanging.
func (r *waitRig) hang(at time.Duration) {
	r.step(at, false, func() bool {
		r.awaitRead()
		return false
	})
}

// finish lets the hanging read answer.
func (r *waitRig) finish(at time.Duration) {
	r.step(at, true, func() bool {
		r.send(r.reads.release, "finish")
		return true
	})
}

// read expects a read to start at the time at and lets it answer at once.
func (r *waitRig) read(at time.Duration) {
	r.step(at, false, func() bool {
		r.awaitRead()
		r.send(r.reads.release, "answer")
		return true
	})
}

func (r *waitRig) config(body string) {
	r.t.Helper()
	dir := config.DefaultConfigDir(r.home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatalf("mkdir config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		r.t.Fatalf("write config: %v", err)
	}
}

func (r *waitRig) budget() *budget.Store {
	r.t.Helper()
	supportDir, err := ghexec.EnsureSupportDir(r.home)
	if err != nil {
		r.t.Fatalf("EnsureSupportDir: %v", err)
	}
	store, err := budget.NewStore(supportDir, config.DefaultHost)
	if err != nil {
		r.t.Fatalf("NewStore: %v", err)
	}
	return store
}

func (r *waitRig) coolDown(at, until time.Duration) {
	store := r.budget()
	r.step(at, true, func() bool {
		now := rigStart + int64(at/time.Second)
		if _, err := store.RecordCooldown(rigStart+int64(until/time.Second), "http_429", now); err != nil {
			r.t.Errorf("RecordCooldown: %v", err)
		}
		return false
	})
}

func waitArgs(extra ...string) []string {
	return append([]string{
		"wait", "--repo", "owner/repo", "--pr", "42", "--head", cliHeadOID, "--phase", "review", "--timeout", "5m",
	}, extra...)
}

func (r *waitRig) run(extra ...string) int {
	r.t.Helper()
	slices.SortStableFunc(r.clk.steps, func(a, b clockStep) int { return int(a.at - b.at) })
	code := Run(waitArgs(extra...), &r.stdout, &r.stderr, r.deps)
	if n := len(r.clk.steps); n > 0 {
		r.t.Errorf("%d scripted steps never ran, next at %v", n, r.clk.steps[0].at)
	}
	return code
}

func (r *waitRig) verdict() eval.Verdict {
	r.t.Helper()
	var v eval.Verdict
	if err := json.Unmarshal(r.stdout.Bytes(), &v); err != nil {
		r.t.Fatalf("unmarshal verdict %q: %v", r.stdout.String(), err)
	}
	return v
}

func (r *waitRig) wantExit(got, code int, waited int64) {
	r.t.Helper()
	if got != code {
		r.t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", got, code, r.stdout.String(), r.stderr.String())
	}
	if v := r.verdict(); v.WaitedSeconds != waited {
		r.t.Errorf("waited_seconds = %d, want %d", v.WaitedSeconds, waited)
	}
}

func seconds(values ...float64) []time.Duration {
	out := make([]time.Duration, len(values))
	for i, v := range values {
		out[i] = time.Duration(math.Round(v*1000)) * time.Millisecond
	}
	return out
}

func assertDurations(t *testing.T, what string, got []time.Duration, want ...float64) {
	t.Helper()
	if !slices.Equal(got, seconds(want...)) {
		t.Errorf("%s = %v, want %v", what, got, seconds(want...))
	}
}

const s = time.Second

func TestWaitEventReadEndsEarly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		args    []string
		state   prState
		outcome eval.Outcome
	}{
		{"merged", []string{"--phase", "merge"}, stateMerged, eval.OutcomeMerged},
		{"merged_different_head", []string{"--phase", "merge"}, func(s *eval.PRSnapshot) {
			stateMerged(s)
			s.HeadRefOID = cliOtherOID
		}, eval.OutcomeMergedDifferentHead},
		{"closed", nil, func(s *eval.PRSnapshot) { s.State = "CLOSED" }, eval.OutcomeClosed},
		{"stale_head", nil, func(s *eval.PRSnapshot) { s.HeadRefOID = cliOtherOID }, eval.OutcomeStaleHead},
		{"conflict", nil, stateConflict, eval.OutcomeConflict},
		{"changes_requested", nil, stateChanges, eval.OutcomeChangesRequested},
		{"needs_update", []string{"--phase", "merge"}, func(s *eval.PRSnapshot) { s.MergeStateStatus = "BEHIND" }, eval.OutcomeNeedsUpdate},
		{"awaiting_human", []string{"--phase", "merge", "--exit-on-human-gate"}, func(s *eval.PRSnapshot) {
			s.IsDraft, s.MergeStateStatus = true, "DRAFT"
		}, eval.OutcomeAwaitingHuman},
		{"ci_failed", []string{"--phase", "merge"}, stateFailed, eval.OutcomeCIFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			early := newWaitRig(t)
			early.readState = always(tc.state)
			early.event(21 * s)
			early.read(24 * s)
			code := early.run(tc.args...)
			early.wantExit(code, tc.outcome.ExitCode(), 24)
			if got := early.verdict().Outcome; got != tc.outcome {
				t.Errorf("outcome = %q, want %q", got, tc.outcome)
			}
			assertDurations(t, "polls", early.pollAt, 0)
			if early.source.shutdowns != 1 || early.readsClosed != 1 {
				t.Errorf("shutdowns = %d and %d, want 1 and 1", early.source.shutdowns, early.readsClosed)
			}

			// A poll of the same snapshot at the same instant says the same.
			polled := newWaitRig(t)
			polled.deps.EventSource = nil
			polled.deps.RandFloat64 = func() float64 { return 0 }
			polled.pollState = changing(24*s, statePending, tc.state)
			polled.wantExit(polled.run(tc.args...), tc.outcome.ExitCode(), 24)
			if early.stdout.String() != polled.stdout.String() {
				t.Errorf("event verdict differs from a poll's:\n%s\n%s", early.stdout.String(), polled.stdout.String())
			}
		})
	}
}

func TestWaitEventReadIsIgnored(t *testing.T) {
	t.Parallel()

	incomplete := func(permanent bool) prState {
		return func(s *eval.PRSnapshot) {
			s.Complete, s.IncompletePermanent = false, permanent
			s.IncompleteReasons = []string{"partial"}
		}
	}
	cases := []struct {
		name string
		args []string
		read func(time.Duration) (prState, error)
	}{
		{"review_passed", nil, always(stateGreen)},
		{"ready_to_merge", []string{"--phase", "merge"}, always(stateGreen)},
		{"pending", nil, always(statePending)},
		{"ci_failed_withheld", nil, always(stateFailedPending)},
		{"human_gate_without_flag", []string{"--phase", "merge"}, always(func(s *eval.PRSnapshot) {
			s.IsDraft, s.MergeStateStatus = true, "DRAFT"
		})},
		{"transient_incomplete", nil, always(incomplete(false))},
		{"permanent_incomplete", nil, always(incomplete(true))},
		{"auth_error", nil, failing(budget.ErrAuthOrNotFound)},
		{"permanent_error", nil, failing(github.ErrPermanentIncomplete)},
		{"transport_error", nil, failing(errors.New("transport"))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWaitRig(t)
			r.config(`{"schema":"doorman.config.v1","poll":{"max_consecutive_errors":1}}`)
			r.pollState = changing(30*s, statePending, stateMerged)
			r.readState = tc.read
			r.event(1 * s)
			r.read(4 * s)
			r.wantExit(r.run(tc.args...), eval.ExitMerged, 30)
			assertDurations(t, "polls", r.pollAt, 0, 30)
			assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 26, 26)
			if r.stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", r.stderr.String())
			}
		})
	}
}

func TestWaitEventReadIsVoidOnceItsSleepEnds(t *testing.T) {
	t.Parallel()

	t.Run("a hung read moves no poll and is cancelled", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.config(`{"schema":"doorman.config.v1","poll":{"max_consecutive_errors":1}}`)
		r.pollState = changing(60*s, statePending, stateMerged)
		r.event(1 * s)
		r.hang(4 * s)
		r.step(35*s, true, func() bool {
			if r.reads.ctxs[0].Err() == nil {
				t.Error("read outlived its sleep")
			}
			return false
		})
		r.wantExit(r.run(), eval.ExitMerged, 60)
		assertDurations(t, "polls", r.pollAt, 0, 30, 60)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 26, 30)
	})

	t.Run("on a tie the timer wins", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(60*s, statePending, stateMerged)
		r.event(1 * s)
		r.hang(4 * s)
		r.finish(30 * s)
		r.wantExit(r.run(), eval.ExitMerged, 60)
		assertDurations(t, "polls", r.pollAt, 0, 30, 60)
	})

	t.Run("at the wait deadline", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.event(1 * s)
		r.hang(4 * s)
		r.finish(20 * s)
		r.wantExit(r.run("--timeout", "20s"), ExitTimeout, 20)
		if got := r.verdict().Outcome; got != eval.OutcomePending {
			t.Errorf("outcome = %q, want pending", got)
		}
	})

	t.Run("just inside the sleep it still counts", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.event(1 * s)
		r.hang(4 * s)
		r.finish(30*s - time.Millisecond)
		r.wantExit(r.run(), eval.ExitMerged, 29)
	})
}

func TestWaitEventReadTiming(t *testing.T) {
	t.Parallel()

	t.Run("3s after a burst's first event and 10s apart", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.readState = changing(14*s, statePending, stateMerged)
		r.event(1 * s)
		r.event(2 * s)
		r.read(4 * s)
		r.event(5 * s)
		r.read(14 * s)
		r.wantExit(r.run(), eval.ExitMerged, 14)
		if n := r.reads.count(); n != 2 {
			t.Errorf("reads = %d, want 2", n)
		}
	})

	t.Run("one at a time", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.event(1 * s)
		r.hang(4 * s)
		r.event(5 * s)
		r.event(15 * s)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 26, 25, 15)
		if n := r.reads.count(); n != 1 {
			t.Errorf("reads = %d, want 1", n)
		}
	})

	t.Run("not with under 3s of the sleep left", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.event(24*s + time.Millisecond)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 5.999)
	})

	t.Run("with exactly 3s of the sleep left", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.event(24 * s)
		r.read(27 * s)
		r.wantExit(r.run(), eval.ExitMerged, 27)
	})

	t.Run("a wake pending when a poll starts is dropped", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(60*s, statePending, stateMerged)
		r.event(28 * s)
		r.wantExit(r.run(), eval.ExitMerged, 60)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 2, 30)
	})

	t.Run("a line left over from a cool-down is dropped by the next poll", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.source.buffer = 4
		r.pollState = func(at time.Duration) (prState, error) {
			switch at {
			case 30 * s:
				return nil, &github.RateLimitedError{NextAllowedAtUnix: rigStart + 50, Reason: "http_429"}
			case 80 * s:
				return stateMerged, nil
			}
			return statePending, nil
		}
		r.step(40*s, true, func() bool {
			r.source.current().lines <- []byte(wakeLine)
			return false
		})
		// Hold the clock in the sleep after the poll, where a kept line would cut it.
		r.step(50*s+time.Millisecond, true, func() bool {
			return r.clk.holdForLine(r.source.current().lines)
		})
		r.wantExit(r.run(), eval.ExitMerged, 80)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 20, 30)
		if n := r.reads.count(); n != 0 {
			t.Errorf("reads = %d, want 0", n)
		}
	})

	t.Run("an event during a poll is read in the next sleep", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.source.buffer = 4
		r.pollState = func(at time.Duration) (prState, error) {
			if at == 30*s {
				r.source.current().lines <- []byte(wakeLine)
			}
			return statePending, nil
		}
		// Hold the clock until the buffered line has cut the sleep.
		r.step(30*s+time.Millisecond, true, r.clk.awaitCut)
		r.read(33*s + time.Millisecond)
		r.wantExit(r.run(), eval.ExitMerged, 33)
	})

	t.Run("none in a cool-down", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.readState = changing(14*s, statePending, stateMerged)
		r.coolDown(2*s, 5*s)
		r.event(1 * s)
		r.event(6 * s)
		r.read(6 * s)
		// The next read is 10s after the one at 6s. After a read at 4s it would
		// be due at 14s, and the sleeps would differ.
		r.event(7 * s)
		r.read(16 * s)
		r.wantExit(r.run(), eval.ExitMerged, 16)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 26, 24, 24, 9, 14)
	})

	t.Run("none after a read is rate limited, and no new listener", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.readState = failing(&github.RateLimitedError{NextAllowedAtUnix: rigStart, Reason: "http_429"})
		r.pollState = changing(90*s, statePending, stateMerged)
		r.event(1 * s)
		r.read(4 * s)
		r.event(12 * s)
		r.exit(70*s, 8, "")
		r.wantExit(r.run(), eval.ExitMerged, 90)
		assertDurations(t, "listener starts", r.source.starts, 0)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 26, 26, 18, 30, 30, 20)
	})

	t.Run("20 reads 10s apart under 1000 events", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.config(`{"schema":"doorman.config.v1","poll":{"backoff_after_unchanged":50}}`)
		r.readState = always(statePending)
		r.pollState = changing(300*s, statePending, stateMerged)
		for i := 1; i <= 1000; i++ {
			r.event(time.Duration(i) * 200 * time.Millisecond)
		}
		var want []float64
		for window := 0; len(want) < eventReadLimit; window++ {
			for _, offset := range []float64{3.2, 13.2, 23.2} {
				if len(want) < eventReadLimit {
					want = append(want, float64(30*window)+offset)
				}
			}
		}
		var got []time.Duration
		for _, at := range seconds(want...) {
			r.step(at, false, func() bool {
				got = append(got, r.clk.elapsed())
				r.awaitRead()
				r.send(r.reads.release, "answer")
				return true
			})
		}
		// A lone event after the cap: a further read would split the sleep.
		r.event(250 * s)
		r.exit(280*s, 8, "")
		r.wantExit(r.run("--timeout", "10m"), eval.ExitMerged, 300)
		assertDurations(t, "read starts", got, want...)
		if n := r.reads.count(); n != eventReadLimit {
			t.Errorf("reads = %d, want %d", n, eventReadLimit)
		}
		assertDurations(t, "last sleeps", r.clk.sleeps[len(r.clk.sleeps)-4:], 30, 20, 30, 20)
		assertDurations(t, "listener starts", r.source.starts, 0)
	})
}

const commentScoreConfig = `{"schema":"doorman.config.v1","hosts":{"github.com":{"reviewers":[` +
	`{"name":"score_bot","mode":"comment_score","actor_type":"Bot","database_id":4242,` +
	`"score_block_regex":"sha=(?P<sha>[0-9a-f]{40}) score=(?P<score>[0-9.]+)","min_score":85}]}}}`

func addCommentScore(p *config.EffectivePolicy) {
	p.HostPolicy.Reviewers = []config.ReviewerRule{{Name: "score_bot", Mode: config.ReviewerModeCommentScore}}
}

func TestWaitEventsAndCommentScore(t *testing.T) {
	t.Parallel()

	t.Run("a user reviewer starts nothing", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.config(commentScoreConfig)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "listener starts", r.source.starts)
		assertDurations(t, "sleeps", r.clk.sleeps, 30)
	})

	t.Run("a repository reviewer starts nothing", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.policy = addCommentScore
		r.pollState = changing(30*s, statePending, stateMerged)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "listener starts", r.source.starts)
	})

	t.Run("a read under such a policy is dropped", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.event(1 * s)
		r.step(4*s, false, func() bool {
			r.awaitRead()
			r.policy = addCommentScore
			r.send(r.reads.release, "answer")
			return true
		})
		r.wantExit(r.run(), eval.ExitMerged, 30)
		if got := r.reads.requests[0].CommentHighWater; got != nil {
			t.Errorf("read shares the comment high-water map: %v", got)
		}
	})

	t.Run("a policy that gains one stops further reads", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = func(at time.Duration) (prState, error) {
			switch at {
			case 30 * s:
				r.policy = addCommentScore
			case 60 * s:
				return stateMerged, nil
			}
			return statePending, nil
		}
		r.event(31 * s)
		r.wantExit(r.run(), eval.ExitMerged, 60)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 30, 29)
		if n := r.reads.count(); n != 0 {
			t.Errorf("reads = %d, want 0", n)
		}
	})
}

func TestWaitEventsSwitch(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		config  string
		unset   func(*Dependencies)
		started bool
	}{
		{name: "config absent", started: true},
		{name: "key absent", config: `{"schema":"doorman.config.v1"}`, started: true},
		{name: "on", config: `{"schema":"doorman.config.v1","events":{"enabled":true}}`, started: true},
		{name: "off", config: `{"schema":"doorman.config.v1","events":{"enabled":false}}`},
		{name: "no source", unset: func(d *Dependencies) { d.EventSource = nil }},
		{name: "no fetcher factory", unset: func(d *Dependencies) { d.EventFetcherFactory = nil }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWaitRig(t)
			if tc.config != "" {
				r.config(tc.config)
			}
			if tc.unset != nil {
				tc.unset(&r.deps)
			}
			r.pollState = changing(60*s, statePending, stateMerged)
			r.wantExit(r.run(), eval.ExitMerged, 60)
			assertDurations(t, "sleeps", r.clk.sleeps, 30, 30)
			starts, factories := 0, 0
			if tc.started {
				starts, factories = 1, 1
			}
			if len(r.source.starts) != starts || r.factoryCalls != factories {
				t.Errorf("starts = %d, factory calls = %d, want %d and %d", len(r.source.starts), r.factoryCalls, starts, factories)
			}
			if r.stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", r.stderr.String())
			}
		})
	}

	t.Run("bad value", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.config(`{"schema":"doorman.config.v1","events":{"enabled":"yes"}}`)
		if code := r.run(); code != ExitPolicyError || r.stdout.Len() != 0 {
			t.Errorf("exit = %d, stdout = %q, want %d and nothing", code, r.stdout.String(), ExitPolicyError)
		}
		assertDurations(t, "listener starts", r.source.starts)
	})

	t.Run("a factory that fails leaves the wait polling", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.deps.EventFetcherFactory = func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
			return nil, nil, errors.New("no fetcher")
		}
		r.pollState = changing(30*s, statePending, stateMerged)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		if want := "doorman wait: events unavailable (stream_died); polling\n"; r.stderr.String() != want {
			t.Errorf("stderr = %q, want %q", r.stderr.String(), want)
		}
		assertDurations(t, "listener starts", r.source.starts)
	})

	t.Run("only DefaultDependencies sets the seams", func(t *testing.T) {
		t.Parallel()
		filled := Dependencies{}.withDefaults()
		if filled.EventSource != nil || filled.EventFetcherFactory != nil {
			t.Error("withDefaults filled an event seam")
		}
		def := DefaultDependencies("1.0.0-test")
		if _, ok := def.EventSource.(interface{ ShutdownForExit() }); !ok {
			t.Error("default event source cannot be shut down")
		}
		r := newWaitRig(t)
		fetcher, closeFetcher, err := def.EventFetcherFactory(FetcherOptions{HomeDir: r.home, Budget: r.budget()})
		if err != nil || fetcher == nil || closeFetcher == nil {
			t.Fatalf("EventFetcherFactory: (%v, %v)", fetcher, err)
		}
		// The limit is private, and using a default supervisor would run the
		// installed gh, so it is read by reflection.
		slots := func(supervisor reflect.Value) int64 {
			return supervisor.Elem().FieldByName("maxActiveGH").Int()
		}
		if n := slots(reflect.ValueOf(def.EventSource)); n != 1 {
			t.Errorf("listener slots = %d, want 1", n)
		}
		runner := reflect.ValueOf(fetcher).Elem().FieldByName("runner").Elem()
		if n := slots(runner); n != 1 {
			t.Errorf("event read slots = %d, want 1", n)
		}
		closeFetcher()
	})
}

// steppingSource steps the clock back while its listener starts.
type steppingSource struct {
	*fakeSource
	by time.Duration
}

func (f steppingSource) Start(ctx context.Context, args []string) (ghexec.Stream, error) {
	f.clk.stepBack(f.by)
	return f.fakeSource.Start(ctx, args)
}

func TestWaitEventSleepAndTheClock(t *testing.T) {
	t.Parallel()

	// mergedOnSecondPoll goes by count, as a stepped clock upsets elapsed times.
	mergedOnSecondPoll := func() func(time.Duration) (prState, error) {
		polls := 0
		return func(time.Duration) (prState, error) {
			polls++
			if polls == 1 {
				return statePending, nil
			}
			return stateMerged, nil
		}
	}

	t.Run("a clock stepped back does not stretch a cut sleep", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = mergedOnSecondPoll()
		r.step(1*s, true, func() bool {
			r.clk.stepBack(10 * time.Minute)
			// Another line 10s on, in the stepped clock's time.
			r.event(r.clk.elapsed() + 10*s)
			r.source.current().lines <- []byte(wakeLine)
			return true
		})
		if code := r.run(); code != eval.ExitMerged {
			t.Fatalf("exit = %d, want %d (stderr=%q)", code, eval.ExitMerged, r.stderr.String())
		}
		// The second cut leaves what remains of the 30s, not all of it again.
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 27, 20)
	})

	t.Run("nor one stepped back at a later cut", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = mergedOnSecondPoll()
		r.event(10 * s)
		r.step(20*s, true, func() bool {
			r.clk.stepBack(10 * time.Minute)
			r.source.current().lines <- []byte(wakeLine)
			return true
		})
		if code := r.run(); code != eval.ExitMerged {
			t.Fatalf("exit = %d, want %d (stderr=%q)", code, eval.ExitMerged, r.stderr.String())
		}
		// 17s were left when the sleep cut at 20s began, at 13s.
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 17, 17)
	})

	t.Run("nor one stepped back while the listener starts", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = mergedOnSecondPoll()
		r.deps.EventSource = steppingSource{fakeSource: r.source, by: 10 * time.Minute}
		if code := r.run(); code != eval.ExitMerged {
			t.Fatalf("exit = %d, want %d (stderr=%q)", code, eval.ExitMerged, r.stderr.String())
		}
		assertDurations(t, "sleeps", r.clk.sleeps, 30)
	})

	t.Run("a timer that fires just short still ends the sleep", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = mergedOnSecondPoll()
		r.clk.short = time.Millisecond
		r.wantExit(r.run(), eval.ExitMerged, 29)
		assertDurations(t, "sleeps", r.clk.sleeps, 30)
	})
}

func TestWaitEventListener(t *testing.T) {
	t.Parallel()

	t.Run("starts after a poll with something to wait for", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "listener starts", r.source.starts, 0)
		want := events.ListenArgs("https://github.com/owner/repo/pull/42")
		if !slices.Equal(r.source.args, want) {
			t.Errorf("args = %v, want %v", r.source.args, want)
		}
	})

	for name, tc := range map[string]struct {
		state  prState
		code   int
		waited int64
	}{
		"not for a settled wait":       {stateMerged, eval.ExitMerged, 0},
		"not while confirming a green": {stateGreen, ExitOK, 60},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWaitRig(t)
			r.pollState = always(tc.state)
			r.wantExit(r.run(), tc.code, tc.waited)
			assertDurations(t, "listener starts", r.source.starts)
		})
	}

	t.Run("a new lease 60s or more after the last start", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(150*s, statePending, stateMerged)
		r.exit(10*s, 8, "")
		r.exit(130*s, 8, "")
		r.wantExit(r.run(), eval.ExitMerged, 150)
		assertDurations(t, "listener starts", r.source.starts, 0, 60, 130)
		assertDurations(t, "polls", r.pollAt, 0, 30, 60, 90, 120, 150)
		if r.stderr.Len() != 0 {
			t.Errorf("stderr = %q, want nothing", r.stderr.String())
		}
	})

	t.Run("none in a cool-down", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(130*s, statePending, stateMerged)
		r.coolDown(61*s, 100*s)
		r.exit(62*s, 8, "")
		r.wantExit(r.run(), eval.ExitMerged, 130)
		assertDurations(t, "listener starts", r.source.starts, 0, 100)
	})

	t.Run("junk lines never wake", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.line(1*s, "junk")
		r.line(2*s, `{"type":"com.github.pull_request.unknown.v1"}`)
		r.line(3*s, `["com.github.pull_request.state.changed.v1"]`)
		r.line(4*s, `{"Type":"com.github.pull_request.state.changed.v1"}`)
		r.line(5*s, strings.Repeat("x", 1<<16))
		r.wantExit(r.run(), eval.ExitMerged, 30)
		assertDurations(t, "sleeps", r.clk.sleeps, 30)
		if n := r.reads.count(); n != 0 {
			t.Errorf("reads = %d, want 0", n)
		}
	})

	for line, wakes := range map[string]bool{wakeLine: true, "junk": false} {
		t.Run("a line still buffered at exit, wakes="+strconv.FormatBool(wakes), func(t *testing.T) {
			t.Parallel()
			st := &fakeStream{lines: make(chan []byte, 1), done: make(chan struct{})}
			st.lines <- []byte(line)
			close(st.lines)
			st.end(8, "")
			w := &waitEvents{stream: st, lines: st.lines, done: st.done, stopListener: func() {}}
			w.lease.Started(time.Unix(rigStart, 0))
			w.listenerExited(time.Unix(rigStart, 0))
			if w.woken != wakes || w.off || w.stream != nil || w.lines != nil || w.done != nil {
				t.Errorf("woken = %v, off = %v, stream = %v", w.woken, w.off, w.stream)
			}
		})
	}
}

func TestWaitEventsFallBack(t *testing.T) {
	t.Parallel()

	fixture := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "events", "testdata", name))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		return string(raw)
	}
	cases := []struct {
		word   string
		status int
		stderr string
	}{
		{"not_enabled", 1, fixture("from-source-not-enabled.stderr.txt")},
		{"limit", 1, fixture("from-source-limit.stderr.txt")},
		{"deleted", 1, fixture("from-source-deleted.stderr.txt")},
		{"auth", 4, fixture("from-source-auth-none.stderr.txt")},
		{"stream_died", 1, "boom"},
		{"stream_died", -1, ""},
	}

	for _, tc := range cases {
		t.Run(tc.word+"/"+strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			r := newWaitRig(t)
			r.pollState = changing(150*s, statePending, stateMerged)
			// The event before the exit is not read once events are off.
			r.event(1 * s)
			r.step(2*s, true, func() bool {
				if r.stderr.Len() != 0 {
					t.Errorf("stderr before the child exited: %q", r.stderr.String())
				}
				return false
			})
			r.exit(2*s, tc.status, tc.stderr)
			r.wantExit(r.run(), eval.ExitMerged, 150)
			want := fmt.Sprintf("doorman wait: events unavailable (%s); polling\n", tc.word)
			if r.stderr.String() != want {
				t.Errorf("stderr = %q, want %q", r.stderr.String(), want)
			}
			assertDurations(t, "listener starts", r.source.starts, 0)
			assertDurations(t, "polls", r.pollAt, 0, 30, 60, 90, 120, 150)
			assertDurations(t, "sleeps", r.clk.sleeps, 30, 3, 28, 30, 30, 30, 30)
		})
	}

	t.Run("lines closing ahead of the exit", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.pollState = changing(30*s, statePending, stateMerged)
		r.step(1*s, true, func() bool {
			close(r.source.current().lines)
			return false
		})
		r.step(2*s, true, func() bool {
			r.source.current().end(1, "boom")
			return true
		})
		r.wantExit(r.run(), eval.ExitMerged, 30)
		if !strings.Contains(r.stderr.String(), "(stream_died)") {
			t.Errorf("stderr = %q", r.stderr.String())
		}
	})

	t.Run("a failed start", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.source.startErr = ghexec.ErrGHNotFound
		r.pollState = changing(150*s, statePending, stateMerged)
		r.wantExit(r.run(), eval.ExitMerged, 150)
		if want := "doorman wait: events unavailable (stream_died); polling\n"; r.stderr.String() != want {
			t.Errorf("stderr = %q, want %q", r.stderr.String(), want)
		}
		assertDurations(t, "listener starts", r.source.starts, 0)
		assertDurations(t, "sleeps", r.clk.sleeps, 30, 30, 30, 30, 30)
	})

	t.Run("a start the wait cancelled says nothing", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.source.onStart = func(ctx context.Context) error {
			r.signal <- syscall.SIGINT
			<-ctx.Done()
			return ctx.Err()
		}
		if code := r.run(); code != ExitSIGINT {
			t.Fatalf("exit = %d, want %d", code, ExitSIGINT)
		}
		if r.stderr.Len() != 0 || r.stdout.Len() != 0 {
			t.Errorf("stdout = %q, stderr = %q, want nothing", r.stdout.String(), r.stderr.String())
		}
	})

	t.Run("a signal mid-sleep prints nothing", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.event(1 * s)
		r.hang(4 * s)
		r.step(5*s, true, func() bool {
			r.signal <- syscall.SIGTERM
			return true
		})
		if code := r.run(); code != ExitSIGTERM {
			t.Fatalf("exit = %d, want %d", code, ExitSIGTERM)
		}
		if r.stderr.Len() != 0 || r.stdout.Len() != 0 {
			t.Errorf("stdout = %q, stderr = %q, want nothing", r.stdout.String(), r.stderr.String())
		}
		if r.source.shutdowns != 1 || r.readsClosed != 1 {
			t.Errorf("shutdowns = %d and %d, want 1 and 1", r.source.shutdowns, r.readsClosed)
		}
	})

	t.Run("an event verdict that cannot be written", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		r.event(1 * s)
		r.read(4 * s)
		var stderr bytes.Buffer
		if code := Run(waitArgs(), failingWriter{}, &stderr, r.deps); code != ExitPolicyError {
			t.Fatalf("exit = %d, want %d", code, ExitPolicyError)
		}
		if !strings.Contains(stderr.String(), "write verdict") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWaitEventsNeverLater(t *testing.T) {
	t.Parallel()

	type change struct {
		at    time.Duration
		state prState
	}
	cases := []struct {
		name    string
		config  string
		args    []string
		changes []change
		code    int
		earlier bool
	}{
		{name: "green inside the grace window", changes: []change{{10 * s, stateGreen}}, code: ExitOK},
		{name: "green at 20s under a 65s time-out", args: []string{"--timeout", "65s"}, changes: []change{{20 * s, stateGreen}}, code: ExitOK},
		{name: "withheld failure then the final one", changes: []change{{10 * s, stateFailedPending}, {40 * s, stateFailed}}, code: eval.ExitCIFailed, earlier: true},
		{name: "green then merged", args: []string{"--phase", "merge"}, changes: []change{{10 * s, stateGreen}, {40 * s, stateMerged}}, code: eval.ExitMerged, earlier: true},
		{name: "failure", args: []string{"--phase", "merge"}, changes: []change{{10 * s, stateFailed}}, code: eval.ExitCIFailed, earlier: true},
		{name: "changes requested", changes: []change{{40 * s, stateChanges}}, code: eval.ExitChangesRequested, earlier: true},
		{name: "conflict under back-off", changes: []change{{220 * s, stateConflict}}, code: eval.ExitConflict, earlier: true},
		{name: "never settles", args: []string{"--timeout", "90s"}, changes: []change{{20 * s, statePending}}, code: ExitTimeout},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := func(now time.Duration) (prState, error) {
				current := statePending
				for _, c := range tc.changes {
					if now >= c.at {
						current = c.state
					}
				}
				return current, nil
			}
			run := func(withEvents bool) *waitRig {
				r := newWaitRig(t)
				jitter, next := []float64{0.5, 0.1, 0.9, 0.3, 0.7}, 0
				r.deps.RandFloat64 = func() float64 {
					next++
					return jitter[(next-1)%len(jitter)]
				}
				r.pollState, r.readState = state, state
				if !withEvents {
					r.deps.EventSource = nil
				}
				return r
			}
			polled := run(false)
			if code := polled.run(tc.args...); code != tc.code {
				t.Fatalf("polling exit = %d, want %d (%s)", code, tc.code, polled.stderr.String())
			}
			woken := run(true)
			last := polled.verdict().WaitedSeconds
			for _, c := range tc.changes {
				if int64((c.at+eventReadDelay)/time.Second) > last {
					continue
				}
				woken.event(c.at)
				woken.read(c.at + eventReadDelay)
			}
			if code := woken.run(tc.args...); code != tc.code {
				t.Fatalf("event exit = %d, want %d (%s)", code, tc.code, woken.stderr.String())
			}

			early, plain := woken.verdict(), polled.verdict()
			if n := len(woken.pollAt); n > len(polled.pollAt) || !slices.Equal(woken.pollAt, polled.pollAt[:n]) {
				t.Errorf("polls moved: %v, polling only %v", woken.pollAt, polled.pollAt)
			}
			if tc.earlier {
				if early.WaitedSeconds >= plain.WaitedSeconds || !endsWaitEarly(early.Outcome) || early.Outcome != plain.Outcome {
					t.Errorf("verdict %q at %ds, polling %q at %ds", early.Outcome, early.WaitedSeconds, plain.Outcome, plain.WaitedSeconds)
				}
			} else if woken.stdout.String() != polled.stdout.String() {
				t.Errorf("verdict changed:\n%s\n%s", woken.stdout.String(), polled.stdout.String())
			}
		})
	}
}

// childRig runs the event side on real supervisors over a fake gh. Its listener
// prints one event and hangs, and so does its read.
type childRig struct {
	*waitRig
	dir        string
	signals    signalRecorder
	listener   *ghexec.Supervisor
	readSup    *ghexec.Supervisor
	listenGate *os.File
	readGate   *os.File
	entered    *os.File
}

type signalRecorder struct {
	mu   sync.Mutex
	sent int
}

func (s *signalRecorder) signal(pid int, group bool, sig syscall.Signal) error {
	s.mu.Lock()
	s.sent++
	s.mu.Unlock()
	if group {
		pid = -pid
	}
	return syscall.Kill(pid, sig)
}

func (s *signalRecorder) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

type runnerReads struct {
	*fakeFetcher
	read func(ctx context.Context) (github.FetchResult, error)
}

func (f runnerReads) FetchPRSnapshot(ctx context.Context, _ github.FetchRequest) (github.FetchResult, error) {
	return f.read(ctx)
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

func newChildRig(t *testing.T, token bool, listenBody string) *childRig {
	t.Helper()
	c := &childRig{waitRig: newWaitRig(t), dir: t.TempDir()}
	fifo := func(name string) *os.File {
		path := filepath.Join(c.dir, name)
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open fifo: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	c.listenGate, c.readGate, c.entered = fifo("listen"), fifo("read"), fifo("entered")

	if listenBody == "" {
		listenBody = `read x < "$dir/listen"`
	}
	script := fmt.Sprintf("#!/bin/sh\ndir='%s'\n"+
		"if [ \"$1\" = event ]; then\n  echo $$ > \"$dir/listen.pid\"\n  printf '%%s\\n' '%s'\n  %s\n"+
		"else\n  echo $$ > \"$dir/read.pid\"\n  echo in > \"$dir/entered\"\n  read x < \"$dir/read\"\nfi\n",
		c.dir, wakeLine, listenBody)
	gh := filepath.Join(c.dir, "gh")
	writeExecutable(t, gh, script)

	supervisor := func() *ghexec.Supervisor {
		env := map[string]string{}
		if token {
			env["GH_TOKEN"] = "tok_test"
		}
		sup := ghexec.NewSupervisor(ghexec.Options{
			GHBinary:        gh,
			HomeDir:         c.home,
			AmbientEnv:      env,
			MaxActiveGH:     1,
			CallerTimeout:   time.Hour,
			DescendantGrace: time.Hour,
			KillGrace:       time.Hour,
			SignalProcess:   c.signals.signal,
		})
		t.Cleanup(sup.Close)
		return sup
	}
	c.listener, c.readSup = supervisor(), supervisor()
	c.deps.EventSource = c.listener
	c.deps.EventFetcherFactory = func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
		return runnerReads{fakeFetcher: &fakeFetcher{}, read: func(ctx context.Context) (github.FetchResult, error) {
			if _, err := c.readSup.Run(ctx, []string{"api"}); err != nil {
				return github.FetchResult{}, err
			}
			req := github.FetchRequest{Owner: "owner", Repo: "repo", PR: 42, UserConfig: config.DefaultUserConfig()}
			return makeGreenFetchResult(t, req, stateMerged), nil
		}}, c.readSup.ShutdownForExit, nil
	}
	return c
}

// awaitHungChildren waits for the listener's event to cut the sleep and for the
// read child to hang.
func (c *childRig) awaitHungChildren() {
	c.step(1*s, true, c.clk.awaitCut)
	c.step(4*s, false, func() bool {
		got := make(chan error, 1)
		go func() {
			_, err := c.entered.Read(make([]byte, 16))
			got <- err
		}()
		select {
		case err := <-got:
			if err != nil {
				c.t.Errorf("await read child: %v", err)
			}
		case <-time.After(rigFailsafe):
			c.t.Error("read child did not start")
		}
		return false
	})
}

// finishRun is run with a bound on the exit.
func (c *childRig) finishRun(extra ...string) int {
	c.t.Helper()
	code := make(chan int, 1)
	go func() { code <- c.run(extra...) }()
	select {
	case got := <-code:
		return got
	case <-time.After(rigFailsafe):
		c.t.Fatal("wait did not exit")
		return 0
	}
}

func (c *childRig) pid(name string) int {
	c.t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, name+".pid"))
	if err != nil {
		c.t.Fatalf("read pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		c.t.Fatalf("pid %q: %v", raw, err)
	}
	return pid
}

func TestWaitEventsShutdown(t *testing.T) {
	t.Parallel()

	paths := []struct {
		name   string
		args   []string
		script func(c *childRig)
		code   int
		silent bool
	}{
		{name: "event verdict", code: eval.ExitMerged, script: func(c *childRig) {
			c.step(5*s, true, func() bool {
				if _, err := c.readGate.WriteString("go\n"); err != nil {
					c.t.Errorf("release read: %v", err)
				}
				return true
			})
		}},
		{name: "poll verdict", code: eval.ExitMerged, script: func(c *childRig) {
			c.pollState = changing(30*s, statePending, stateMerged)
		}},
		{name: "time-out", code: ExitTimeout, args: []string{"--timeout", "20s"}},
		{name: "signal", code: ExitSIGINT, silent: true, script: func(c *childRig) {
			c.step(5*s, true, func() bool {
				c.signal <- syscall.SIGINT
				return true
			})
		}},
		{name: "permanent incomplete", code: ExitIncompleteSnapshot, script: func(c *childRig) {
			c.pollState = func(at time.Duration) (prState, error) {
				if at == 0 {
					return statePending, nil
				}
				return nil, github.ErrPermanentIncomplete
			}
		}},
		{name: "auth error", code: ExitPolicyError, silent: true, script: func(c *childRig) {
			c.pollState = func(at time.Duration) (prState, error) {
				if at == 0 {
					return statePending, nil
				}
				return nil, budget.ErrAuthOrNotFound
			}
		}},
	}

	for _, mode := range []string{"stored", "token"} {
		for _, path := range paths {
			t.Run(mode+"/"+path.name, func(t *testing.T) {
				t.Parallel()
				token := mode == "token"
				c := newChildRig(t, token, "")
				c.awaitHungChildren()
				if path.script != nil {
					path.script(c)
				}
				if code := c.finishRun(path.args...); code != path.code {
					t.Fatalf("exit = %d, want %d (stderr=%q)", code, path.code, c.stderr.String())
				}
				if got := c.stdout.Len() == 0; got != path.silent {
					t.Errorf("stdout = %q, want silent %v", c.stdout.String(), path.silent)
				}
				children := []string{"listen", "read"}
				if path.name == "event verdict" {
					children = []string{"listen"}
				}
				for _, child := range children {
					err := syscall.Kill(c.pid(child), 0)
					if token && !errors.Is(err, syscall.ESRCH) {
						t.Errorf("%s child was not reaped: %v", child, err)
					}
					if !token && err != nil {
						t.Errorf("stored-auth %s child is gone: %v", child, err)
					}
				}
				if !token && c.signals.count() != 0 {
					t.Errorf("stored-auth children were signalled %d times", c.signals.count())
				}
			})
		}
	}

	t.Run("a reaped token child whose descendant holds a pipe", func(t *testing.T) {
		t.Parallel()
		c := newChildRig(t, true, `(read x < "$dir/listen") & exit 8`)
		t.Cleanup(func() { _, _ = c.listenGate.WriteString("go\n") })
		c.pollState = changing(30*s, statePending, stateMerged)
		c.step(1*s, true, c.clk.awaitCut)
		c.step(2*s, false, func() bool {
			for deadline := time.Now().Add(rigFailsafe); c.listener.Stats().ActiveGHSlots != 0; runtime.Gosched() {
				if time.Now().After(deadline) {
					c.t.Error("listener child was not reaped")
					break
				}
			}
			return false
		})
		// The read child is released at once, so only the listener is held.
		c.step(4*s, false, func() bool {
			_, _ = c.readGate.WriteString("go\n")
			return true
		})
		if code := c.finishRun(); code != eval.ExitMerged {
			t.Fatalf("exit = %d, want %d", code, eval.ExitMerged)
		}
	})

	t.Run("with the cool-down lock held by another process", func(t *testing.T) {
		t.Parallel()
		r := newWaitRig(t)
		store := r.budget()
		lock, err := os.OpenFile(filepath.Join(filepath.Dir(store.BudgetPath()), "budget-github.com.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("open lock: %v", err)
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatalf("flock: %v", err)
		}
		entered, written := make(chan struct{}), make(chan error, 1)
		t.Cleanup(func() {
			_ = lock.Close()
			select {
			case <-written:
			case <-time.After(rigFailsafe):
				t.Error("cool-down write never returned")
			}
		})
		r.deps.EventFetcherFactory = func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
			return runnerReads{fakeFetcher: &fakeFetcher{}, read: func(context.Context) (github.FetchResult, error) {
				close(entered)
				_, err := store.RecordCooldown(rigStart+60, "http_429", rigStart)
				written <- err
				return github.FetchResult{}, budget.ErrRateLimited
			}}, nil, nil
		}
		r.pollState = changing(30*s, statePending, stateMerged)
		r.event(1 * s)
		r.step(4*s, false, func() bool {
			select {
			case <-entered:
			case <-time.After(rigFailsafe):
				t.Error("no event read")
			}
			return false
		})
		done := make(chan int, 1)
		go func() { done <- r.run() }()
		select {
		case code := <-done:
			r.wantExit(code, eval.ExitMerged, 30)
		case <-time.After(rigFailsafe):
			t.Fatal("wait did not exit")
		}
		select {
		case <-written:
			t.Error("the write did not block on the lock")
			written <- nil
		default:
		}
	})
}

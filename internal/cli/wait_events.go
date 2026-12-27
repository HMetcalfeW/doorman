package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/HMetcalfeW/doorman/internal/budget"
	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/eval"
	"github.com/HMetcalfeW/doorman/internal/events"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

const (
	eventReadDelay   = 3 * time.Second
	eventReadSpacing = 10 * time.Second
	// eventReadMinLeft is the least sleep a read is worth starting in.
	eventReadMinLeft = 3 * time.Second
	eventReadLimit   = 20

	unavailableLine = "doorman wait: events unavailable (%s); polling\n"
)

// waitEvents lets pull request events end a wait before its next poll. It reads
// no poll state and moves no poll. A nil *waitEvents is events switched off.
type waitEvents struct {
	clock      Clock
	budget     *budget.Store
	source     events.Source
	listenArgs []string

	fetcher      github.SnapshotFetcher
	closeFetcher func()
	request      github.FetchRequest
	startTime    time.Time
	stdout       io.Writer
	stderr       io.Writer

	lease events.Lease
	// armed is set by the first poll that leaves something to wait for.
	armed bool
	// scoring is set while the policy scores comments: evaluation then depends
	// on the comments earlier polls saw, which an event read does not have.
	scoring bool
	off     bool

	stream       ghexec.Stream
	lines        <-chan []byte
	done         <-chan struct{}
	stopListener context.CancelFunc

	woken    bool
	wokenAt  time.Time
	reads    int
	lastRead time.Time
	limited  bool
	result   <-chan eventRead
	stopRead context.CancelFunc
}

type eventRead struct {
	res github.FetchResult
	err error
}

// sleepNews is what happened during one sleep.
type sleepNews struct {
	woke        bool
	linesClosed bool
	exited      bool
	read        *eventRead
}

// newWaitEvents returns nil, which leaves the wait polling only, when events are
// switched off or either seam is unset.
func newWaitEvents(
	deps Dependencies,
	opts FetcherOptions,
	request github.FetchRequest,
	startTime time.Time,
	stdout, stderr io.Writer,
) *waitEvents {
	if !request.UserConfig.Events.Enabled || deps.EventSource == nil || deps.EventFetcherFactory == nil {
		return nil
	}
	fetcher, closeFetcher, err := deps.EventFetcherFactory(opts)
	if err != nil {
		fmt.Fprintf(stderr, unavailableLine, events.WordStreamDied)
		return nil
	}
	// A cancelled read can outlive its sleep, so it must not share the map the
	// loop writes.
	request.CommentHighWater = nil
	prURL := "https://github.com/" + request.Owner + "/" + request.Repo + "/pull/" + strconv.Itoa(request.PR)
	return &waitEvents{
		clock:        deps.Clock,
		budget:       opts.Budget,
		source:       deps.EventSource,
		listenArgs:   events.ListenArgs(prURL),
		fetcher:      fetcher,
		closeFetcher: closeFetcher,
		request:      request,
		startTime:    startTime,
		stdout:       stdout,
		stderr:       stderr,
	}
}

// stop cancels the read and the listener and shuts their supervisors down. It
// joins no read: one can be blocked on the cool-down file's lock.
func (w *waitEvents) stop() {
	if w == nil {
		return
	}
	w.endRead()
	if w.stopListener != nil {
		w.stopListener()
	}
	if w.closeFetcher != nil {
		w.closeFetcher()
	}
	if source, ok := w.source.(interface{ ShutdownForExit() }); ok {
		source.ShutdownForExit()
	}
}

// beforePoll drops the wakes the coming poll answers.
func (w *waitEvents) beforePoll() {
	if w == nil {
		return
	}
	w.woken = false
	for n := len(w.lines); n > 0; n-- {
		<-w.lines
	}
}

// notePending takes in a poll that found the pull request pending.
func (w *waitEvents) notePending(policy config.EffectivePolicy, stageB eval.StageBResult) {
	if w == nil {
		return
	}
	w.scoring = scoresComments(policy)
	if !stageB.Settling {
		w.armed = true
	}
}

// pause is the poll sleep with events on. It returns 0 once end is reached or
// ctx is cancelled, or the exit code of a verdict an event read found.
func (w *waitEvents) pause(ctx context.Context, end, deadline time.Time) int {
	defer w.endRead()
	left := end.Sub(w.clock.Now().UTC())
	for ctx.Err() == nil {
		now := w.clock.Now().UTC()
		// end is a wall time, so a clock stepped back would stretch the sleep.
		if end.Sub(now) > left {
			end = now.Add(left)
		}
		if !now.Before(end) {
			break
		}
		left = end.Sub(now)
		w.startListener(ctx, now)
		until := w.startRead(ctx, now, end)
		// Starting either takes time, in which the clock can step back too.
		news, expired := w.sleep(ctx, min(until.Sub(w.clock.Now().UTC()), left))
		if ctx.Err() != nil {
			break
		}
		// The timer's own answer counts: the wall clock may read just short.
		over := expired && until.Equal(end)
		if code := w.handle(news, over, end, deadline); code != 0 {
			return code
		}
		if over {
			break
		}
	}
	return 0
}

// sleep sleeps for d, cut short by the first wake, read result or listener exit.
func (w *waitEvents) sleep(ctx context.Context, d time.Duration) (news sleepNews, expired bool) {
	sleepCtx, cut := context.WithCancel(ctx)
	defer cut()
	seen := make(chan sleepNews, 1)
	lines, done, result := w.lines, w.done, w.result
	go func() {
		seen <- watchSleep(sleepCtx, lines, done, result)
		cut()
	}()
	expired = w.clock.Sleep(sleepCtx, d) == nil
	cut()
	return <-seen, expired
}

func watchSleep(ctx context.Context, lines <-chan []byte, done <-chan struct{}, result <-chan eventRead) sleepNews {
	var news sleepNews
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				news.linesClosed, lines = true, nil
				continue
			}
			if !events.Wakes(line) {
				continue
			}
			news.woke = true
		case <-done:
			news.exited = true
		case read := <-result:
			news.read = &read
		case <-ctx.Done():
		}
		return news
	}
}

// handle acts on a sleep's news. over is true when the poll sleep ran out, which
// voids a read result that arrived with it.
func (w *waitEvents) handle(news sleepNews, over bool, end, deadline time.Time) int {
	now := w.clock.Now().UTC()
	if news.woke {
		w.wake(now)
	}
	if news.linesClosed {
		w.lines = nil
	}
	if news.exited {
		w.listenerExited(now)
	}
	if news.read == nil {
		return 0
	}
	w.endRead()
	if errors.Is(news.read.err, budget.ErrRateLimited) {
		w.limited = true
	}
	if over || !now.Before(end) || !now.Before(deadline) || news.read.err != nil {
		return 0
	}
	return w.judge(news.read.res, now)
}

// judge ends the wait if a read shows an outcome that a poll would report at
// once: it is evaluated against a blank settle state.
func (w *waitEvents) judge(res github.FetchResult, now time.Time) int {
	if w.scoring || scoresComments(res.Policy) {
		return 0
	}
	in := evalInputFor(w.request, res)
	var blank eval.StageBState
	stageB := blank.Observe(
		eval.EvaluateStageA(in), now.Unix(), w.startTime.Unix(),
		eval.StageBOptionsForPhase(res.Policy, w.request.Phase),
	)
	if !endsWaitEarly(stageB.Outcome) {
		return 0
	}
	waited := max(int64(now.Sub(w.startTime)/time.Second), 0)
	if err := writeVerdictJSON(w.stdout, eval.BuildVerdict(in, stageB, now.Unix(), waited)); err != nil {
		fmt.Fprintf(w.stderr, "doorman wait: write verdict: %v\n", err)
		return ExitPolicyError
	}
	return stageB.Outcome.ExitCode()
}

func endsWaitEarly(outcome eval.Outcome) bool {
	switch outcome {
	case eval.OutcomeMerged,
		eval.OutcomeMergedDifferentHead,
		eval.OutcomeClosed,
		eval.OutcomeStaleHead,
		eval.OutcomeConflict,
		eval.OutcomeChangesRequested,
		eval.OutcomeNeedsUpdate,
		eval.OutcomeAwaitingHuman,
		eval.OutcomeCIFailed:
		return true
	default:
		return false
	}
}

func scoresComments(policy config.EffectivePolicy) bool {
	return slices.ContainsFunc(policy.HostPolicy.Reviewers, func(r config.ReviewerRule) bool {
		return r.Mode == config.ReviewerModeCommentScore
	})
}

func (w *waitEvents) wake(now time.Time) {
	if !w.woken {
		w.woken, w.wokenAt = true, now
	}
}

func (w *waitEvents) mayRead() bool {
	return !w.off && !w.scoring && !w.limited && w.reads < eventReadLimit
}

func (w *waitEvents) coolingDown(now time.Time) bool {
	_, active, err := w.budget.CheckCooldown(now.Unix())
	return active || err != nil
}

// startRead starts the read a wake has made due. It returns when the sleep must
// stop: end, or earlier while a read waits out its delay.
func (w *waitEvents) startRead(ctx context.Context, now, end time.Time) time.Time {
	if !w.woken || w.result != nil || !w.mayRead() {
		return end
	}
	due := w.wokenAt.Add(eventReadDelay)
	if next := w.lastRead.Add(eventReadSpacing); w.reads > 0 && next.After(due) {
		due = next
	}
	start := now
	if due.After(start) {
		start = due
	}
	if end.Sub(start) < eventReadMinLeft {
		return end
	}
	if due.After(now) {
		return due
	}
	if w.coolingDown(now) {
		return end
	}

	readCtx, cancel := context.WithCancel(ctx)
	result := make(chan eventRead)
	fetcher, request := w.fetcher, w.request
	go func() {
		res, err := fetcher.FetchPRSnapshot(readCtx, request)
		select {
		case result <- eventRead{res: res, err: err}:
		case <-readCtx.Done():
		}
	}()
	w.woken = false
	w.reads++
	w.lastRead = now
	w.result, w.stopRead = result, cancel
	return end
}

func (w *waitEvents) endRead() {
	if w.stopRead != nil {
		w.stopRead()
	}
	w.result, w.stopRead = nil, nil
}

func (w *waitEvents) startListener(ctx context.Context, now time.Time) {
	if !w.armed || w.scoring || w.stream != nil {
		return
	}
	gate := events.Gate{CoolingDown: w.coolingDown(now), ReadAllowed: w.mayRead()}
	if !w.lease.MayStart(now, gate) {
		return
	}
	listenCtx, cancel := context.WithCancel(ctx)
	stream, err := w.source.Start(listenCtx, w.listenArgs)
	if err != nil {
		cancel()
		// A start the wait itself cancelled says nothing about events.
		if ctx.Err() == nil {
			if word, fellBack := w.lease.StartFailed(); fellBack {
				w.fallBack(word)
			}
		}
		return
	}
	w.lease.Started(now)
	w.stream, w.stopListener = stream, cancel
	w.lines, w.done = stream.Lines(), stream.Done()
}

func (w *waitEvents) listenerExited(now time.Time) {
	for n := len(w.lines); n > 0; n-- {
		if events.Wakes(<-w.lines) {
			w.wake(now)
		}
	}
	status, stderrTail := w.stream.Exit()
	w.stopListener()
	w.stream, w.stopListener, w.lines, w.done = nil, nil, nil, nil
	if word, fellBack := w.lease.Exited(status, stderrTail); fellBack {
		w.fallBack(word)
	}
}

func (w *waitEvents) fallBack(word events.Word) {
	w.off = true
	w.endRead()
	fmt.Fprintf(w.stderr, unavailableLine, word)
}

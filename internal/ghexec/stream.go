package ghexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"syscall"
)

const (
	maxStreamLineBytes   = 64 * 1024
	streamLineBuffer     = 16
	maxStreamStderrBytes = 8 * 1024
)

// Stream is a long-running gh child whose stdout is delivered line by line.
type Stream interface {
	// Lines delivers stdout lines without their newline. A line over 64 KiB, or
	// one that finds the buffer full, is dropped. It is closed once stdout has
	// been read to its end.
	Lines() <-chan []byte
	// Done is closed once the child has been reaped and both pipes drained.
	Done() <-chan struct{}
	// Exit returns the exit status, -1 if a signal ended the child, and the last
	// 8 KiB of stderr. Until Done is closed it returns -1 and nil.
	Exit() (status int, stderrTail []byte)
}

type stream struct {
	lines      chan []byte
	done       chan struct{}
	status     int
	stderrTail []byte
}

func (st *stream) Lines() <-chan []byte  { return st.lines }
func (st *stream) Done() <-chan struct{} { return st.done }

func (st *stream) Exit() (int, []byte) {
	select {
	case <-st.done:
		return st.status, bytes.Clone(st.stderrTail)
	default:
		return -1, nil
	}
}

// Start runs gh with args as a stream, with the environment, slots and pipe
// bounds of Run and no caller deadline. Cancelling ctx is the stop: a token-mode
// process group is signalled, while a stored-auth child is left to end on its
// own, because it may be refreshing the token.
func (s *Supervisor) Start(ctx context.Context, args []string) (Stream, error) {
	c, err := s.spawn(ctx, args)
	if err != nil {
		return nil, err
	}
	st := &stream{
		lines: make(chan []byte, streamLineBuffer),
		done:  make(chan struct{}),
	}
	go s.superviseStream(ctx, c, st)
	return st, nil
}

func (s *Supervisor) superviseStream(ctx context.Context, c *spawned, st *stream) {
	defer s.bgWG.Done()
	if c.hasToken {
		defer s.tokenWG.Done()
	}

	var tail tailBuffer
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		defer close(st.lines)
		deliverLines(c.stdout, st.lines)
	}()
	go func() {
		defer pipeWG.Done()
		_, _ = io.Copy(&tail, c.stderr)
	}()

	drainDone := make(chan struct{})
	go func() {
		pipeWG.Wait()
		c.closePipes()
		s.releaseDrainSlot()
		close(drainDone)
	}()

	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		s.reap(c, drainDone)
	}()

	s.stopStream(ctx, c, drainDone)
	<-reaped

	st.status = exitStatus(c.proc.waitErr)
	st.stderrTail = tail.buf
	close(st.done)
}

// stopStream applies the auth mode's stop rule until the child needs no further
// signal.
func (s *Supervisor) stopStream(ctx context.Context, c *spawned, drainDone <-chan struct{}) {
	if !c.hasToken {
		// ctx and exitCh are not watched: a signal could cut off a token refresh.
		select {
		case <-c.proc.waitDone:
		case <-s.stopCh:
			c.proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			c.closePipes()
		}
		return
	}
	select {
	case <-c.proc.waitDone:
		return
	case <-ctx.Done():
		c.proc.signalIfAlive(syscall.SIGTERM, s.signalFn)
	case <-s.exitCh:
	case <-s.stopCh:
	}
	s.reapDetached(c.proc, true, drainDone, nil, c.closePipes)
}

// deliverLines reads r to its end, so the child never blocks on stdout, and
// offers each line to out without blocking.
func deliverLines(r io.Reader, out chan<- []byte) {
	// One byte over the limit leaves room for the newline of a full-length line.
	br := bufio.NewReaderSize(r, maxStreamLineBytes+1)
	oversize := false
	for {
		part, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			oversize = true
			continue
		}
		if !oversize && len(part) > 0 {
			select {
			case out <- bytes.Clone(bytes.TrimSuffix(part, []byte("\n"))):
			default:
			}
		}
		oversize = false
		if err != nil {
			return
		}
	}
}

// tailBuffer keeps the last maxStreamStderrBytes written to it.
type tailBuffer struct {
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > maxStreamStderrBytes {
		p = p[len(p)-maxStreamStderrBytes:]
	}
	if over := len(t.buf) + len(p) - maxStreamStderrBytes; over > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[over:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

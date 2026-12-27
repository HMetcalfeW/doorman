// Package ghexec supervises bounded invocations of the user's gh CLI without
// reading credential files or interrupting in-flight stored-auth refreshes.
package ghexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultMaxActiveGH bounds concurrent gh child processes.
	DefaultMaxActiveGH = 2
	// DefaultMaxDrainSlots bounds concurrent pipe drain lifecycles including leaked descendants.
	DefaultMaxDrainSlots = 4
	// DefaultMaxCaptureBytes is the 4 MiB in-memory stdout capture limit.
	DefaultMaxCaptureBytes = 4 * 1024 * 1024
	// DefaultMaxStderrBytes bounds in-memory stderr capture while draining overflow.
	DefaultMaxStderrBytes = 256 * 1024
	// DefaultCallerTimeout is the per-invocation caller deadline before detaching or signaling.
	DefaultCallerTimeout = 30 * time.Second
	// DefaultDescendantGrace is the post-exit grace period before closing parent read FDs.
	DefaultDescendantGrace = 5 * time.Second
	// DefaultOuterReaperCeiling is the monotonic ceiling for detached stored-auth gh children.
	DefaultOuterReaperCeiling = 300 * time.Second
	// DefaultKillGrace is the delay between SIGTERM and SIGKILL.
	DefaultKillGrace = 2 * time.Second

	fixedPathEnv = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
)

var (
	// ErrGHNotFound indicates no executable gh binary was found in trusted locations.
	ErrGHNotFound = errors.New("gh binary not found")
	// ErrInsecureSupportDir indicates the doorman support directory failed ownership, symlink, or mode checks.
	ErrInsecureSupportDir = errors.New("insecure doorman support directory")
	// ErrInvalidEnv indicates a forwarded environment variable was invalid or relative.
	ErrInvalidEnv = errors.New("invalid gh environment")
	// ErrSlotsExhausted indicates active gh or pipe drain slots are full.
	ErrSlotsExhausted = errors.New("gh supervisor slots exhausted")
	// ErrResponseOversize indicates gh stdout exceeded the configured capture limit.
	ErrResponseOversize = errors.New("gh response exceeds capture limit")
	// ErrTimedOut indicates the caller deadline elapsed before gh completed.
	ErrTimedOut = errors.New("gh invocation timed out")
)

// ExitError reports a non-zero exit status from gh. Stderr is retained on the
// struct strictly for in-process classification and never embedded in Error().
type ExitError struct {
	ExitCode int
	Stderr   []byte
}

// Error implements the error interface without echoing untrusted stderr prose.
func (e *ExitError) Error() string {
	return fmt.Sprintf("gh exited with status %d", e.ExitCode)
}

// Result holds bounded stdout/stderr output and exit status from one gh call.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Oversize bool
}

// Runner executes a gh subcommand with bounded supervision.
type Runner interface {
	Run(ctx context.Context, args []string) (Result, error)
}

// Timer abstracts time.Timer for deterministic tests without wall-clock sleeps.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// Clock abstracts time sources and timers for Supervisor.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

type realClock struct{}

type realTimer struct {
	t *time.Timer
}

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop() bool          { return r.t.Stop() }

func (realClock) Now() time.Time                 { return time.Now() }
func (realClock) NewTimer(d time.Duration) Timer { return realTimer{t: time.NewTimer(d)} }

// Options configures a Supervisor instance.
type Options struct {
	GHBinary           string
	HomeDir            string
	SupportDir         string
	AmbientEnv         map[string]string
	MaxActiveGH        int
	MaxDrainSlots      int
	MaxCaptureBytes    int
	MaxStderrBytes     int
	CallerTimeout      time.Duration
	DescendantGrace    time.Duration
	OuterReaperCeiling time.Duration
	KillGrace          time.Duration
	Clock              Clock
	Stat               func(string) (os.FileInfo, error)
	SignalProcess      func(pid int, processGroup bool, sig syscall.Signal) error
}

// Stats reports current supervisor resource usage and active child PIDs.
type Stats struct {
	ActiveGHSlots    int
	ActiveDrainSlots int
	ActivePIDs       []int
}

type childProc struct {
	mu           sync.Mutex
	pid          int
	processGroup bool
	reaped       bool
	waitErr      error
	waitDone     chan struct{}
}

func (p *childProc) markReaped(err error) {
	p.mu.Lock()
	p.reaped = true
	p.waitErr = err
	p.mu.Unlock()
	close(p.waitDone)
}

func (p *childProc) signalIfAlive(sig syscall.Signal, fn func(int, bool, syscall.Signal) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reaped {
		return
	}
	_ = fn(p.pid, p.processGroup, sig)
}

// Supervisor runs gh subprocesses under strict environment allowlisting,
// dual slot bounds, bounded draining pipe capture, and stored-auth-safe reaping.
type Supervisor struct {
	ghBinary           string
	homeDir            string
	supportDir         string
	ambientEnv         map[string]string
	maxActiveGH        int
	maxDrainSlots      int
	maxCaptureBytes    int
	maxStderrBytes     int
	callerTimeout      time.Duration
	descendantGrace    time.Duration
	outerReaperCeiling time.Duration
	killGrace          time.Duration
	clock              Clock
	statFn             func(string) (os.FileInfo, error)
	signalFn           func(pid int, processGroup bool, sig syscall.Signal) error

	mu          sync.Mutex
	activeGH    int
	activeDrain int
	activePIDs  map[int]struct{}
	closed      bool
	exiting     bool
	stopCh      chan struct{}
	exitCh      chan struct{}
	bgWG        sync.WaitGroup
	tokenWG     sync.WaitGroup
}

// NewSupervisor constructs a Supervisor with safe production defaults for any unset option.
func NewSupervisor(opts Options) *Supervisor {
	if opts.MaxActiveGH <= 0 {
		opts.MaxActiveGH = DefaultMaxActiveGH
	}
	if opts.MaxDrainSlots <= 0 {
		opts.MaxDrainSlots = DefaultMaxDrainSlots
	}
	if opts.MaxCaptureBytes <= 0 {
		opts.MaxCaptureBytes = DefaultMaxCaptureBytes
	}
	if opts.MaxStderrBytes <= 0 {
		opts.MaxStderrBytes = DefaultMaxStderrBytes
	}
	if opts.CallerTimeout <= 0 {
		opts.CallerTimeout = DefaultCallerTimeout
	}
	if opts.DescendantGrace <= 0 {
		opts.DescendantGrace = DefaultDescendantGrace
	}
	if opts.OuterReaperCeiling <= 0 {
		opts.OuterReaperCeiling = DefaultOuterReaperCeiling
	}
	if opts.KillGrace <= 0 {
		opts.KillGrace = DefaultKillGrace
	}
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.SignalProcess == nil {
		opts.SignalProcess = defaultSignalProcess
	}

	var envCopy map[string]string
	if opts.AmbientEnv != nil {
		envCopy = make(map[string]string, len(opts.AmbientEnv))
		for k, v := range opts.AmbientEnv {
			envCopy[k] = v
		}
	}

	return &Supervisor{
		ghBinary:           opts.GHBinary,
		homeDir:            opts.HomeDir,
		supportDir:         opts.SupportDir,
		ambientEnv:         envCopy,
		maxActiveGH:        opts.MaxActiveGH,
		maxDrainSlots:      opts.MaxDrainSlots,
		maxCaptureBytes:    opts.MaxCaptureBytes,
		maxStderrBytes:     opts.MaxStderrBytes,
		callerTimeout:      opts.CallerTimeout,
		descendantGrace:    opts.DescendantGrace,
		outerReaperCeiling: opts.OuterReaperCeiling,
		killGrace:          opts.KillGrace,
		clock:              opts.Clock,
		statFn:             opts.Stat,
		signalFn:           opts.SignalProcess,
		activePIDs:         make(map[int]struct{}),
		stopCh:             make(chan struct{}),
		exitCh:             make(chan struct{}),
	}
}

func defaultSignalProcess(pid int, processGroup bool, sig syscall.Signal) error {
	target := pid
	if processGroup {
		target = -pid
	}
	return syscall.Kill(target, sig)
}

// AmbientEnvMap converts an os.Environ-style KEY=VALUE slice to a map.
func AmbientEnvMap(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

// ResolveGHBinary searches standard Homebrew/system locations and strictly
// absolute PATH directories for an executable regular gh binary.
func ResolveGHBinary(pathEnv string, stat func(string) (os.FileInfo, error)) (string, error) {
	if stat == nil {
		stat = os.Stat
	}
	candidates := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	addCandidate := func(p string) {
		clean := filepath.Clean(p)
		if _, exists := seen[clean]; exists {
			return
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}

	addCandidate("/opt/homebrew/bin/gh")
	addCandidate("/usr/local/bin/gh")
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" || strings.ContainsRune(dir, 0) || !filepath.IsAbs(dir) {
			continue
		}
		addCandidate(filepath.Join(dir, "gh"))
	}

	for _, candidate := range candidates {
		info, err := stat(candidate)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", ErrGHNotFound
}

// SupportDirPath returns <homeDir>/Library/Application Support/doorman after
// verifying homeDir is a NUL-free absolute path.
func SupportDirPath(homeDir string) (string, error) {
	if homeDir == "" || strings.ContainsRune(homeDir, 0) || !filepath.IsAbs(homeDir) {
		return "", fmt.Errorf("%w: home directory must be an absolute path", ErrInsecureSupportDir)
	}
	return filepath.Join(filepath.Clean(homeDir), "Library", "Application Support", "doorman"), nil
}

// EnsureSupportDir creates or verifies <homeDir>/Library/Application Support/doorman
// with mode 0700, owned by the current UID, and refusing symlinks.
func EnsureSupportDir(homeDir string) (string, error) {
	dir, err := SupportDirPath(homeDir)
	if err != nil {
		return "", err
	}
	if err := ensureVerifiedDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func ensureVerifiedDir(dir string) error {
	if dir == "" || strings.ContainsRune(dir, 0) || !filepath.IsAbs(dir) {
		return fmt.Errorf("%w: support directory must be an absolute path", ErrInsecureSupportDir)
	}
	clean := filepath.Clean(dir)
	_, err := os.Lstat(clean)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %v", ErrInsecureSupportDir, err)
		}
		if mkParentErr := os.MkdirAll(filepath.Dir(clean), 0o700); mkParentErr != nil {
			return fmt.Errorf("%w: %v", ErrInsecureSupportDir, mkParentErr)
		}
		if mkErr := os.Mkdir(clean, 0o700); mkErr == nil {
			if chErr := os.Chmod(clean, 0o700); chErr != nil {
				return fmt.Errorf("%w: %v", ErrInsecureSupportDir, chErr)
			}
		} else if !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("%w: %v", ErrInsecureSupportDir, mkErr)
		}
	}

	info, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInsecureSupportDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: path is a symlink", ErrInsecureSupportDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: path is not a directory", ErrInsecureSupportDir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%w: expected mode 0700, got %04o", ErrInsecureSupportDir, info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: unable to verify directory ownership", ErrInsecureSupportDir)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: directory owner uid %d does not match uid %d", ErrInsecureSupportDir, st.Uid, os.Getuid())
	}
	return nil
}

// BuildEnv constructs the strictly allowlisted subprocess environment for gh
// and reports whether a non-empty trimmed GH_TOKEN was forwarded.
func BuildEnv(homeDir string, ambient map[string]string) ([]string, bool, error) {
	if homeDir == "" || strings.ContainsRune(homeDir, 0) || !filepath.IsAbs(homeDir) {
		return nil, false, fmt.Errorf("%w: HOME must be an absolute path", ErrInvalidEnv)
	}

	env := []string{
		"HOME=" + filepath.Clean(homeDir),
		"PATH=" + fixedPathEnv,
		"GH_PROMPT_DISABLED=1",
		"NO_COLOR=1",
		"GH_TELEMETRY=0",
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_NO_EXTENSION_UPDATE_NOTIFIER=1",
	}

	for _, key := range []string{"GH_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		val := ambient[key]
		if val == "" {
			continue
		}
		if strings.ContainsRune(val, 0) || !filepath.IsAbs(val) {
			return nil, false, fmt.Errorf("%w: %s must be a NUL-free absolute path", ErrInvalidEnv, key)
		}
		env = append(env, key+"="+filepath.Clean(val))
	}

	rawToken := ambient["GH_TOKEN"]
	if strings.ContainsRune(rawToken, 0) {
		return nil, false, fmt.Errorf("%w: GH_TOKEN contains NUL", ErrInvalidEnv)
	}
	trimmedToken := strings.TrimSpace(rawToken)
	hasToken := false
	if trimmedToken != "" {
		env = append(env, "GH_TOKEN="+trimmedToken)
		hasToken = true
	}

	return env, hasToken, nil
}

// Stats returns a snapshot of current slot usage and active gh child PIDs.
func (s *Supervisor) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	pids := make([]int, 0, len(s.activePIDs))
	for pid := range s.activePIDs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return Stats{
		ActiveGHSlots:    s.activeGH,
		ActiveDrainSlots: s.activeDrain,
		ActivePIDs:       pids,
	}
}

// ShutdownForExit stops new invocations and force-reaps any detached token-mode
// process groups without signaling detached stored-auth gh children, preserving
// in-flight OAuth token refreshes on normal CLI exit.
func (s *Supervisor) ShutdownForExit() {
	s.mu.Lock()
	if !s.exiting {
		s.exiting = true
		close(s.exitCh)
	}
	s.mu.Unlock()
	s.tokenWG.Wait()
}

// Close force-reaps all detached children (including stored-auth test children)
// and waits for every background goroutine to finish. Intended for test cleanup.
func (s *Supervisor) Close() {
	s.mu.Lock()
	if !s.exiting {
		s.exiting = true
		close(s.exitCh)
	}
	if !s.closed {
		s.closed = true
		close(s.stopCh)
	}
	s.mu.Unlock()
	s.bgWG.Wait()
}

// WaitBackground waits for all background reaper and drain goroutines to finish
// or returns ctx.Err() if ctx expires first.
func (s *Supervisor) WaitBackground(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// spawned is a started gh child whose slots and WaitGroup membership are now
// owned by the caller's supervising goroutine.
type spawned struct {
	cmd        *exec.Cmd
	proc       *childProc
	hasToken   bool
	stdout     *os.File
	stderr     *os.File
	closePipes func()
}

func (s *Supervisor) spawn(ctx context.Context, args []string) (*spawned, error) {
	homeDir, err := s.resolveHomeDir()
	if err != nil {
		return nil, err
	}
	ambient := s.effectiveAmbient()
	env, hasToken, err := BuildEnv(homeDir, ambient)
	if err != nil {
		return nil, err
	}
	supportDir, err := s.resolveSupportDir(homeDir)
	if err != nil {
		return nil, err
	}
	ghBin, err := s.resolveBinary(ambient["PATH"])
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Reserve slots and WaitGroup membership atomically under s.mu so Close or
	// ShutdownForExit can never race bgWG.Add / tokenWG.Add.
	if !s.tryAcquireSlots(hasToken) {
		return nil, ErrSlotsExhausted
	}
	releaseStartupFailure := func() {
		s.releaseGHSlot(0)
		s.releaseDrainSlot()
		if hasToken {
			s.tokenWG.Done()
		}
		s.bgWG.Done()
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		releaseStartupFailure()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		releaseStartupFailure()
		return nil, fmt.Errorf("create stderr pipe: %w", err)
	}

	cmd := exec.Command(ghBin, args...)
	cmd.Dir = supportDir
	cmd.Env = env
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if hasToken {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}

	if err := cmd.Start(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		releaseStartupFailure()
		return nil, fmt.Errorf("start gh: %w", err)
	}

	_ = stdoutW.Close()
	_ = stderrW.Close()

	pid := cmd.Process.Pid
	s.recordPID(pid)

	return &spawned{
		cmd: cmd,
		proc: &childProc{
			pid:          pid,
			processGroup: hasToken,
			waitDone:     make(chan struct{}),
		},
		hasToken: hasToken,
		stdout:   stdoutR,
		stderr:   stderrR,
		closePipes: sync.OnceFunc(func() {
			_ = stdoutR.Close()
			_ = stderrR.Close()
		}),
	}, nil
}

// reap waits for the child, frees its gh slot, and reclaims the drain slot after
// DescendantGrace if a leaked descendant still holds stdout or stderr open.
func (s *Supervisor) reap(c *spawned, drainDone <-chan struct{}) {
	err := c.cmd.Wait()
	s.releaseGHSlot(c.proc.pid)
	c.proc.markReaped(err)

	select {
	case <-drainDone:
		return
	default:
	}
	// ShutdownForExit waits for token-mode invocations, so a held pipe would
	// delay the exit by the whole grace. A nil channel leaves stored auth alone.
	var exitCh <-chan struct{}
	if c.hasToken {
		exitCh = s.exitCh
	}
	graceTimer := s.clock.NewTimer(s.descendantGrace)
	defer graceTimer.Stop()
	select {
	case <-drainDone:
		return
	case <-graceTimer.C():
	case <-exitCh:
	case <-s.stopCh:
	}
	c.closePipes()
	<-drainDone
}

// Run executes gh with args under bounded resource slots, capture limits, and
// stored-auth-safe timeout handling.
func (s *Supervisor) Run(ctx context.Context, args []string) (Result, error) {
	c, err := s.spawn(ctx, args)
	if err != nil {
		return Result{}, err
	}
	proc, hasToken, closePipes := c.proc, c.hasToken, c.closePipes

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	var stdoutOversize bool

	drainDone := make(chan struct{})
	detachCh := make(chan bool, 1)

	callerTimer := s.clock.NewTimer(s.callerTimeout)
	var outerTimer Timer
	if !hasToken {
		outerTimer = s.clock.NewTimer(s.outerReaperCeiling)
	}

	// Single lifecycle supervisor goroutine owns the reserved bgWG/tokenWG tokens
	// and joins its child drain/wait/reaper goroutines locally before calling Done.
	go func() {
		defer s.bgWG.Done()
		if hasToken {
			defer s.tokenWG.Done()
		}

		var localWG sync.WaitGroup

		localWG.Add(1)
		go func() {
			defer localWG.Done()
			var pipeWG sync.WaitGroup
			pipeWG.Add(2)
			go func() {
				defer pipeWG.Done()
				stdoutOversize = drainBounded(c.stdout, &stdoutBuf, s.maxCaptureBytes)
			}()
			go func() {
				defer pipeWG.Done()
				_ = drainBounded(c.stderr, &stderrBuf, s.maxStderrBytes)
			}()
			pipeWG.Wait()
			closePipes()
			// Release drain slot BEFORE closing drainDone so callers returning
			// immediately after drainDone observe the reclaimed slot.
			s.releaseDrainSlot()
			close(drainDone)
		}()

		localWG.Add(1)
		go func() {
			defer localWG.Done()
			s.reap(c, drainDone)
		}()

		detached := <-detachCh
		if detached {
			s.reapDetached(proc, hasToken, drainDone, outerTimer, closePipes)
		}
		localWG.Wait()
	}()

	select {
	case <-proc.waitDone:
		callerTimer.Stop()
		if outerTimer != nil {
			outerTimer.Stop()
		}
		detachCh <- false
		select {
		case <-drainDone:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		return buildRunResult(stdoutBuf.Bytes(), stderrBuf.Bytes(), stdoutOversize, proc.waitErr)

	case <-callerTimer.C():
		if hasToken {
			proc.signalIfAlive(syscall.SIGTERM, s.signalFn)
		}
		detachCh <- true
		return Result{}, fmt.Errorf("%w: %w", ErrTimedOut, context.DeadlineExceeded)

	case <-ctx.Done():
		callerTimer.Stop()
		if hasToken {
			proc.signalIfAlive(syscall.SIGTERM, s.signalFn)
		}
		detachCh <- true
		return Result{}, ctx.Err()
	}
}

func (s *Supervisor) reapDetached(
	proc *childProc,
	hasToken bool,
	drainDone <-chan struct{},
	outerTimer Timer,
	closePipes func(),
) {
	if hasToken {
		killTimer := s.clock.NewTimer(s.killGrace)
		select {
		case <-proc.waitDone:
			killTimer.Stop()
		case <-killTimer.C():
			proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			<-proc.waitDone
		case <-s.exitCh:
			killTimer.Stop()
			proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			closePipes()
			<-proc.waitDone
		case <-s.stopCh:
			killTimer.Stop()
			proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			closePipes()
			<-proc.waitDone
		}
		<-drainDone
		return
	}

	// Stored-auth mode detaches without immediately signaling gh and ignores
	// exitCh on CLI exit so an in-flight OAuth token refresh is never killed.
	select {
	case <-proc.waitDone:
		outerTimer.Stop()
	case <-outerTimer.C():
		proc.signalIfAlive(syscall.SIGTERM, s.signalFn)
		killTimer := s.clock.NewTimer(s.killGrace)
		select {
		case <-proc.waitDone:
			killTimer.Stop()
		case <-killTimer.C():
			proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			<-proc.waitDone
		case <-s.stopCh:
			killTimer.Stop()
			proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
			closePipes()
			<-proc.waitDone
		}
	case <-s.stopCh:
		outerTimer.Stop()
		proc.signalIfAlive(syscall.SIGKILL, s.signalFn)
		closePipes()
		<-proc.waitDone
	}
	<-drainDone
}

func buildRunResult(stdout, stderr []byte, oversize bool, waitErr error) (Result, error) {
	res := Result{
		Stdout:   append([]byte(nil), stdout...),
		Stderr:   append([]byte(nil), stderr...),
		Oversize: oversize,
	}
	res.ExitCode = exitStatus(waitErr)
	if oversize {
		return res, ErrResponseOversize
	}
	if waitErr != nil {
		return res, &ExitError{
			ExitCode: res.ExitCode,
			Stderr:   res.Stderr,
		}
	}
	return res, nil
}

// exitStatus maps a Wait error to a status, -1 when there is no exit code.
func exitStatus(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func drainBounded(r io.Reader, dst *bytes.Buffer, limit int) bool {
	buf := make([]byte, 32*1024)
	oversize := false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			remaining := limit - dst.Len()
			if remaining > 0 {
				if len(chunk) <= remaining {
					_, _ = dst.Write(chunk)
				} else {
					_, _ = dst.Write(chunk[:remaining])
					oversize = true
				}
			} else {
				oversize = true
			}
		}
		if err != nil {
			return oversize
		}
	}
}

func (s *Supervisor) resolveHomeDir() (string, error) {
	if s.homeDir != "" {
		return s.homeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: resolve home dir: %v", ErrInvalidEnv, err)
	}
	return home, nil
}

func (s *Supervisor) effectiveAmbient() map[string]string {
	if s.ambientEnv != nil {
		return s.ambientEnv
	}
	return AmbientEnvMap(os.Environ())
}

func (s *Supervisor) resolveSupportDir(homeDir string) (string, error) {
	if s.supportDir != "" {
		if err := ensureVerifiedDir(s.supportDir); err != nil {
			return "", err
		}
		return filepath.Clean(s.supportDir), nil
	}
	return EnsureSupportDir(homeDir)
}

func (s *Supervisor) resolveBinary(pathEnv string) (string, error) {
	if s.ghBinary != "" {
		if strings.ContainsRune(s.ghBinary, 0) || !filepath.IsAbs(s.ghBinary) {
			return "", ErrGHNotFound
		}
		info, err := s.statFn(s.ghBinary)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return "", ErrGHNotFound
		}
		return filepath.Clean(s.ghBinary), nil
	}
	return ResolveGHBinary(pathEnv, s.statFn)
}

func (s *Supervisor) tryAcquireSlots(hasToken bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.exiting || s.activeGH >= s.maxActiveGH || s.activeDrain >= s.maxDrainSlots {
		return false
	}
	s.activeGH++
	s.activeDrain++
	s.bgWG.Add(1)
	if hasToken {
		s.tokenWG.Add(1)
	}
	return true
}

func (s *Supervisor) recordPID(pid int) {
	s.mu.Lock()
	s.activePIDs[pid] = struct{}{}
	s.mu.Unlock()
}

func (s *Supervisor) releaseGHSlot(pid int) {
	s.mu.Lock()
	if pid > 0 {
		delete(s.activePIDs, pid)
	}
	if s.activeGH > 0 {
		s.activeGH--
	}
	s.mu.Unlock()
}

func (s *Supervisor) releaseDrainSlot() {
	s.mu.Lock()
	if s.activeDrain > 0 {
		s.activeDrain--
	}
	s.mu.Unlock()
}

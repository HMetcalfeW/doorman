// Package launchd manages macOS LaunchAgent plist rendering and launchctl
// lifecycle operations for the background doorman sweep daemon.
package launchd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/rotlog"
)

const (
	// Label is the LaunchAgent job label for background PR sweeps.
	Label = "dev.doorman.sweep"
	// DefaultThrottleInterval is the minimum relaunch throttle in seconds.
	DefaultThrottleInterval = 30
	// DefaultInterval is the default LaunchAgent sweep polling interval.
	DefaultInterval = 60 * time.Second
	// MinInterval is the minimum permitted LaunchAgent sweep polling interval.
	MinInterval = 30 * time.Second
	// MaxInterval is the maximum permitted LaunchAgent sweep polling interval.
	MaxInterval = 3600 * time.Second

	defaultLaunchctlPath    = "/bin/launchctl"
	defaultLaunchctlTimeout = 15 * time.Second
	launchctlPathEnv        = "/usr/bin:/bin:/usr/sbin:/sbin"
	plistPathEnv            = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	maxLaunchctlOutputBytes = 64 * 1024
	maxErrorSnippetScalars  = 160
	// macOS follows at most this many links in one path lookup.
	maxLinkHops = 32
	// launchd gives the job 5 seconds to exit before it kills it.
	unloadTimeout      = 10 * time.Second
	unloadPollInterval = 100 * time.Millisecond
	// launchctl exits with EIO when the domain still holds the old job.
	launchctlExitIOError = 5
)

var (
	// ErrInvalidConfig indicates invalid LaunchAgent configuration values.
	ErrInvalidConfig = errors.New("invalid launchd configuration")
	// ErrInsecurePath indicates a directory or target failed ownership or symlink checks.
	ErrInsecurePath = errors.New("insecure launchd path")
	// ErrSymlink indicates a symlink was found where a real directory or regular file is required.
	ErrSymlink = errors.New("symbolic link not permitted")
	// ErrNotRegularFile indicates a target file is not a regular file.
	ErrNotRegularFile = errors.New("not a regular file")
	// ErrInvalidBinary indicates the target doorman binary does not exist or is not executable.
	ErrInvalidBinary = errors.New("invalid doorman binary")
	// ErrLaunchctlFailed indicates launchctl exited with an unexpected error.
	ErrLaunchctlFailed = errors.New("launchctl command failed")
)

// Runner executes launchctl subcommands.
type Runner interface {
	Run(ctx context.Context, args ...string) (stdout, stderr string, err error)
}

// ExecRunner invokes /bin/launchctl (or BinaryPath when overridden in tests)
// with a strict allowlist environment and bounded 15-second timeout.
type ExecRunner struct {
	BinaryPath string
	HomeDir    string
	Timeout    time.Duration
}

// Run executes launchctl with a bounded timeout, process-group teardown, and
// minimal clean environment.
func (r ExecRunner) Run(ctx context.Context, args ...string) (string, string, error) {
	bin := r.BinaryPath
	if bin == "" {
		bin = defaultLaunchctlPath
	}
	if err := validateSafeAbsPath(bin, "launchctl binary"); err != nil {
		return "", "", err
	}

	home := r.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", "", fmt.Errorf("%w: resolve home directory: %v", ErrInvalidConfig, err)
		}
	}
	if err := validateSafeAbsPath(home, "home directory"); err != nil {
		return "", "", err
	}

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultLaunchctlTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, filepath.Clean(bin), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = []string{
		"HOME=" + filepath.Clean(home),
		"PATH=" + launchctlPathEnv,
		"NO_COLOR=1",
	}
	stdout := &limitedBuffer{limit: maxLaunchctlOutputBytes}
	stderr := &limitedBuffer{limit: maxLaunchctlOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// AgentPaths holds resolved LaunchAgent plist and rotating log paths for a home directory.
type AgentPaths struct {
	LaunchAgentsDir string
	PlistPath       string
	LogDir          string
	LogPath         string
	StderrLogPath   string
}

// Paths computes LaunchAgent plist and rotating log paths under caller-supplied homeDir.
func Paths(homeDir string) (AgentPaths, error) {
	if err := validateSafeAbsPath(homeDir, "home directory"); err != nil {
		return AgentPaths{}, err
	}
	cleanHome := filepath.Clean(homeDir)
	launchAgentsDir := filepath.Join(cleanHome, "Library", "LaunchAgents")
	logDir := filepath.Join(cleanHome, "Library", "Logs", "doorman")
	logPath := filepath.Join(logDir, "sweep.log")
	return AgentPaths{
		LaunchAgentsDir: launchAgentsDir,
		PlistPath:       filepath.Join(launchAgentsDir, Label+".plist"),
		LogDir:          logDir,
		LogPath:         logPath,
		StderrLogPath:   logPath + ".stderr",
	}, nil
}

// PlistConfig configures Apple LaunchAgent plist rendering.
type PlistConfig struct {
	Label            string
	BinaryPath       string
	Interval         time.Duration
	LogPath          string
	HomeDir          string
	ThrottleInterval int
}

// RenderPlist validates cfg and renders a properly XML-escaped Apple LaunchAgent plist.
func RenderPlist(cfg PlistConfig) ([]byte, error) {
	label := cfg.Label
	if label == "" {
		label = Label
	}
	if !isValidLabel(label) {
		return nil, fmt.Errorf("%w: invalid label %q", ErrInvalidConfig, label)
	}
	if err := validateSafeAbsPath(cfg.BinaryPath, "binary path"); err != nil {
		return nil, err
	}
	if cfg.Interval < MinInterval || cfg.Interval > MaxInterval {
		return nil, fmt.Errorf("%w: interval %s outside [%s, %s]", ErrInvalidConfig, cfg.Interval, MinInterval, MaxInterval)
	}
	if err := validateSafeAbsPath(cfg.LogPath, "log path"); err != nil {
		return nil, err
	}
	if err := validateSafeAbsPath(cfg.HomeDir, "home directory"); err != nil {
		return nil, err
	}
	throttle := cfg.ThrottleInterval
	if throttle == 0 {
		throttle = DefaultThrottleInterval
	}
	if throttle < 1 {
		return nil, fmt.Errorf("%w: throttle interval must be >= 1", ErrInvalidConfig)
	}

	cleanBin := filepath.Clean(cfg.BinaryPath)
	cleanLog := filepath.Clean(cfg.LogPath)
	cleanHome := filepath.Clean(cfg.HomeDir)
	stderrPath := cleanLog + ".stderr"
	intervalStr := formatInterval(cfg.Interval)

	var buf bytes.Buffer
	buf.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	buf.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	buf.WriteString("<plist version=\"1.0\">\n")
	buf.WriteString("<dict>\n")
	writePlistKeyString(&buf, "\t", "Label", label)

	buf.WriteString("\t<key>ProgramArguments</key>\n")
	buf.WriteString("\t<array>\n")
	for _, arg := range []string{cleanBin, "sweep", "run", "--interval", intervalStr, "--log-file", cleanLog} {
		writePlistString(&buf, "\t\t", arg)
	}
	buf.WriteString("\t</array>\n")

	buf.WriteString("\t<key>KeepAlive</key>\n")
	buf.WriteString("\t<dict>\n")
	buf.WriteString("\t\t<key>SuccessfulExit</key>\n")
	buf.WriteString("\t\t<false/>\n")
	buf.WriteString("\t</dict>\n")

	buf.WriteString("\t<key>RunAtLoad</key>\n")
	buf.WriteString("\t<true/>\n")

	buf.WriteString("\t<key>ThrottleInterval</key>\n")
	buf.WriteString("\t<integer>" + strconv.Itoa(throttle) + "</integer>\n")

	writePlistKeyString(&buf, "\t", "ProcessType", "Background")
	writePlistKeyString(&buf, "\t", "StandardErrorPath", stderrPath)

	buf.WriteString("\t<key>EnvironmentVariables</key>\n")
	buf.WriteString("\t<dict>\n")
	writePlistKeyString(&buf, "\t\t", "HOME", cleanHome)
	writePlistKeyString(&buf, "\t\t", "PATH", plistPathEnv)
	buf.WriteString("\t</dict>\n")

	buf.WriteString("</dict>\n")
	buf.WriteString("</plist>\n")
	return buf.Bytes(), nil
}

// InstallOptions configures LaunchAgent installation.
type InstallOptions struct {
	HomeDir          string
	BinaryPath       string
	Interval         time.Duration
	ThrottleInterval int
	UID              int
	Runner           Runner
	// Now and Sleep default to the wall clock.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// InstallResult describes an installed LaunchAgent.
type InstallResult struct {
	Label           string
	Domain          string
	Service         string
	BinaryPath      string
	PlistPath       string
	LogPath         string
	StderrLogPath   string
	IntervalSeconds int
	Installed       bool
}

// Install validates the binary, directories, and log targets, boots out any
// prior job idempotently and waits for launchd to remove it, atomically writes
// the LaunchAgent plist (0600), and bootstraps the agent (cleaning up a newly
// created plist if bootstrap fails).
func Install(ctx context.Context, opts InstallOptions) (InstallResult, error) {
	paths, err := Paths(opts.HomeDir)
	if err != nil {
		return InstallResult{}, err
	}
	uid, err := resolveUID(opts.UID)
	if err != nil {
		return InstallResult{}, err
	}

	interval := opts.Interval
	if interval == 0 {
		interval = DefaultInterval
	}
	if interval < MinInterval || interval > MaxInterval {
		return InstallResult{}, fmt.Errorf("%w: interval %s outside [%s, %s]", ErrInvalidConfig, interval, MinInterval, MaxInterval)
	}
	throttle := opts.ThrottleInterval
	if throttle == 0 {
		throttle = DefaultThrottleInterval
	}
	if throttle < 1 {
		return InstallResult{}, fmt.Errorf("%w: throttle interval must be >= 1", ErrInvalidConfig)
	}

	binPath, err := validateExecutableBinary(opts.BinaryPath)
	if err != nil {
		return InstallResult{}, err
	}
	if err := ensureLaunchAgentsDir(opts.HomeDir); err != nil {
		return InstallResult{}, err
	}
	if err := rotlog.EnsureLogDir(paths.LogDir); err != nil {
		return InstallResult{}, fmt.Errorf("%w: %w", ErrInsecurePath, err)
	}
	if _, err := inspectRegularOrAbsentFile(paths.LogPath); err != nil {
		return InstallResult{}, err
	}
	if _, err := inspectRegularOrAbsentFile(paths.StderrLogPath); err != nil {
		return InstallResult{}, err
	}

	plistBytes, err := RenderPlist(PlistConfig{
		Label:            Label,
		BinaryPath:       binPath,
		Interval:         interval,
		LogPath:          paths.LogPath,
		HomeDir:          filepath.Clean(opts.HomeDir),
		ThrottleInterval: throttle,
	})
	if err != nil {
		return InstallResult{}, err
	}
	preExisted, err := inspectRegularOrAbsentFile(paths.PlistPath)
	if err != nil {
		return InstallResult{}, err
	}

	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{HomeDir: filepath.Clean(opts.HomeDir)}
	}
	domain := fmt.Sprintf("gui/%d", uid)
	service := fmt.Sprintf("gui/%d/%s", uid, Label)

	// Unload any prior instance before writing the RunAtLoad plist so a failed
	// fresh install never leaves an orphaned plist on disk.
	var unload *unloadWait
	stdout, stderr, err := runner.Run(ctx, "bootout", service)
	if err != nil {
		if ctx.Err() != nil {
			return InstallResult{}, ctx.Err()
		}
		if !isNotLoadedError(stdout, stderr, err) {
			return InstallResult{}, wrapLaunchctlError("bootout", stderr, err)
		}
	} else {
		unload = newUnloadWait(runner, service, opts.Now, opts.Sleep)
		if err := unload.untilGone(ctx); err != nil {
			return InstallResult{}, err
		}
	}

	if err := atomicWritePlist(paths.LaunchAgentsDir, paths.PlistPath, plistBytes); err != nil {
		return InstallResult{}, err
	}
	if _, err := inspectRegularOrAbsentFile(paths.LogPath); err != nil {
		if !preExisted {
			_ = removeRegularFileIfPresent(paths.PlistPath)
		}
		return InstallResult{}, err
	}
	if _, err := inspectRegularOrAbsentFile(paths.StderrLogPath); err != nil {
		if !preExisted {
			_ = removeRegularFileIfPresent(paths.PlistPath)
		}
		return InstallResult{}, err
	}

	if stderr, err := bootstrap(ctx, runner, unload, domain, paths.PlistPath); err != nil {
		if !preExisted {
			_ = removeRegularFileIfPresent(paths.PlistPath)
		}
		if ctx.Err() != nil {
			return InstallResult{}, ctx.Err()
		}
		wrapped := wrapLaunchctlError("bootstrap", stderr, err)
		if unload != nil && isBootstrapIOError(err) {
			return InstallResult{}, fmt.Errorf("%w; run the command again", wrapped)
		}
		return InstallResult{}, wrapped
	}

	return InstallResult{
		Label:           Label,
		Domain:          domain,
		Service:         service,
		BinaryPath:      binPath,
		PlistPath:       paths.PlistPath,
		LogPath:         paths.LogPath,
		StderrLogPath:   paths.StderrLogPath,
		IntervalSeconds: int(interval / time.Second),
		Installed:       true,
	}, nil
}

// UninstallOptions configures LaunchAgent removal.
type UninstallOptions struct {
	HomeDir string
	UID     int
	Runner  Runner
	// Now and Sleep default to the wall clock.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// UninstallResult describes the outcome of LaunchAgent removal.
type UninstallResult struct {
	Label        string
	Domain       string
	Service      string
	PlistPath    string
	Unloaded     bool
	RemovedPlist bool
	Uninstalled  bool
}

// Uninstall boots out the LaunchAgent idempotently, waits for launchd to remove
// it, and removes its plist file if present, refusing symlinks or non-regular
// files at the plist location.
func Uninstall(ctx context.Context, opts UninstallOptions) (UninstallResult, error) {
	paths, err := Paths(opts.HomeDir)
	if err != nil {
		return UninstallResult{}, err
	}
	uid, err := resolveUID(opts.UID)
	if err != nil {
		return UninstallResult{}, err
	}
	if err := verifyExistingLaunchAgentsDirs(opts.HomeDir); err != nil {
		return UninstallResult{}, err
	}
	if _, err := inspectRegularOrAbsentFile(paths.PlistPath); err != nil {
		return UninstallResult{}, err
	}

	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{HomeDir: filepath.Clean(opts.HomeDir)}
	}
	domain := fmt.Sprintf("gui/%d", uid)
	service := fmt.Sprintf("gui/%d/%s", uid, Label)

	unloaded := false
	stdout, stderr, err := runner.Run(ctx, "bootout", service)
	if err == nil {
		if err := newUnloadWait(runner, service, opts.Now, opts.Sleep).untilGone(ctx); err != nil {
			return UninstallResult{}, err
		}
		unloaded = true
	} else {
		if ctx.Err() != nil {
			return UninstallResult{}, ctx.Err()
		}
		if !isNotLoadedError(stdout, stderr, err) {
			return UninstallResult{}, wrapLaunchctlError("bootout", stderr, err)
		}
	}

	if err := verifyExistingLaunchAgentsDirs(opts.HomeDir); err != nil {
		return UninstallResult{}, err
	}
	if _, err := inspectRegularOrAbsentFile(paths.PlistPath); err != nil {
		return UninstallResult{}, err
	}
	removedPlist := false
	if err := os.Remove(paths.PlistPath); err == nil {
		removedPlist = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return UninstallResult{}, fmt.Errorf("remove plist: %w", err)
	}

	return UninstallResult{
		Label:        Label,
		Domain:       domain,
		Service:      service,
		PlistPath:    paths.PlistPath,
		Unloaded:     unloaded,
		RemovedPlist: removedPlist,
		Uninstalled:  true,
	}, nil
}

// unloadWait covers the time after a successful bootout, which returns before
// launchd has removed the service. Its deadline only stops further retries. It
// is checked between launchctl calls, so it does not cut short a call, which has
// the runner's own timeout, or prevent the first bootstrap.
type unloadWait struct {
	runner   Runner
	service  string
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	deadline time.Time
}

func newUnloadWait(runner Runner, service string, now func() time.Time, sleep func(context.Context, time.Duration) error) *unloadWait {
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepContext
	}
	return &unloadWait{runner: runner, service: service, now: now, sleep: sleep, deadline: now().Add(unloadTimeout)}
}

func (w *unloadWait) expired() bool {
	return !w.now().Before(w.deadline)
}

// untilGone polls until launchctl reports that the service is not found. Any
// other answer, including another error, means it may still be loaded.
func (w *unloadWait) untilGone(ctx context.Context) error {
	for {
		stdout, stderr, err := w.runner.Run(ctx, "print", w.service)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isNotLoadedError(stdout, stderr, err) {
			return nil
		}
		if w.expired() {
			if err != nil {
				return fmt.Errorf("%s not confirmed unloaded after %s; run the command again: %w",
					w.service, unloadTimeout, wrapLaunchctlError("print", stderr, err))
			}
			return fmt.Errorf("%w: %s is still loaded %s after bootout; run the command again",
				ErrLaunchctlFailed, w.service, unloadTimeout)
		}
		if err := w.sleep(ctx, unloadPollInterval); err != nil {
			return err
		}
	}
}

// bootstrap loads plistPath. After an unload it retries the I/O error, within
// the deadline of that unload; unload is nil when there was nothing to unload.
func bootstrap(ctx context.Context, runner Runner, unload *unloadWait, domain, plistPath string) (string, error) {
	for {
		_, stderr, err := runner.Run(ctx, "bootstrap", domain, plistPath)
		if err == nil || unload == nil || !isBootstrapIOError(err) || unload.expired() {
			return stderr, err
		}
		if sleepErr := unload.sleep(ctx, unloadPollInterval); sleepErr != nil {
			return stderr, sleepErr
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func resolveUID(uid int) (int, error) {
	if uid < 0 {
		return 0, fmt.Errorf("%w: negative uid %d", ErrInvalidConfig, uid)
	}
	if uid == 0 {
		return os.Getuid(), nil
	}
	return uid, nil
}

func validateSafeAbsPath(p, field string) error {
	if p == "" || !filepath.IsAbs(p) {
		return fmt.Errorf("%w: %s must be a non-empty absolute path", ErrInvalidConfig, field)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7F {
			return fmt.Errorf("%w: %s contains NUL or control character", ErrInvalidConfig, field)
		}
	}
	return nil
}

func isValidLabel(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		alnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !alnum && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func formatInterval(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return d.String()
}

func writePlistKeyString(buf *bytes.Buffer, indent, key, val string) {
	buf.WriteString(indent + "<key>")
	_ = xml.EscapeText(buf, []byte(key))
	buf.WriteString("</key>\n")
	writePlistString(buf, indent, val)
}

func writePlistString(buf *bytes.Buffer, indent, val string) {
	buf.WriteString(indent + "<string>")
	_ = xml.EscapeText(buf, []byte(val))
	buf.WriteString("</string>\n")
}

// validateExecutableBinary requires path to resolve to an executable regular
// file that is not writableByOthers, over a route that passes verifyRoute. It
// returns path itself: package managers keep a stable link to a versioned
// directory that an upgrade deletes, so the resolved target must not be
// recorded.
func validateExecutableBinary(path string) (string, error) {
	if err := validateSafeAbsPath(path, "binary path"); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidBinary, err)
	}
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %v", ErrInvalidBinary, path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("%w: stat %s: %v", ErrInvalidBinary, resolved, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is not a regular file", ErrInvalidBinary, resolved)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%w: %s is not executable", ErrInvalidBinary, resolved)
	}
	if writableByOthers(info) {
		return "", fmt.Errorf("%w: %w", ErrInvalidBinary, errWritableByOthers(resolved))
	}
	if err := verifyRoute(cleaned); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidBinary, err)
	}
	return cleaned, nil
}

// writableByOthers reports whether the permission bits of info let other users
// write to it. It reports true when the group of info cannot be read.
func writableByOthers(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || modeWritableByOthers(info.Mode(), st.Gid)
}

// modeWritableByOthers trusts group write for wheel (0) and admin (80): admins
// can already take over the machine, and Homebrew's directories are 0775 admin.
func modeWritableByOthers(mode os.FileMode, gid uint32) bool {
	perm := mode.Perm()
	return perm&0o002 != 0 || (perm&0o020 != 0 && gid != 0 && gid != 80)
}

func errWritableByOthers(path string) error {
	return fmt.Errorf("%w: %s is writable by other users; run chmod go-w on it", ErrInsecurePath, path)
}

// dirWritableByOthers applies writableByOthers to a directory on a route. It is a
// variable so that tests can trust the shared directories that hold their
// temporary directory.
var dirWritableByOthers = func(_ string, info os.FileInfo) bool { return writableByOthers(info) }

// verifyRoute looks up the absolute path one component at a time, through every
// link target, and refuses any entry held in a directory that is
// writableByOthers, so that another user cannot put something else where launchd
// will look. The sticky bit and the owner of the entry do not excuse it: once a
// cleanup deletes the entry, any user can create it again. Owners and ACLs are
// not checked, because a Homebrew prefix on a shared Mac belongs to whoever
// installed it. The permissions of the file reached are left to the caller.
func verifyRoute(path string) error {
	sep := string(filepath.Separator)
	// dir is reached without links, so ".." can be taken from it lexically.
	dir := sep
	pending := strings.Split(path, sep)
	hops := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		entry := filepath.Join(dir, name)
		info, err := os.Lstat(entry)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", entry, err)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", dir, err)
		}
		if dirWritableByOthers(dir, dirInfo) {
			// A sticky directory such as /tmp is meant to stay writable, so the
			// fix is another path, not another mode.
			if dirInfo.Mode()&os.ModeSticky != 0 {
				return fmt.Errorf("%w: %s is in %s, which other users can write to; use a path that does not go through that directory",
					ErrInsecurePath, entry, dir)
			}
			return errWritableByOthers(dir)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			dir = entry
			continue
		}
		if hops++; hops > maxLinkHops {
			return fmt.Errorf("more than %d links in %s", maxLinkHops, path)
		}
		target, err := os.Readlink(entry)
		if err != nil {
			return fmt.Errorf("readlink %s: %w", entry, err)
		}
		if filepath.IsAbs(target) {
			dir = sep
		}
		pending = append(strings.Split(target, sep), pending...)
	}
	return nil
}

func verifyHomeDirAndAncestors(homeDir string) error {
	cleanHome := filepath.Clean(homeDir)
	info, err := os.Lstat(cleanHome)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInsecurePath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %w: %s", ErrInsecurePath, ErrSymlink, cleanHome)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrInsecurePath, cleanHome)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: %s owner does not match current uid", ErrInsecurePath, cleanHome)
	}

	cur := filepath.Dir(cleanHome)
	for {
		if filepath.Dir(cur) == cur {
			return nil
		}
		ancInfo, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInsecurePath, err)
		}
		if ancInfo.Mode()&os.ModeSymlink != 0 {
			if isRootSystemSymlink(cur, ancInfo) {
				cur = filepath.Dir(cur)
				continue
			}
			return fmt.Errorf("%w: %w: ancestor %s", ErrInsecurePath, ErrSymlink, cur)
		}
		if !ancInfo.IsDir() {
			return fmt.Errorf("%w: ancestor %s is not a directory", ErrInsecurePath, cur)
		}
		cur = filepath.Dir(cur)
	}
}

func isRootSystemSymlink(path string, info os.FileInfo) bool {
	if filepath.Dir(path) != string(filepath.Separator) {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

func ensureLaunchAgentsDir(homeDir string) error {
	if err := verifyHomeDirAndAncestors(homeDir); err != nil {
		return err
	}
	cleanHome := filepath.Clean(homeDir)
	for _, rel := range []string{"Library", filepath.Join("Library", "LaunchAgents")} {
		dir := filepath.Join(cleanHome, rel)
		info, err := os.Lstat(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: %v", ErrInsecurePath, err)
			}
			if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return fmt.Errorf("%w: create %s: %v", ErrInsecurePath, dir, mkErr)
			}
			info, err = os.Lstat(dir)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInsecurePath, err)
			}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %w: %s", ErrInsecurePath, ErrSymlink, dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrInsecurePath, dir)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%w: %s owner does not match current uid", ErrInsecurePath, dir)
		}
	}
	return nil
}

func verifyExistingLaunchAgentsDirs(homeDir string) error {
	if err := verifyHomeDirAndAncestors(homeDir); err != nil {
		return err
	}
	cleanHome := filepath.Clean(homeDir)
	for _, rel := range []string{"Library", filepath.Join("Library", "LaunchAgents")} {
		dir := filepath.Join(cleanHome, rel)
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w: %v", ErrInsecurePath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %w: %s", ErrInsecurePath, ErrSymlink, dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrInsecurePath, dir)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%w: %s owner does not match current uid", ErrInsecurePath, dir)
		}
	}
	return nil
}

func inspectRegularOrAbsentFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %w: %s", ErrInsecurePath, ErrSymlink, path)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %w: %s", ErrInsecurePath, ErrNotRegularFile, path)
	}
	return true, nil
}

func removeRegularFileIfPresent(path string) error {
	exists, err := inspectRegularOrAbsentFile(path)
	if err != nil || !exists {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func atomicWritePlist(dir, target string, data []byte) error {
	if _, err := inspectRegularOrAbsentFile(target); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".dev.doorman.sweep.plist.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp plist: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp plist: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp plist: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp plist: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp plist: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename temp plist: %w", err)
	}
	cleanup = false

	dirFD, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open LaunchAgents dir for fsync: %w", err)
	}
	d := os.NewFile(uintptr(dirFD), dir)
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTSUP) {
		return fmt.Errorf("fsync LaunchAgents dir: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close LaunchAgents dir: %w", closeErr)
	}
	return nil
}

type exitCoder interface {
	ExitCode() int
}

func isBootstrapIOError(err error) bool {
	var ec exitCoder
	return errors.As(err, &ec) && ec.ExitCode() == launchctlExitIOError
}

func isNotLoadedError(stdout, stderr string, err error) bool {
	if err == nil {
		return false
	}
	var ec exitCoder
	if errors.As(err, &ec) {
		if code := ec.ExitCode(); code == 3 || code == 113 {
			return true
		}
	}
	combined := strings.ToLower(stderr + "\n" + stdout + "\n" + err.Error())
	for _, needle := range []string{
		"could not find service",
		"not loaded",
		"no such process",
	} {
		if strings.Contains(combined, needle) {
			return true
		}
	}
	return matchBootoutNotLoadedErrno(combined)
}

func matchBootoutNotLoadedErrno(lower string) bool {
	const prefix = "boot-out failed:"
	rest := lower
	for {
		idx := strings.Index(rest, prefix)
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(prefix):]
		i := 0
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		start := i
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i > start {
			token := rest[start:i]
			if (token == "3" || token == "113") && (i == len(rest) || isErrnoDelimiter(rest[i])) {
				return true
			}
		}
		rest = rest[i:]
	}
}

func isErrnoDelimiter(b byte) bool {
	return b == ':' || b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == ',' || b == ')'
}

func wrapLaunchctlError(subcmd, stderr string, err error) error {
	cleanErr := strings.TrimSpace(externalwire.Filter(stderr))
	if utf8.RuneCountInString(cleanErr) > maxErrorSnippetScalars {
		cleanErr = externalwire.Truncate(cleanErr, maxErrorSnippetScalars) + "..."
	}
	if cleanErr != "" {
		return fmt.Errorf("%w: launchctl %s: %s (%v)", ErrLaunchctlFailed, subcmd, cleanErr, err)
	}
	return fmt.Errorf("%w: launchctl %s: %v", ErrLaunchctlFailed, subcmd, err)
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

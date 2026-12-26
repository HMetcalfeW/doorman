package launchd

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const oldPlist = "old plist"

// fakeLaunchd models a loaded job that stays in the domain for linger after
// bootout, on a clock that only its sleep method advances.
type fakeLaunchd struct {
	linger time.Duration
	// printErrs answer the first prints in place of the real state.
	printErrs []error
	// bootstrapErrs answer the first bootstraps once the job is gone.
	bootstrapErrs []error
	// onSleep runs before each sleep.
	onSleep func()
	// onPrint runs during each print.
	onPrint func()
	// plistPath, when set, is read at each print.
	plistPath string

	clock   time.Duration
	goneAt  time.Duration
	calls   []string
	atPrint []string
}

func (f *fakeLaunchd) Run(_ context.Context, args ...string) (string, string, error) {
	f.calls = append(f.calls, args[0])
	gone := f.clock >= f.goneAt
	switch args[0] {
	case "bootout":
		f.goneAt = f.clock + f.linger
	case "print":
		if f.onPrint != nil {
			f.onPrint()
		}
		if f.plistPath != "" {
			raw, _ := os.ReadFile(f.plistPath)
			f.atPrint = append(f.atPrint, string(raw))
		}
		if len(f.printErrs) > 0 {
			err := f.printErrs[0]
			f.printErrs = f.printErrs[1:]
			return "", "print refused", err
		}
		if gone {
			return serviceNotFound()
		}
		return "state = running", "", nil
	case "bootstrap":
		if !gone {
			return "", "Bootstrap failed: 5: Input/output error", exitStatus(5)
		}
		if len(f.bootstrapErrs) > 0 {
			err := f.bootstrapErrs[0]
			f.bootstrapErrs = f.bootstrapErrs[1:]
			return "", "Bootstrap failed", err
		}
	}
	return "", "", nil
}

func (f *fakeLaunchd) now() time.Time { return time.Unix(1700000000, 0).Add(f.clock) }

func (f *fakeLaunchd) sleep(ctx context.Context, d time.Duration) error {
	if f.onSleep != nil {
		f.onSleep()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.clock += d
	return nil
}

func (f *fakeLaunchd) count(subcmd string) int {
	n := 0
	for _, c := range f.calls {
		if c == subcmd {
			n++
		}
	}
	return n
}

func exitStatus(code int) error { return fakeExitErr{code: code, msg: "exit status"} }

func repeatErr(err error, n int) []error { return slices.Repeat([]error{err}, n) }

// homeWithPlist returns a home directory that already holds oldPlist.
func homeWithPlist(t *testing.T) (string, AgentPaths) {
	t.Helper()
	home := privateTempDir(t)
	paths, err := Paths(home)
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if err := os.MkdirAll(paths.LaunchAgentsDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(paths.PlistPath, []byte(oldPlist), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	return home, paths
}

func installWith(ctx context.Context, t *testing.T, home string, f *fakeLaunchd) error {
	t.Helper()
	bin := makeFakeExecutable(t, privateTempDir(t), "doorman")
	_, err := Install(ctx, InstallOptions{
		HomeDir: home, BinaryPath: bin, UID: 501, Runner: f, Now: f.now, Sleep: f.sleep,
	})
	return err
}

func uninstallWith(ctx context.Context, _ *testing.T, home string, f *fakeLaunchd) error {
	_, err := Uninstall(ctx, UninstallOptions{
		HomeDir: home, UID: 501, Runner: f, Now: f.now, Sleep: f.sleep,
	})
	return err
}

var unloadOps = []struct {
	name string
	run  func(context.Context, *testing.T, string, *fakeLaunchd) error
}{
	{"install", installWith},
	{"uninstall", uninstallWith},
}

func TestWaitsForTheOldJobToGo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		linger    time.Duration
		printErrs []error
	}{
		{name: "already gone"},
		{name: "exits in 100ms", linger: 100 * time.Millisecond},
		{name: "exits in 2s", linger: 2 * time.Second},
		{name: "killed after the 5s exit timeout", linger: 6 * time.Second},
		{name: "print fails once before the job goes", linger: 300 * time.Millisecond, printErrs: []error{exitStatus(1)}},
	}
	for _, op := range unloadOps {
		for _, tc := range cases {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				home, paths := homeWithPlist(t)
				f := &fakeLaunchd{linger: tc.linger, printErrs: tc.printErrs, plistPath: paths.PlistPath}

				if err := op.run(context.Background(), t, home, f); err != nil {
					t.Fatalf("%s: %v (calls %v)", op.name, err, f.calls)
				}

				if f.clock != tc.linger {
					t.Errorf("waited %s, want %s", f.clock, tc.linger)
				}
				wantPrints := int(tc.linger/unloadPollInterval) + 1
				if got := f.count("print"); got != wantPrints {
					t.Errorf("prints = %d, want %d", got, wantPrints)
				}
				for i, seen := range f.atPrint {
					if seen != oldPlist {
						t.Fatalf("plist changed before the job was gone, at print %d: %q", i, seen)
					}
				}
				raw, err := os.ReadFile(paths.PlistPath)
				if op.name == "uninstall" {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("plist not removed: err=%v", err)
					}
					return
				}
				if err != nil || string(raw) == oldPlist {
					t.Errorf("plist not rewritten: %q, %v", raw, err)
				}
				if f.count("bootstrap") != 1 || f.calls[len(f.calls)-1] != "bootstrap" {
					t.Errorf("want one bootstrap, last: %v", f.calls)
				}
			})
		}
	}
}

func TestUnloadDeadlineLeavesThePlist(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		linger    time.Duration
		printErrs []error
		want      string
	}{
		{name: "job stays loaded", linger: time.Hour, want: "is still loaded 10s after bootout"},
		{name: "print keeps failing", printErrs: repeatErr(exitStatus(1), 1000), want: "launchctl print: print refused"},
		{name: "print fails without an exit code", printErrs: repeatErr(errors.New("signal: killed"), 1000), want: "signal: killed"},
	}
	for _, op := range unloadOps {
		for _, tc := range cases {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				home, paths := homeWithPlist(t)
				f := &fakeLaunchd{linger: tc.linger, printErrs: tc.printErrs}

				err := op.run(context.Background(), t, home, f)

				if !errors.Is(err, ErrLaunchctlFailed) {
					t.Fatalf("got %v, want ErrLaunchctlFailed", err)
				}
				for _, want := range []string{tc.want, "run the command again"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("got %q, want it to contain %q", err, want)
					}
				}
				if f.clock != unloadTimeout {
					t.Errorf("waited %s, want %s", f.clock, unloadTimeout)
				}
				if got := f.count("bootstrap"); got != 0 {
					t.Errorf("bootstraps = %d, want 0", got)
				}
				if raw, readErr := os.ReadFile(paths.PlistPath); readErr != nil || string(raw) != oldPlist {
					t.Errorf("plist = %q, %v; want it untouched", raw, readErr)
				}
			})
		}
	}

	t.Run("fresh install writes no plist", func(t *testing.T) {
		t.Parallel()
		home := privateTempDir(t)
		if err := installWith(context.Background(), t, home, &fakeLaunchd{linger: time.Hour}); !errors.Is(err, ErrLaunchctlFailed) {
			t.Fatalf("got %v, want ErrLaunchctlFailed", err)
		}
		paths, err := Paths(home)
		if err != nil {
			t.Fatalf("Paths: %v", err)
		}
		if _, err := os.Lstat(paths.PlistPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("plist written: err=%v", err)
		}
	})
}

func TestUnloadWaitHonoursCancellation(t *testing.T) {
	t.Parallel()

	for _, op := range unloadOps {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			home, paths := homeWithPlist(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			f := &fakeLaunchd{linger: time.Hour, onSleep: cancel}

			if err := op.run(ctx, t, home, f); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}
			if f.count("print") != 1 || f.count("bootstrap") != 0 {
				t.Errorf("calls after cancellation: %v", f.calls)
			}
			if raw, err := os.ReadFile(paths.PlistPath); err != nil || string(raw) != oldPlist {
				t.Errorf("plist = %q, %v; want it untouched", raw, err)
			}
		})
	}

	// The job is already gone, so no sleep follows to notice the cancellation.
	for _, op := range unloadOps {
		t.Run(op.name+"/during the print that finds the job gone", func(t *testing.T) {
			t.Parallel()
			home, paths := homeWithPlist(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			f := &fakeLaunchd{onPrint: cancel}

			if err := op.run(ctx, t, home, f); !errors.Is(err, context.Canceled) {
				t.Errorf("got %v, want context.Canceled", err)
			}
			if want := []string{"bootout", "print"}; !slices.Equal(f.calls, want) {
				t.Errorf("calls = %v, want %v", f.calls, want)
			}
			if raw, err := os.ReadFile(paths.PlistPath); err != nil || string(raw) != oldPlist {
				t.Errorf("plist = %q, %v; want it untouched", raw, err)
			}
		})
	}

	t.Run("during a bootstrap retry", func(t *testing.T) {
		t.Parallel()
		home, _ := homeWithPlist(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		f := &fakeLaunchd{bootstrapErrs: repeatErr(exitStatus(5), 1000), onSleep: cancel}

		if err := installWith(ctx, t, home, f); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if got := f.count("bootstrap"); got != 1 {
			t.Errorf("bootstraps = %d, want 1", got)
		}
	})
}

func TestBootstrapRetry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// notLoaded makes bootout report that there was no job.
		notLoaded      bool
		linger         time.Duration
		errs           []error
		wantBootstraps int
		wantClock      time.Duration
		wantErr        bool
		wantAdvice     bool
	}{
		{
			name: "I/O error just after the job went", errs: repeatErr(exitStatus(5), 2),
			wantBootstraps: 3, wantClock: 2 * unloadPollInterval,
		},
		{
			name: "I/O error until the deadline", errs: repeatErr(exitStatus(5), 1000),
			wantBootstraps: int(unloadTimeout/unloadPollInterval) + 1, wantClock: unloadTimeout,
			wantErr: true, wantAdvice: true,
		},
		{
			name: "deadline shared with the unload wait", linger: 9 * time.Second, errs: repeatErr(exitStatus(5), 1000),
			wantBootstraps: int(time.Second/unloadPollInterval) + 1, wantClock: unloadTimeout,
			wantErr: true, wantAdvice: true,
		},
		{name: "another exit code", errs: []error{exitStatus(37)}, wantBootstraps: 1, wantErr: true},
		{name: "no exit code", errs: []error{errors.New("signal: killed")}, wantBootstraps: 1, wantErr: true},
		{name: "I/O error with no job to unload", notLoaded: true, errs: []error{exitStatus(5)}, wantBootstraps: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, paths := homeWithPlist(t)
			f := &fakeLaunchd{linger: tc.linger, bootstrapErrs: tc.errs}
			var runner Runner = f
			if tc.notLoaded {
				runner = &fakeRunner{runFn: func(ctx context.Context, args ...string) (string, string, error) {
					stdout, stderr, err := f.Run(ctx, args...)
					if args[0] == "bootout" {
						return serviceNotFound()
					}
					return stdout, stderr, err
				}}
			}
			bin := makeFakeExecutable(t, privateTempDir(t), "doorman")

			_, err := Install(context.Background(), InstallOptions{
				HomeDir: home, BinaryPath: bin, UID: 501, Runner: runner, Now: f.now, Sleep: f.sleep,
			})

			if tc.wantErr != errors.Is(err, ErrLaunchctlFailed) || (!tc.wantErr && err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got := err != nil && strings.Contains(err.Error(), "run the command again"); got != tc.wantAdvice {
				t.Errorf("advice to run again = %v, want %v: %v", got, tc.wantAdvice, err)
			}
			if got := f.count("bootstrap"); got != tc.wantBootstraps {
				t.Errorf("bootstraps = %d, want %d", got, tc.wantBootstraps)
			}
			if f.clock != tc.wantClock {
				t.Errorf("waited %s, want %s", f.clock, tc.wantClock)
			}
			if _, err := os.Lstat(paths.PlistPath); err != nil {
				t.Errorf("pre-existing plist removed: %v", err)
			}
		})
	}
}

func TestSleepContext(t *testing.T) {
	t.Parallel()

	if err := sleepContext(context.Background(), 0); err != nil {
		t.Errorf("elapsed sleep: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled sleep: got %v, want context.Canceled", err)
	}
}

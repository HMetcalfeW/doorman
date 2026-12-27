package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
)

const (
	eventsCheckName  = "event_subscriptions"
	eventsOffConfig  = `{"schema":"doorman.config.v1","events":{"enabled":false}}`
	eventsOnConfig   = `{"schema":"doorman.config.v1","events":{"enabled":true}}`
	eventsBadConfig  = `{"schema":"doorman.config.v1","events":{"enabled":"no"}}`
	eventsGuidanceIs = "This account does not have the event subscriptions preview. " +
		"Set events.enabled to false in ~/.config/doorman/config.json to silence wait's events message; wait polls either way."
)

// eventGH answers doctor's gh calls and records those of `gh event`.
type eventGH struct {
	calls [][]string
	list  func(ctx context.Context) (ghexec.Result, error)
}

func (g *eventGH) Run(ctx context.Context, args []string) (ghexec.Result, error) {
	switch args[0] {
	case "--version":
		return ghexec.Result{Stdout: []byte("gh version 2.106.1 (2026-12-03)\n")}, nil
	case "event":
		g.calls = append(g.calls, slices.Clone(args))
		return g.list(ctx)
	default:
		return ghexec.Result{}, nil
	}
}

func eventList(stdout string) func(context.Context) (ghexec.Result, error) {
	return func(context.Context) (ghexec.Result, error) {
		return ghexec.Result{Stdout: []byte(stdout)}, nil
	}
}

func eventFailure(err error) func(context.Context) (ghexec.Result, error) {
	return func(context.Context) (ghexec.Result, error) {
		return ghexec.Result{}, err
	}
}

func eventIDs(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"SUB_SECRET_%d"}`, i)
	}
	return "[" + strings.Join(items, ",") + "]"
}

func makeEventDoctorDeps(t *testing.T, userConfig string, gh *eventGH) (Dependencies, string) {
	t.Helper()
	home := t.TempDir()
	if userConfig != "" {
		writeEventConfig(t, home, "config.json", userConfig)
	}
	deps := makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{})
	deps.GHRunnerFactory = func(string, string) (ghexec.Runner, string, func(), error) {
		return gh, "/opt/homebrew/bin/gh", nil, nil
	}
	return deps, home
}

func writeEventConfig(t *testing.T, home, name, body string) string {
	t.Helper()
	dir := config.DefaultConfigDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// runEventDoctor runs doctor once in text and once in JSON, checks that neither
// form carries anything gh printed, and returns both.
func runEventDoctor(t *testing.T, deps Dependencies, wantCode int, args ...string) (string, DoctorReport) {
	t.Helper()
	run := func(extra ...string) string {
		var stdout, stderr bytes.Buffer
		argv := append(append([]string{"doctor"}, args...), extra...)
		if code := Run(argv, &stdout, &stderr, deps); code != wantCode {
			t.Fatalf("%v code = %d, want %d (out=%s err=%s)", argv, code, wantCode, stdout.String(), stderr.String())
		}
		for _, leak := range []string{"SUB_SECRET", "sub_ID", "https://", "HTTP ", "gh event subscription"} {
			if strings.Contains(stdout.String()+stderr.String(), leak) {
				t.Errorf("%v output carries %q: %s%s", argv, leak, stdout.String(), stderr.String())
			}
		}
		return stdout.String()
	}

	text := run()
	var report DoctorReport
	raw := run("--json")
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatalf("unmarshal doctor report: %v (%s)", err, raw)
	}
	return text, report
}

func findEventCheck(report DoctorReport) (DoctorCheck, bool) {
	for _, c := range report.Checks {
		if c.Name == eventsCheckName {
			return c, true
		}
	}
	return DoctorCheck{}, false
}

func assertEventCheck(t *testing.T, text string, report DoctorReport, want DoctorCheck) {
	t.Helper()
	got, ok := findEventCheck(report)
	if !ok {
		t.Fatalf("no %s check in %+v", eventsCheckName, report.Checks)
	}
	if got != want {
		t.Errorf("JSON check = %+v, want %+v", got, want)
	}
	lines := fmt.Sprintf("[%s] %s: %s\n", strings.ToUpper(want.Status), want.Name, want.Detail)
	if want.Guidance != "" {
		lines += fmt.Sprintf("       guidance: %s\n", want.Guidance)
	}
	if !strings.Contains(text, lines) {
		t.Errorf("text output lacks %q:\n%s", lines, text)
	}
	if want.Guidance == "" && strings.Contains(text, lines+"       guidance:") {
		t.Errorf("unexpected guidance under %q:\n%s", lines, text)
	}
}

func TestDoctorEventSubscriptions(t *testing.T) {
	t.Parallel()

	fromSource := func(name string, status int) func(context.Context) (ghexec.Result, error) {
		stderr, err := os.ReadFile(filepath.Join("..", "events", "testdata", name))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		return eventFailure(&ghexec.ExitError{ExitCode: status, Stderr: stderr})
	}
	pass := func(detail string) DoctorCheck {
		return DoctorCheck{Name: eventsCheckName, Status: "pass", Detail: detail}
	}
	warn := func(word string) DoctorCheck {
		return DoctorCheck{Name: eventsCheckName, Status: "warn", Detail: "unavailable (" + word + ")"}
	}
	notEnabled := warn("not_enabled")
	notEnabled.Guidance = eventsGuidanceIs

	cases := []struct {
		name   string
		config string
		list   func(context.Context) (ghexec.Result, error)
		want   DoctorCheck
	}{
		{"none listed", "", eventList("[]"), pass("available, 0 listed")},
		{"some listed", "", eventList(eventIDs(3)), pass("available, 3 listed")},
		{"under the cap", "", eventList(eventIDs(99)), pass("available, 99 listed")},
		{"at the cap", "", eventList(eventIDs(100)), pass("available, 100 or more listed")},
		{"enabled by name", eventsOnConfig, eventList(eventIDs(1)), pass("available, 1 listed")},
		{"not enabled", "", fromSource("from-source-not-enabled.stderr.txt", 1), notEnabled},
		{"not enabled with error item", "", fromSource("from-source-not-enabled-with-error-item.stderr.txt", 1), notEnabled},
		{"rejected token", "", fromSource("from-source-auth-401-login.stderr.txt", 1), warn("auth")},
		{"no login", "", fromSource("from-source-auth-none.stderr.txt", 4), warn("auth")},
		{"limit", "", fromSource("from-source-limit.stderr.txt", 1), warn("limit")},
		{"deleted", "", fromSource("from-source-deleted.stderr.txt", 1), warn("deleted")},
		{"other failure", "", fromSource("from-source-not-found-pull-request.stderr.txt", 1), warn("list_failed")},
		{"timed out", "", eventFailure(ghexec.ErrTimedOut), warn("list_failed")},
		{"could not start", "", eventFailure(errors.New("start gh: https://example.invalid")), warn("list_failed")},
		{"empty stdout", "", eventList(""), warn("list_failed")},
		{"not a list", "", eventList(`{"id":"SUB_SECRET_0"}`), warn("list_failed")},
		{"truncated list", "", eventList(`[{"id":"SUB_SECRET_0"}`), warn("list_failed")},
	}
	wantArgs := []string{"event", "subscription", "list", "--limit", "100", "--json", "id"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := &eventGH{list: tc.list}
			deps, _ := makeEventDoctorDeps(t, tc.config, gh)

			text, report := runEventDoctor(t, deps, ExitOK)
			assertEventCheck(t, text, report, tc.want)
			if !report.OK {
				t.Errorf("report.OK = false, want true: %+v", report.Checks)
			}
			// One call for the text run and one for the JSON run.
			if len(gh.calls) != 2 {
				t.Fatalf("gh event calls = %v, want 2", gh.calls)
			}
			for _, call := range gh.calls {
				if !slices.Equal(call, wantArgs) {
					t.Errorf("gh args = %v, want %v", call, wantArgs)
				}
			}
		})
	}
}

func TestDoctorEventSubscriptionsOff(t *testing.T) {
	t.Parallel()

	skip := DoctorCheck{Name: eventsCheckName, Status: "skip", Detail: "events.enabled is false"}
	noCall := func(t *testing.T) *eventGH {
		t.Helper()
		return &eventGH{list: func(context.Context) (ghexec.Result, error) {
			t.Error("ran a gh event command with events off")
			return ghexec.Result{}, nil
		}}
	}

	t.Run("default config file", func(t *testing.T) {
		t.Parallel()
		deps, _ := makeEventDoctorDeps(t, eventsOffConfig, noCall(t))
		text, report := runEventDoctor(t, deps, ExitOK)
		assertEventCheck(t, text, report, skip)
	})

	t.Run("explicit config file", func(t *testing.T) {
		t.Parallel()
		deps, home := makeEventDoctorDeps(t, eventsOnConfig, noCall(t))
		path := writeEventConfig(t, home, "off.json", eventsOffConfig)
		text, report := runEventDoctor(t, deps, ExitOK, "--config", path)
		assertEventCheck(t, text, report, skip)
	})

	t.Run("without gh", func(t *testing.T) {
		t.Parallel()
		deps, _ := makeEventDoctorDeps(t, eventsOffConfig, noCall(t))
		deps.GHRunnerFactory = func(string, string) (ghexec.Runner, string, func(), error) {
			return nil, "", nil, ghexec.ErrGHNotFound
		}
		text, report := runEventDoctor(t, deps, ExitPolicyError)
		assertEventCheck(t, text, report, skip)
	})
}

func TestDoctorEventSubscriptionsNotChecked(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		config string
		noGH   bool
	}{
		{name: "invalid user config", config: eventsBadConfig},
		{name: "gh not found", noGH: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := &eventGH{list: eventList("[]")}
			deps, _ := makeEventDoctorDeps(t, tc.config, gh)
			if tc.noGH {
				deps.GHRunnerFactory = func(string, string) (ghexec.Runner, string, func(), error) {
					return nil, "", nil, ghexec.ErrGHNotFound
				}
			}

			text, report := runEventDoctor(t, deps, ExitPolicyError)
			if c, ok := findEventCheck(report); ok {
				t.Errorf("unexpected check %+v", c)
			}
			if strings.Contains(text, eventsCheckName) {
				t.Errorf("unexpected %s line:\n%s", eventsCheckName, text)
			}
			if len(gh.calls) != 0 {
				t.Errorf("gh event calls = %v, want none", gh.calls)
			}
		})
	}
}

func TestDoctorEventSubscriptionsSignal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sig  os.Signal
		want int
	}{
		{syscall.SIGINT, ExitSIGINT},
		{syscall.SIGTERM, ExitSIGTERM},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			t.Parallel()
			sigCh := make(chan os.Signal, 1)
			gh := &eventGH{list: func(ctx context.Context) (ghexec.Result, error) {
				sigCh <- tc.sig
				<-ctx.Done()
				return ghexec.Result{}, ctx.Err()
			}}
			deps, _ := makeEventDoctorDeps(t, "", gh)
			deps.SignalCh = sigCh

			var stdout, stderr bytes.Buffer
			if code := Run([]string{"doctor", "--json"}, &stdout, &stderr, deps); code != tc.want {
				t.Fatalf("code = %d, want %d", code, tc.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("expected no report after a signal, got %s", stdout.String())
			}
		})
	}
}

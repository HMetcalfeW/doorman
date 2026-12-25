package cli

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/HMetcalfeW/doorman/internal/externalwire"
	"github.com/HMetcalfeW/doorman/internal/ghexec"
	"github.com/HMetcalfeW/doorman/internal/github"
)

// helpFlagDefaults is every accepted flag of each command and its default, as
// help prints it.
var helpFlagDefaults = map[string]map[string]string{
	"status": {
		"host": `"github.com"`, "repo": `""`, "workdir": `""`, "repo-id": `""`, "pr": `""`,
		"head": `""`, "base": `"main"`, "phase": `"review"`, "config": `""`,
	},
	"wait": {
		"host": `"github.com"`, "repo": `""`, "workdir": `""`, "repo-id": `""`, "pr": `""`,
		"head": `""`, "base": `"main"`, "phase": `""`, "timeout": `"8m0s"`, "config": `""`,
		"exit-on-human-gate": "false",
	},
	"doctor": {
		"host": `"github.com"`, "repo": `""`, "pr": `""`, "config": `""`, "json": "false",
		"require-bellhop": "false",
	},
	"track add": {
		"host": `"github.com"`, "repo": `""`, "workdir": `""`, "pr": `""`, "head": `""`,
		"base": `"main"`, "worktree": `""`, "workstream": `""`, "phase": `"merge"`,
	},
	"track remove": {
		"host": `"github.com"`, "repo": `""`, "repo-id": `""`, "pr": `""`, "watch-uid": `""`,
	},
	"track list":      {"json": "false"},
	"sweep run":       {"interval": `"1m0s"`, "idle-exit": "false", "once": "false", "log-file": `""`},
	"sweep status":    {"json": "false"},
	"sweep install":   {"interval": `"60s"`, "bin": `""`, "json": "false"},
	"sweep uninstall": {"json": "false"},
	"track":           {},
	"sweep":           {},
	"version":         {},
	"help":            {},
}

type trapSeams struct{ t *testing.T }

func (s trapSeams) Run(context.Context, []string) (ghexec.Result, error) {
	s.t.Error("help ran gh")
	return ghexec.Result{}, nil
}

func (s trapSeams) SendSnapshot(context.Context, string, []byte) (externalwire.Ack, error) {
	s.t.Error("help sent a snapshot")
	return externalwire.Ack{}, nil
}

type trapLaunchd struct{ t *testing.T }

func (l trapLaunchd) Run(context.Context, ...string) (string, string, error) {
	l.t.Error("help ran launchctl")
	return "", "", nil
}

// makeTrapDeps fails the test if a command reaches any seam that leads to the
// home directory, a subprocess or a socket.
func makeTrapDeps(t *testing.T, home string) Dependencies {
	t.Helper()
	trap := trapSeams{t: t}
	return Dependencies{
		Version: "0.1.0-test",
		HomeDir: func() (string, error) {
			t.Error("help resolved the home directory")
			return home, nil
		},
		AmbientEnv: func() map[string]string {
			t.Error("help read the environment")
			return map[string]string{}
		},
		Clock:       newFakeClock(1700000000),
		RandFloat64: func() float64 { return 0.5 },
		FetcherFactory: func(FetcherOptions) (github.SnapshotFetcher, func(), error) {
			t.Error("help built a fetcher")
			return &fakeFetcher{}, nil, nil
		},
		GHRunnerFactory: func(string, string) (ghexec.Runner, string, func(), error) {
			t.Error("help built a gh runner")
			return trap, "/nonexistent/gh", nil, nil
		},
		OriginResolver: func(context.Context, string) (string, string, string, error) {
			t.Error("help resolved a git origin")
			return "", "", "", nil
		},
		SocketPinger: func(context.Context, string) error {
			t.Error("help pinged a socket")
			return nil
		},
		ExternalSender: trap,
		LaunchdRunner:  trapLaunchd{t: t},
		ExecPath: func() (string, error) {
			t.Error("help resolved the executable")
			return "", nil
		},
		UID: func() int {
			t.Error("help read the uid")
			return 501
		},
	}
}

// parseHelpFlags returns the flag names and defaults listed in a usage text.
func parseHelpFlags(t *testing.T, usage string) map[string]string {
	t.Helper()
	got := map[string]string{}
	lines := strings.Split(usage, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "  --") {
			continue
		}
		name := strings.Fields(strings.TrimPrefix(line, "  --"))[0]
		if i+1 >= len(lines) {
			t.Fatalf("flag --%s has no description", name)
		}
		desc, def, found := strings.Cut(lines[i+1], " (default ")
		if !found || strings.TrimSpace(desc) == "" {
			t.Fatalf("flag --%s line lacks a description or default: %q", name, lines[i+1])
		}
		got[name] = strings.TrimSuffix(def, ")")
	}
	return got
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Errorf("help wrote %d entries under home, want none", len(entries))
	}
}

func TestHelpListsEveryFlagAndDoesNothingElse(t *testing.T) {
	t.Parallel()

	covered := slices.Sorted(maps.Keys(helpFlagDefaults))
	if known := slices.Sorted(maps.Keys(commandHelps)); !slices.Equal(covered, known) {
		t.Fatalf("test covers %v, commands with help are %v", covered, known)
	}

	for path, wantFlags := range helpFlagDefaults {
		words := strings.Fields(path)
		for form, args := range map[string][]string{
			"long flag":    append(slices.Clone(words), "--help"),
			"short flag":   append(slices.Clone(words), "-h"),
			"help command": append([]string{"help"}, words...),
		} {
			t.Run(path+"/"+form, func(t *testing.T) {
				t.Parallel()
				home := t.TempDir()
				var out, errBuf bytes.Buffer

				code := Run(args, &out, &errBuf, makeTrapDeps(t, home))

				if code != ExitOK || errBuf.Len() != 0 {
					t.Fatalf("Run(%q) = %d, stderr %q; want %d and empty stderr", args, code, errBuf.String(), ExitOK)
				}
				if prefix := "Usage: doorman " + path; !strings.HasPrefix(out.String(), prefix) {
					t.Errorf("stdout %q does not start with %q", out.String(), prefix)
				}
				if got := parseHelpFlags(t, out.String()); !maps.Equal(got, wantFlags) {
					t.Errorf("flags and defaults = %v, want %v", got, wantFlags)
				}
				assertDirEmpty(t, home)
			})
		}
	}
}

func TestHelpRequestedAmongActionFlagsDoesNotAct(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"wait":            {"wait", "--repo", "owner/repo", "--pr", "1", "--head", cliHeadOID, "--phase", "review", "--help"},
		"track add":       {"track", "add", "--repo", "owner/repo", "--pr", "1", "--head", cliHeadOID, "-h"},
		"track remove":    {"track", "remove", "--repo-id", "1", "--pr", "1", "--help"},
		"sweep run":       {"sweep", "run", "--once", "--help"},
		"sweep install":   {"sweep", "install", "--interval", "60s", "--help"},
		"sweep uninstall": {"sweep", "uninstall", "--json", "--help"},
		"invalid values":  {"status", "--pr", "010", "--config", "relative.json", "--help"},
		"single dash":     {"doctor", "-help"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			var out, errBuf bytes.Buffer

			code := Run(args, &out, &errBuf, makeTrapDeps(t, home))

			if code != ExitOK || errBuf.Len() != 0 || !strings.HasPrefix(out.String(), "Usage: doorman ") {
				t.Fatalf("Run(%q) = %d, stdout %q, stderr %q", args, code, out.String(), errBuf.String())
			}
			assertDirEmpty(t, home)
		})
	}
}

func TestHelpIgnoresInvalidConfig(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "doorman")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	var out, errBuf bytes.Buffer

	code := Run([]string{"status", "--help"}, &out, &errBuf, makeTestDeps(t, home, newFakeClock(1700000000), &fakeFetcher{}))

	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("status --help = %d, stderr %q", code, errBuf.String())
	}
}

func TestHelpSummaries(t *testing.T) {
	t.Parallel()

	usage := func(t *testing.T, args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if code := Run(args, &out, &errBuf, makeTrapDeps(t, t.TempDir())); code != ExitOK {
			t.Fatalf("Run(%q) = %d, stderr %q", args, code, errBuf.String())
		}
		return strings.Join(strings.Fields(out.String()), " ")
	}
	const note = "With no reviewers configured (in config.json or the base branch's .doorman.json), a pass checks no reviewer or score."

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"status", "--help"}, []string{note}},
		{[]string{"wait", "--help"}, []string{note}},
		{[]string{"track", "--help"}, []string{"add Register", "remove Remove", "list Show"}},
		{[]string{"sweep", "-h"}, []string{"run Run", "status Report", "install Install", "uninstall Unload"}},
		{[]string{"help"}, []string{"Usage: doorman <command>", `"doorman help <command> [<subcommand>]"`}},
		{[]string{"--help"}, []string{"Usage: doorman <command>"}},
		{[]string{"version", "--help"}, []string{"Print the doorman version."}},
		{[]string{"help", "--help"}, []string{"Usage: doorman help [<command> [<subcommand>]]"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			got := usage(t, tc.args...)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("usage %q missing %q", got, want)
				}
			}
		})
	}

	t.Run("track list makes no pass claim", func(t *testing.T) {
		t.Parallel()
		if got := usage(t, "track", "list", "--help"); strings.Contains(got, "reviewer") {
			t.Errorf("usage %q mentions reviewers", got)
		}
	})
}

func TestHelpRejectsUnknownInput(t *testing.T) {
	t.Parallel()

	type testCase struct {
		args       []string
		wantStderr string
	}
	cases := []testCase{
		{[]string{"track"}, "Usage: doorman track <add|remove|list> [flags]"},
		{[]string{"sweep"}, "Usage: doorman sweep <run|status|install|uninstall> [flags]"},
		{[]string{"track", "bogus"}, `doorman track: unknown subcommand "bogus"`},
		{[]string{"sweep", "bogus"}, `doorman sweep: unknown subcommand "bogus"`},
		{[]string{"track", "--bogus"}, `doorman track: unknown subcommand "--bogus"`},
		{[]string{"bogus", "--help"}, `doorman: unknown command "bogus"`},
		{[]string{"help", "bogus"}, "doorman: unexpected arguments after help"},
		{[]string{"help", "track", "bogus"}, "doorman: unexpected arguments after help"},
		{[]string{"help", "wait", "extra"}, "doorman: unexpected arguments after help"},
		{[]string{"help", "wait", "--bogus"}, "doorman: unexpected arguments after help"},
		{[]string{"--help", "wait"}, "doorman: unexpected arguments after --help"},
		{[]string{"-h", "wait"}, "doorman: unexpected arguments after -h"},
		{[]string{"version", "extra"}, "doorman: unexpected arguments after version"},
		{[]string{"version", "extra", "--help"}, "doorman: unexpected arguments after version"},
		{[]string{"wait", "extra", "--help"}, "doorman wait: unexpected positional arguments"},
	}
	for path := range helpFlagDefaults {
		if len(helpFlagDefaults[path]) == 0 {
			continue
		}
		for _, extra := range [][]string{{"--bogus"}, {"--bogus", "--help"}} {
			cases = append(cases, testCase{
				args:       append(strings.Fields(path), extra...),
				wantStderr: "doorman " + path + ": flag provided but not defined: -bogus",
			})
		}
	}

	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			var out, errBuf bytes.Buffer

			code := Run(tc.args, &out, &errBuf, makeTrapDeps(t, home))

			if code != ExitPolicyError || out.Len() != 0 {
				t.Fatalf("Run(%q) = %d, stdout %q; want %d and empty stdout", tc.args, code, out.String(), ExitPolicyError)
			}
			if !strings.Contains(errBuf.String(), tc.wantStderr) {
				t.Errorf("stderr %q missing %q", errBuf.String(), tc.wantStderr)
			}
			assertDirEmpty(t, home)
		})
	}
}

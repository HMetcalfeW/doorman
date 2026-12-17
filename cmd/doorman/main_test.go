package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunCLI(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"version_cmd", []string{"version"}, ExitOK, "doorman " + version, ""},
		{"version_flag", []string{"--version"}, ExitOK, "doorman " + version, ""},
		{"version_short_flag", []string{"-version"}, ExitOK, "doorman " + version, ""},
		{"help_cmd", []string{"help"}, ExitOK, "Usage: doorman <command>", ""},
		{"help_flag", []string{"--help"}, ExitOK, "Usage: doorman <command>", ""},
		{"help_short", []string{"-h"}, ExitOK, "Usage: doorman <command>", ""},
		{"no_args", nil, ExitUsage, "", "Usage: doorman <command>"},
		{"unknown_cmd", []string{"bogus"}, ExitUsage, "", "unknown command"},
		{"extra_args_version", []string{"version", "extra"}, ExitUsage, "", "unexpected arguments"},
		{"extra_args_help", []string{"help", "extra"}, ExitUsage, "", "unexpected arguments"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			got := run(tc.args, &stdout, &stderr)
			if got != tc.wantCode {
				t.Errorf("exit code = %d, want %d", got, tc.wantCode)
			}
			if got == 2 {
				t.Errorf("exit code must never be 2")
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout %q missing %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStdout == "" && stdout.Len() != 0 {
				t.Errorf("expected empty stdout, got %q", stdout.String())
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr %q missing %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantStderr == "" && stderr.Len() != 0 {
				t.Errorf("expected empty stderr, got %q", stderr.String())
			}
		})
	}
}

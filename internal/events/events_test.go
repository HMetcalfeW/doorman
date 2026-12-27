package events

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/HMetcalfeW/doorman/internal/ghexec"
)

const testPRURL = "https://github.com/OWNER/REPO/pull/1"

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return raw
}

func TestListenArgs(t *testing.T) {
	t.Parallel()

	want := []string{
		"event", "listen",
		"--resource", testPRURL,
		"--event", "com.github.pull_request.check_suite.status.changed.v1," +
			"com.github.pull_request.head.changed.v1," +
			"com.github.pull_request.merge_conflict.v1," +
			"com.github.pull_request.review.submitted.v1," +
			"com.github.pull_request.state.changed.v1",
		"--follow",
		"--timeout", "120s",
	}
	got := ListenArgs(testPRURL)
	if !slices.Equal(got, want) {
		t.Fatalf("ListenArgs = %q, want %q", got, want)
	}
	if slices.Contains(got, "--count") {
		t.Error("--count cannot be used with --follow")
	}
}

func TestWakes(t *testing.T) {
	t.Parallel()

	captured := bytes.TrimSuffix(fixture(t, "captured-event-check-suite-success.stdout.jsonl"), []byte("\n"))
	if !Wakes(captured) {
		t.Errorf("captured event does not wake: %s", captured)
	}
	for _, kind := range eventTypes {
		if !Wakes([]byte(`{"type":"` + kind + `"}`)) {
			t.Errorf("%s does not wake", kind)
		}
	}

	known := eventTypes[0]
	quiet := map[string]string{
		"empty":              "",
		"prose":              "Listening for events.",
		"truncated object":   string(captured[:len(captured)-1]),
		"two objects":        `{"type":"` + known + `"}{"type":"` + known + `"}`,
		"array":              `[{"type":"` + known + `"}]`,
		"bare string":        `"` + known + `"`,
		"null":               "null",
		"no type":            `{"id":"1"}`,
		"unknown type":       `{"type":"com.github.pull_request.opened.v1"}`,
		"type prefix":        `{"type":"com.github.pull_request."}`,
		"type not a string":  `{"type":["` + known + `"]}`,
		"null type":          `{"type":null}`,
		"key in other case":  `{"Type":"` + known + `"}`,
		"type only nested":   `{"data":{"type":"` + known + `"}}`,
		"later type unknown": `{"type":"` + known + `","type":"x"}`,
	}
	for name, line := range quiet {
		if Wakes([]byte(line)) {
			t.Errorf("%s wakes: %s", name, line)
		}
	}
}

func TestSupervisorStreamDrivesLease(t *testing.T) {
	t.Parallel()

	event, err := filepath.Abs(filepath.Join("testdata", "captured-event-check-suite-success.stdout.jsonl"))
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	tests := []struct {
		name     string
		end      string
		wantWord Word
		wantFell bool
	}{
		{"lease end keeps events on", "exit 8", "", false},
		{"failure turns them off", "echo 'HTTP 401: Bad credentials' >&2; exit 1", WordAuth, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := filepath.Join(t.TempDir(), "gh")
			body := "#!/bin/sh\n[ \"$1 $2 $4\" = \"event listen " + testPRURL + "\" ] || exit 2\n" +
				"cat '" + event + "'\n" + tc.end + "\n"
			// A fork during the write would leave Linux refusing the exec with ETXTBSY.
			syscall.ForkLock.RLock()
			err := os.WriteFile(script, []byte(body), 0o700)
			syscall.ForkLock.RUnlock()
			if err != nil {
				t.Fatalf("write fake gh: %v", err)
			}
			sup := ghexec.NewSupervisor(ghexec.Options{
				GHBinary:   script,
				HomeDir:    t.TempDir(),
				AmbientEnv: map[string]string{},
			})
			t.Cleanup(sup.Close)
			var source Source = sup

			var lease Lease
			st, err := source.Start(context.Background(), ListenArgs(testPRURL))
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			lease.Started(time.Unix(1700000000, 0))
			select {
			case <-st.Done():
			case <-time.After(30 * time.Second):
				t.Fatal("listener did not finish")
			}
			if line := <-st.Lines(); !Wakes(line) {
				t.Errorf("line does not wake: %s", line)
			}
			status, stderr := st.Exit()
			word, fell := lease.Exited(status, stderr)
			if word != tc.wantWord || fell != tc.wantFell {
				t.Errorf("Exited(%d, %q) = (%q, %v), want (%q, %v)",
					status, strings.TrimSpace(string(stderr)), word, fell, tc.wantWord, tc.wantFell)
			}
		})
	}
}

package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const readmeExampleMarker = "<!-- config-example -->\n```json\n"

func readmeConfigExample(readme string) (string, error) {
	_, rest, ok := strings.Cut(readme, readmeExampleMarker)
	if !ok {
		return "", errors.New("no JSON block follows the config-example marker")
	}
	body, _, ok := strings.Cut(rest, "\n```\n")
	if !ok {
		return "", errors.New("config example block is not terminated")
	}
	return body, nil
}

func loadREADMEExample(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	example, err := readmeConfigExample(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return example
}

func TestREADMEConfigExampleParses(t *testing.T) {
	t.Parallel()

	cfg, err := ParseUserConfig([]byte(loadREADMEExample(t)))
	if err != nil {
		t.Fatalf("README config example is invalid: %v", err)
	}

	host, ok := cfg.Hosts[DefaultHost]
	if !ok {
		t.Fatalf("README config example has no %s host", DefaultHost)
	}
	modes := map[ReviewerMode]bool{}
	for _, r := range host.Reviewers {
		modes[r.Mode] = true
	}
	for _, mode := range []ReviewerMode{ReviewerModeFormalReview, ReviewerModeCheckRun, ReviewerModeCommentScore} {
		if !modes[mode] {
			t.Errorf("README config example has no %s reviewer", mode)
		}
	}
}

func TestREADMEConfigExampleSetsEveryKey(t *testing.T) {
	t.Parallel()

	var root map[string]any
	if err := json.Unmarshal([]byte(loadREADMEExample(t)), &root); err != nil {
		t.Fatalf("decode example: %v", err)
	}
	object := func(parent map[string]any, key string) map[string]any {
		child, ok := parent[key].(map[string]any)
		if !ok {
			t.Fatalf("README config example: %q is not an object", key)
		}
		return child
	}
	host := object(object(root, "hosts"), DefaultHost)

	for _, section := range []struct {
		name    string
		got     map[string]any
		allowed map[string]struct{}
	}{
		{"top level", root, userTopAllowedKeys},
		{"poll", object(root, "poll"), pollAllowedKeys},
		{"policy", object(root, "policy"), policyAllowedKeys},
		{"notify", object(root, "notify"), notifyAllowedKeys},
		{"events", object(root, "events"), eventsAllowedKeys},
		{"host", host, hostAllowedKeys},
		{"checks", object(host, "checks"), checksAllowedKeys},
		{"threads", object(host, "threads"), threadsAllowedKeys},
	} {
		for key := range section.allowed {
			if _, ok := section.got[key]; !ok {
				t.Errorf("README config example omits %s key %q", section.name, key)
			}
		}
	}
}

func TestREADMEConfigExampleRejectsBrokenInput(t *testing.T) {
	t.Parallel()

	for name, readme := range map[string]string{
		"no marker":      "```json\n{}\n```\n",
		"no block":       "<!-- config-example -->\n\ntext\n",
		"unterminated":   readmeExampleMarker + "{}\n",
		"different lang": "<!-- config-example -->\n```text\n{}\n```\n",
	} {
		if _, err := readmeConfigExample(readme); err == nil {
			t.Errorf("%s: extraction succeeded", name)
		}
	}

	example := loadREADMEExample(t)
	for name, change := range map[string][2]string{
		"unknown key":    {`"schema"`, `"unknown_key": 1, "schema"`},
		"wrong schema":   {`doorman.config.v1`, `doorman.config.v0`},
		"missing group":  {`(?P<score>`, `(`},
		"trailing comma": {`"block" }`, `"block", }`},
	} {
		if !strings.Contains(example, change[0]) {
			t.Errorf("%s: example no longer contains %q", name, change[0])
			continue
		}
		broken := strings.Replace(example, change[0], change[1], 1)
		if _, err := ParseUserConfig([]byte(broken)); err == nil {
			t.Errorf("%s: broken example parsed", name)
		}
	}
}

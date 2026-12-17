package strictjson

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestParseValidValuesAndTypeDistinction(t *testing.T) {
	t.Parallel()

	input := []byte(" \t\r\n" + `{
		"null_v": null,
		"bool_t": true,
		"bool_f": false,
		"int_zero": 0,
		"int_neg_zero": -0,
		"int_max": 9223372036854775807,
		"int_min": -9223372036854775808,
		"float_dot": 1.0,
		"float_exp": 1e9,
		"float_neg_exp": -2.5E-3,
		"big_int": 99999999999999999999,
		"huge_exp": 1e500,
		"str_esc": "\"\\\/\b\f\n\r\t\u0041\uD83D\uDE80",
		"empty_obj": {},
		"empty_arr": [],
		"arr": [1, "two", false]
	}` + "\r\n ")

	val, err := Parse(input)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if val.Kind() != KindObject || val.Kind().String() != "object" {
		t.Fatalf("expected object kind, got %v", val.Kind())
	}
	obj, ok := val.Object()
	if !ok {
		t.Fatalf("expected Object() ok")
	}

	if !obj["null_v"].IsNull() || obj["null_v"].Kind().String() != "null" {
		t.Errorf("null_v mismatch")
	}
	if _, ok := obj["null_v"].Bool(); ok {
		t.Errorf("null_v should not be Bool")
	}
	if _, ok := obj["null_v"].String(); ok {
		t.Errorf("null_v should not be String")
	}
	if _, ok := obj["null_v"].Array(); ok {
		t.Errorf("null_v should not be Array")
	}
	if _, ok := obj["null_v"].Object(); ok {
		t.Errorf("null_v should not be Object")
	}
	if _, ok := obj["null_v"].RawNumber(); ok {
		t.Errorf("null_v should not be RawNumber")
	}

	if b, ok := obj["bool_t"].Bool(); !ok || !b || obj["bool_t"].Kind().String() != "bool" {
		t.Errorf("bool_t mismatch: %v, %v", b, ok)
	}
	if _, ok := obj["bool_t"].Int64(); ok {
		t.Errorf("bool_t must not coerce to Int64")
	}
	if _, ok := obj["bool_t"].Float64(); ok {
		t.Errorf("bool_t must not coerce to Float64")
	}
	if b, ok := obj["bool_f"].Bool(); !ok || b {
		t.Errorf("bool_f mismatch: %v, %v", b, ok)
	}

	if iv, ok := obj["int_max"].Int64(); !ok || iv != 9223372036854775807 {
		t.Errorf("int_max mismatch: %d, %v", iv, ok)
	}
	if iv, ok := obj["int_min"].Int64(); !ok || iv != -9223372036854775808 {
		t.Errorf("int_min mismatch: %d, %v", iv, ok)
	}
	if iv, ok := obj["int_neg_zero"].Int64(); !ok || iv != 0 {
		t.Errorf("int_neg_zero mismatch: %d, %v", iv, ok)
	}
	if obj["int_zero"].Kind().String() != "int64" {
		t.Errorf("int_zero kind name = %q", obj["int_zero"].Kind().String())
	}
	if fv, ok := obj["int_zero"].Float64(); !ok || fv != 0 {
		t.Errorf("int_zero Float64 mismatch: %v, %v", fv, ok)
	}
	if raw, ok := obj["int_zero"].RawNumber(); !ok || raw != "0" {
		t.Errorf("int_zero RawNumber = %q, %v", raw, ok)
	}

	// Fraction, exponent, and int64-overflow numbers must NOT satisfy Int64().
	for _, k := range []string{"float_dot", "float_exp", "float_neg_exp", "big_int", "huge_exp"} {
		v := obj[k]
		if v.Kind() != KindFloat64 || v.Kind().String() != "number" {
			t.Errorf("%s expected KindFloat64, got %v", k, v.Kind())
		}
		if _, ok := v.Int64(); ok {
			t.Errorf("%s must not satisfy Int64()", k)
		}
		if _, ok := v.RawNumber(); !ok {
			t.Errorf("%s should expose RawNumber()", k)
		}
	}
	if fv, ok := obj["float_dot"].Float64(); !ok || fv != 1.0 {
		t.Errorf("float_dot mismatch: %v, %v", fv, ok)
	}
	if fv, ok := obj["float_exp"].Float64(); !ok || fv != 1e9 {
		t.Errorf("float_exp mismatch: %v, %v", fv, ok)
	}
	if _, ok := obj["huge_exp"].Float64(); ok {
		t.Errorf("huge_exp should not be finite Float64")
	}

	wantStr := "\"\\/\b\f\n\r\tA🚀"
	if s, ok := obj["str_esc"].String(); !ok || s != wantStr || obj["str_esc"].Kind().String() != "string" {
		t.Errorf("str_esc = %q (%v), want %q", s, ok, wantStr)
	}

	if emptyObj, ok := obj["empty_obj"].Object(); !ok || len(emptyObj) != 0 {
		t.Errorf("empty_obj mismatch")
	}
	if emptyArr, ok := obj["empty_arr"].Array(); !ok || len(emptyArr) != 0 || obj["empty_arr"].Kind().String() != "array" {
		t.Errorf("empty_arr mismatch")
	}
	if arr, ok := obj["arr"].Array(); !ok || len(arr) != 3 {
		t.Errorf("arr mismatch")
	}
	if Kind(99).String() != "unknown" {
		t.Errorf("unknown Kind string mismatch")
	}
}

func TestParseExactCodePointKeyEquality(t *testing.T) {
	t.Parallel()

	// Canonically equivalent but UTF-8 byte-distinct keys must be accepted as distinct keys.
	distinctCases := []string{
		`{"e\u0301": 1, "\u00e9": 2}`,
		`{"K": 1, "\u212A": 2}`,
	}
	for _, tc := range distinctCases {
		val, err := Parse([]byte(tc))
		if err != nil {
			t.Fatalf("expected distinct code-point keys to parse (%s): %v", tc, err)
		}
		obj, ok := val.Object()
		if !ok || len(obj) != 2 {
			t.Fatalf("expected 2 distinct entries for %s, got %d", tc, len(obj))
		}
	}

	// Identical decoded UTF-8 keys (including via \uXXXX escape) must fail as duplicate keys.
	dupCases := []string{
		`{"source": "a", "source": "b"}`,
		`{"source": "a", "sourc\u0065": "b"}`,
		`{"nested": {"a": 1, "\u0061": 2}}`,
	}
	for _, tc := range dupCases {
		_, err := Parse([]byte(tc))
		if !errors.Is(err, ErrMalformedJSON) || !errors.Is(err, ErrDuplicateKey) {
			t.Errorf("expected ErrDuplicateKey for %s, got %v", tc, err)
		}
	}
}

func TestParseDepthBoundary(t *testing.T) {
	t.Parallel()

	depth16Arr := strings.Repeat("[", MaxDepth) + strings.Repeat("]", MaxDepth)
	if _, err := Parse([]byte(depth16Arr)); err != nil {
		t.Fatalf("depth %d array should succeed: %v", MaxDepth, err)
	}

	depth17Arr := strings.Repeat("[", MaxDepth+1) + strings.Repeat("]", MaxDepth+1)
	if _, err := Parse([]byte(depth17Arr)); !errors.Is(err, ErrMaxDepth) || !errors.Is(err, ErrMalformedJSON) {
		t.Errorf("depth %d array should fail with ErrMaxDepth, got %v", MaxDepth+1, err)
	}

	depth16Obj := strings.Repeat(`{"a":`, MaxDepth) + "1" + strings.Repeat("}", MaxDepth)
	if _, err := Parse([]byte(depth16Obj)); err != nil {
		t.Fatalf("depth %d object should succeed: %v", MaxDepth, err)
	}

	depth17Obj := strings.Repeat(`{"a":`, MaxDepth+1) + "1" + strings.Repeat("}", MaxDepth+1)
	if _, err := Parse([]byte(depth17Obj)); !errors.Is(err, ErrMaxDepth) || !errors.Is(err, ErrMalformedJSON) {
		t.Errorf("depth %d object should fail with ErrMaxDepth, got %v", MaxDepth+1, err)
	}
}

func TestParseRejectsMalformedInputs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		input   []byte
		wantErr error
	}{
		{"empty", []byte{}, ErrMalformedJSON},
		{"whitespace_only", []byte(" \t\r\n "), ErrMalformedJSON},
		{"utf8_bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{}`)...), ErrUTF8BOM},
		{"invalid_utf8_overlong", []byte{'{', '"', 'a', '"', ':', '"', 0xC0, 0xAF, '"', '}'}, ErrInvalidUTF8},
		{"invalid_utf8_surrogate", []byte{'{', '"', 'a', '"', ':', '"', 0xED, 0xA0, 0x80, '"', '}'}, ErrInvalidUTF8},
		{"invalid_utf8_high", []byte{0xFF}, ErrInvalidUTF8},
		{"trailing_token", []byte(`{} {}`), ErrTrailingData},
		{"trailing_comma_in_root", []byte(`1,`), ErrTrailingData},
		{"vertical_tab_ws", []byte{0x0B, '{', '}'}, ErrMalformedJSON},
		{"leading_plus_number", []byte(`+1`), ErrMalformedJSON},
		{"bare_minus", []byte(`-`), ErrMalformedJSON},
		{"minus_alpha", []byte(`-a`), ErrMalformedJSON},
		{"leading_zero", []byte(`01`), ErrMalformedJSON},
		{"trailing_dot", []byte(`1.`), ErrMalformedJSON},
		{"leading_dot", []byte(`.5`), ErrMalformedJSON},
		{"missing_exp_digits", []byte(`1e`), ErrMalformedJSON},
		{"missing_exp_digits_sign", []byte(`1e+`), ErrMalformedJSON},
		{"bad_literal_true", []byte(`trux`), ErrMalformedJSON},
		{"truncated_literal_true", []byte(`tru`), ErrMalformedJSON},
		{"bad_literal_false", []byte(`fals`), ErrMalformedJSON},
		{"bad_literal_null", []byte(`nul`), ErrMalformedJSON},
		{"unterminated_string", []byte(`"abc`), ErrMalformedJSON},
		{"unescaped_control", []byte{'"', 0x01, '"'}, ErrMalformedJSON},
		{"unterminated_escape", []byte(`"abc\`), ErrMalformedJSON},
		{"invalid_escape", []byte(`"\a"`), ErrMalformedJSON},
		{"truncated_u_escape", []byte(`"\u12"`), ErrMalformedJSON},
		{"invalid_hex_u_escape", []byte(`"\u123G"`), ErrMalformedJSON},
		{"lone_high_surrogate", []byte(`"\uD800"`), ErrMalformedJSON},
		{"lone_high_surrogate_followed_by_ascii", []byte(`"\uD800x"`), ErrMalformedJSON},
		{"high_surrogate_bad_low_hex", []byte(`"\uD800\uZZZZ"`), ErrMalformedJSON},
		{"high_surrogate_non_low", []byte(`"\uD800\u0041"`), ErrMalformedJSON},
		{"lone_low_surrogate", []byte(`"\uDC00"`), ErrMalformedJSON},
		{"object_non_string_key", []byte(`{1:2}`), ErrMalformedJSON},
		{"object_bad_key_escape", []byte(`{"\a":1}`), ErrMalformedJSON},
		{"object_missing_colon", []byte(`{"a" 1}`), ErrMalformedJSON},
		{"object_missing_value", []byte(`{"a":}`), ErrMalformedJSON},
		{"object_unterminated", []byte(`{"a":1`), ErrMalformedJSON},
		{"object_trailing_comma", []byte(`{"a":1,}`), ErrMalformedJSON},
		{"object_bad_separator", []byte(`{"a":1 "b":2}`), ErrMalformedJSON},
		{"array_unterminated", []byte(`[1`), ErrMalformedJSON},
		{"array_trailing_comma", []byte(`[1,]`), ErrMalformedJSON},
		{"array_bad_separator", []byte(`[1 2]`), ErrMalformedJSON},
		{"array_bad_elem", []byte(`[x]`), ErrMalformedJSON},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tc.input)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrMalformedJSON) {
				t.Errorf("expected ErrMalformedJSON wrap for %s, got %v", tc.name, err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("expected %v for %s, got %v", tc.wantErr, tc.name, err)
			}
		})
	}
}

func TestReadRegularFileBounded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	regularPath := filepath.Join(dir, "valid.json")
	payload := []byte(`{"ok":true}`)
	if err := os.WriteFile(regularPath, payload, 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}

	got, err := ReadRegularFileBounded(regularPath, int64(len(payload)))
	if err != nil {
		t.Fatalf("ReadRegularFileBounded exact size failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}

	// File exceeding maxBytes must fail with ErrFileTooLarge.
	if _, err := ReadRegularFileBounded(regularPath, int64(len(payload)-1)); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("expected ErrFileTooLarge, got %v", err)
	}

	// Symlink to regular file must fail with ErrSymlink / ErrNotRegularFile.
	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(regularPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ReadRegularFileBounded(linkPath, 1024); !errors.Is(err, ErrSymlink) || !errors.Is(err, ErrNotRegularFile) {
		t.Errorf("expected ErrSymlink/ErrNotRegularFile for symlink, got %v", err)
	}

	// Dangling symlink must fail with ErrSymlink / ErrNotRegularFile (not ErrNotExist).
	danglingPath := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "missing.json"), danglingPath); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	if _, err := ReadRegularFileBounded(danglingPath, 1024); !errors.Is(err, ErrSymlink) {
		t.Errorf("expected ErrSymlink for dangling symlink, got %v", err)
	}

	// Directory must fail with ErrNotRegularFile.
	if _, err := ReadRegularFileBounded(dir, 1024); !errors.Is(err, ErrNotRegularFile) {
		t.Errorf("expected ErrNotRegularFile for directory, got %v", err)
	}

	// Named pipe (FIFO) must fail immediately without blocking.
	fifoPath := filepath.Join(dir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := ReadRegularFileBounded(fifoPath, 1024); !errors.Is(err, ErrNotRegularFile) {
		t.Errorf("expected ErrNotRegularFile for FIFO, got %v", err)
	}

	// Missing file returns os.ErrNotExist.
	if _, err := ReadRegularFileBounded(filepath.Join(dir, "nope.json"), 1024); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected ErrNotExist, got %v", err)
	}

	// Invalid arguments.
	if _, err := ReadRegularFileBounded("", 1024); err == nil {
		t.Errorf("expected error for empty path")
	}
	if _, err := ReadRegularFileBounded(regularPath, -1); err == nil {
		t.Errorf("expected error for negative maxBytes")
	}
}

func TestMilestone0FixturesStrictJSONAndRuleTypes(t *testing.T) {
	t.Parallel()

	base := filepath.Join("..", "..", "testdata", "milestone0")
	files := []string{
		"repository-rule-types.json",
		"single-pr-open-head-checks.json",
		"single-pr-open-mergeable-empty-pmc.json",
		"single-pr-merged.json",
	}

	for _, name := range files {
		raw, err := ReadRegularFileBounded(filepath.Join(base, name), 65536)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		val, err := Parse(raw)
		if err != nil {
			t.Fatalf("strict parse %s: %v", name, err)
		}
		rootObj, ok := val.Object()
		if !ok {
			t.Fatalf("%s root must be object", name)
		}
		dataObj, ok := rootObj["data"].Object()
		if !ok {
			t.Fatalf("%s missing data object", name)
		}
		if name == "repository-rule-types.json" || name == "single-pr-open-head-checks.json" {
			ruleTypesObj, ok := dataObj["ruleTypes"].Object()
			if !ok {
				t.Fatalf("%s missing ruleTypes", name)
			}
			enums, ok := ruleTypesObj["enumValues"].Array()
			if !ok || len(enums) != 35 {
				t.Fatalf("%s expected 35 RepositoryRuleType enumValues, got %d", name, len(enums))
			}
		}
		if name != "repository-rule-types.json" {
			repoObj, ok := dataObj["repository"].Object()
			if !ok {
				t.Fatalf("%s missing repository object", name)
			}
			nwo, ok := repoObj["nameWithOwner"].String()
			if !ok || nwo != "owner/repo" {
				t.Fatalf("%s expected synthetic owner/repo, got %q", name, nwo)
			}
			if name == "single-pr-open-mergeable-empty-pmc.json" {
				prObj, ok := repoObj["pullRequest"].Object()
				if !ok {
					t.Fatalf("%s missing pullRequest", name)
				}
				if m, _ := prObj["mergeable"].String(); m != "MERGEABLE" {
					t.Fatalf("%s mergeable = %q, want MERGEABLE", name, m)
				}
				if ms, _ := prObj["mergeStateStatus"].String(); ms != "UNSTABLE" {
					t.Fatalf("%s mergeStateStatus = %q, want UNSTABLE", name, ms)
				}
				if !prObj["reviewDecision"].IsNull() {
					t.Fatalf("%s expected null reviewDecision", name)
				}
				pmcObj, ok := prObj["potentialMergeCommit"].Object()
				if !ok {
					t.Fatalf("%s expected non-null potentialMergeCommit", name)
				}
				csObj, ok := pmcObj["checkSuites"].Object()
				if !ok {
					t.Fatalf("%s missing potentialMergeCommit.checkSuites", name)
				}
				if nodes, ok := csObj["nodes"].Array(); !ok || len(nodes) != 0 {
					t.Fatalf("%s expected empty potentialMergeCommit.checkSuites.nodes", name)
				}
				if !pmcObj["statusCheckRollup"].IsNull() {
					t.Fatalf("%s expected null potentialMergeCommit.statusCheckRollup", name)
				}
				headObj, ok := repoObj["headObj"].Object()
				if !ok {
					t.Fatalf("%s missing headObj", name)
				}
				headCS, ok := headObj["checkSuites"].Object()
				if !ok {
					t.Fatalf("%s missing headObj.checkSuites", name)
				}
				if nodes, ok := headCS["nodes"].Array(); !ok || len(nodes) != 2 {
					t.Fatalf("%s expected 2 headObj.checkSuites.nodes", name)
				}
			}
		}
	}
}

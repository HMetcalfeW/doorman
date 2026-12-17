package transportguard

import (
	"errors"
	"strings"
	"testing"
)

func TestHasCaretControlAmbiguity(t *testing.T) {
	t.Parallel()

	// Every byte in 0x40..0x5F following '^' must trigger ambiguity detection.
	for b := byte(0x40); b <= 0x5F; b++ {
		s := "prefix^" + string(b) + "suffix"
		if !HasCaretControlAmbiguity(s) {
			t.Errorf("expected ambiguity for ^%c (0x%02x)", b, b)
		}
	}

	// Safe caret uses must not trigger false positives.
	safe := []string{
		"",
		"^",
		"main",
		"feat/fix-1",
		"a^b",
		"a^1",
		"a^?",
		"a^`",
		"a^ ",
		"trailing^",
		"v1.0^0",
	}
	for _, s := range safe {
		if HasCaretControlAmbiguity(s) {
			t.Errorf("unexpected ambiguity for safe string %q", s)
		}
	}
}

func TestCheckSecurityStringNeverEchoesUntrustedValue(t *testing.T) {
	t.Parallel()

	if err := CheckSecurityString("branch", "release/v1.0"); err != nil {
		t.Fatalf("safe value rejected: %v", err)
	}

	secretBody := "SENSITIVE_BODY_PROSE_^M_LEAK_CANARY"
	err := CheckSecurityString("check.name", secretBody)
	if !errors.Is(err, ErrTransportSanitizedAmbiguity) {
		t.Fatalf("expected ErrTransportSanitizedAmbiguity, got %v", err)
	}
	if !strings.Contains(err.Error(), "check.name") {
		t.Errorf("expected field name in error, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "SENSITIVE_BODY_PROSE") || strings.Contains(err.Error(), "^M") {
		t.Errorf("error must never echo untrusted value, got %q", err.Error())
	}

	if err := CheckSecurityString("", "^["); !errors.Is(err, ErrTransportSanitizedAmbiguity) {
		t.Errorf("expected ErrTransportSanitizedAmbiguity for empty field name, got %v", err)
	}
}

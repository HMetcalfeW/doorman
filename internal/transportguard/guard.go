// Package transportguard detects caret-encoded control-character ambiguity in
// security-critical strings received through sanitized CLI transports.
package transportguard

import (
	"errors"
	"fmt"
)

// ErrTransportSanitizedAmbiguity indicates a security-critical string contains
// a caret control sequence (^@..^_) indistinguishable from a sanitized C0 byte.
var ErrTransportSanitizedAmbiguity = errors.New("transport sanitized control ambiguity")

// HasCaretControlAmbiguity reports whether s contains '^' immediately followed
// by a byte in 0x40..0x5F ('@'..'_' inclusive).
func HasCaretControlAmbiguity(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '^' && s[i+1] >= 0x40 && s[i+1] <= 0x5F {
			return true
		}
	}
	return false
}

// CheckSecurityString validates that value contains no caret control ambiguity
// and wraps ErrTransportSanitizedAmbiguity with only field (never echoing value).
func CheckSecurityString(field, value string) error {
	if !HasCaretControlAmbiguity(value) {
		return nil
	}
	if field == "" {
		return ErrTransportSanitizedAmbiguity
	}
	return fmt.Errorf("%w: field %q", ErrTransportSanitizedAmbiguity, field)
}

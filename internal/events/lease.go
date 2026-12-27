package events

import "time"

const (
	// MinStartInterval is the least time between two listener starts.
	MinStartInterval = 60 * time.Second
	// leaseEndStatus is gh's exit status when --timeout ends a listener.
	leaseEndStatus = 8
)

// Gate is what the caller knows when it asks to start a listener.
type Gate struct {
	// CoolingDown is true while a rate-limit cool-down is in force.
	CoolingDown bool
	// ReadAllowed is true while a further event read may still happen.
	ReadAllowed bool
}

// Lease holds the listener rules of one wait: never two alive, starts at least
// MinStartInterval apart, and off for good after a failure. The zero value is
// ready. It is not safe for concurrent use.
type Lease struct {
	alive     bool
	off       bool
	started   bool
	lastStart time.Time
}

// MayStart reports whether a listener may be started at now.
func (l *Lease) MayStart(now time.Time, gate Gate) bool {
	if l.off || l.alive || gate.CoolingDown || !gate.ReadAllowed {
		return false
	}
	return !l.started || now.Sub(l.lastStart) >= MinStartInterval
}

// Started records that a listener was started at now.
func (l *Lease) Started(now time.Time) {
	l.alive = true
	l.started = true
	l.lastStart = now
}

// StartFailed records a listener that could not be started. fellBack is true if
// this turned events off, which happens once.
func (l *Lease) StartFailed() (word Word, fellBack bool) {
	return l.turnOff(WordStreamDied)
}

// Exited records the end of the live listener, from Stream.Exit after Done.
// fellBack is true if this turned events off, which happens once. Without a live
// listener it does nothing.
func (l *Lease) Exited(status int, stderrTail []byte) (word Word, fellBack bool) {
	if !l.alive {
		return "", false
	}
	l.alive = false
	if status == leaseEndStatus {
		return "", false
	}
	return l.turnOff(FallbackWord(status, stderrTail))
}

func (l *Lease) turnOff(word Word) (Word, bool) {
	if l.off {
		return "", false
	}
	l.off = true
	return word, true
}

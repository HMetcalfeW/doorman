package events

import (
	"testing"
	"time"
)

var (
	leaseStart = time.Unix(1700000000, 0)
	open       = Gate{ReadAllowed: true}
)

func requireNoFallback(t *testing.T, word Word, fell bool) {
	t.Helper()
	if word != "" || fell {
		t.Fatalf("fallback = (%q, %v), want none", word, fell)
	}
}

func requireNoFallbackFrom(t *testing.T, lease *Lease, status int) {
	t.Helper()
	word, fell := lease.Exited(status, nil)
	requireNoFallback(t, word, fell)
}

func TestLeaseGate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		gate Gate
		want bool
	}{
		{"open", open, true},
		{"cooling down", Gate{CoolingDown: true, ReadAllowed: true}, false},
		{"no further read allowed", Gate{}, false},
		{"both closed", Gate{CoolingDown: true}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var first Lease
			if got := first.MayStart(leaseStart, tc.gate); got != tc.want {
				t.Errorf("first start: MayStart = %v, want %v", got, tc.want)
			}

			var next Lease
			next.Started(leaseStart)
			requireNoFallbackFrom(t, &next, leaseEndStatus)
			if got := next.MayStart(leaseStart.Add(time.Hour), tc.gate); got != tc.want {
				t.Errorf("next start: MayStart = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLeaseNeverTwoAliveAndSpacesStarts(t *testing.T) {
	t.Parallel()

	var lease Lease
	lease.Started(leaseStart)
	if lease.MayStart(leaseStart.Add(time.Hour), open) {
		t.Fatal("a second listener may start beside a live one")
	}

	requireNoFallbackFrom(t, &lease, leaseEndStatus)
	for _, tc := range []struct {
		after time.Duration
		want  bool
	}{
		{0, false},
		{MinStartInterval - time.Nanosecond, false},
		{MinStartInterval, true},
		{2 * MinStartInterval, true},
	} {
		if got := lease.MayStart(leaseStart.Add(tc.after), open); got != tc.want {
			t.Errorf("MayStart %v after the last start = %v, want %v", tc.after, got, tc.want)
		}
	}

	second := leaseStart.Add(2 * time.Minute)
	lease.Started(second)
	requireNoFallbackFrom(t, &lease, leaseEndStatus)
	if lease.MayStart(second.Add(time.Second), open) {
		t.Error("the interval is not measured from the latest start")
	}
}

func TestLeaseStartAtZeroTimeIsStillSpaced(t *testing.T) {
	t.Parallel()

	var lease Lease
	lease.Started(time.Time{})
	requireNoFallbackFrom(t, &lease, leaseEndStatus)
	if lease.MayStart(time.Time{}.Add(time.Second), open) {
		t.Fatal("started again within the interval")
	}
}

func TestLeaseFallbackIsFinalAndReportedOnce(t *testing.T) {
	t.Parallel()

	later := leaseStart.Add(24 * time.Hour)

	t.Run("after an exit", func(t *testing.T) {
		t.Parallel()
		var lease Lease
		lease.Started(leaseStart)
		word, fell := lease.Exited(1, []byte("subscription sub_ID was deleted\n"))
		if word != WordDeleted || !fell {
			t.Fatalf("Exited = (%q, %v), want (deleted, true)", word, fell)
		}
		if lease.MayStart(later, open) {
			t.Error("started again after a fallback")
		}
		word, fell = lease.Exited(1, nil)
		requireNoFallback(t, word, fell)
		word, fell = lease.StartFailed()
		requireNoFallback(t, word, fell)
	})

	t.Run("after a failed start", func(t *testing.T) {
		t.Parallel()
		var lease Lease
		word, fell := lease.StartFailed()
		if word != WordStreamDied || !fell {
			t.Fatalf("StartFailed = (%q, %v), want (stream_died, true)", word, fell)
		}
		if lease.MayStart(later, open) {
			t.Error("started again after a fallback")
		}
		word, fell = lease.StartFailed()
		requireNoFallback(t, word, fell)
	})
}

func TestLeaseExitWithoutListenerIsIgnored(t *testing.T) {
	t.Parallel()

	var lease Lease
	word, fell := lease.Exited(1, nil)
	requireNoFallback(t, word, fell)
	if !lease.MayStart(leaseStart, open) {
		t.Fatal("an exit with no listener turned events off")
	}
}

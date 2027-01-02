package monitor

import (
	"testing"
	"time"
)

func TestShouldResetCursor(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)

	tests := map[string]struct {
		interval time.Duration
		step     time.Duration
		polls    int
		want     []bool
	}{
		"resets on the first poll and then once per interval": {
			interval: 10 * time.Second,
			step:     time.Second,
			polls:    12,
			want: []bool{
				true, false, false, false, false, false,
				false, false, false, false, false, true,
			},
		},
		"resets on every poll when the interval is zero": {
			interval: 0,
			step:     time.Second,
			polls:    3,
			want:     []bool{true, true, true},
		},
		"resets on every poll when the poll interval is longer than the reset interval": {
			interval: time.Second,
			step:     5 * time.Second,
			polls:    3,
			want:     []bool{true, true, true},
		},
	}

	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m := &Monitor{cfg: Config{QueryResetInterval: test.interval}}

			for i, want := range test.want {
				now := base.Add(time.Duration(i) * test.step)
				if got := m.shouldResetCursor(now); got != want {
					t.Fatalf("poll %d at %s: shouldResetCursor() = %t, want %t", i, now.Format(time.TimeOnly), got, want)
				}
			}
		})
	}
}

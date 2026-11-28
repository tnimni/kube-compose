package main

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestLiveness(t *testing.T) {
	fail := errors.New("down")
	for _, c := range []struct {
		name     string
		results  []error
		uptime   time.Duration
		wantKill bool
		wantErr  bool
		attempts int
	}{
		{"healthy", []error{nil}, time.Hour, false, false, 1},
		{"recovers", []error{fail, fail, nil}, time.Hour, false, false, 3},
		{"dead", []error{fail, fail, fail}, time.Hour, true, true, 3},
		{"dead in start period", []error{fail, fail, fail}, time.Second, false, true, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, killed, slept := 0, false, 0
			l := liveness{retries: 3, interval: time.Second, timeout: time.Second, startPeriod: time.Minute,
				check:  func(time.Duration) error { n++; return c.results[n-1] },
				uptime: func() (time.Duration, error) { return c.uptime, nil },
				kill:   func() error { killed = true; return nil },
				sleep:  func(time.Duration) { slept++ },
				log:    io.Discard}
			err := l.run()
			if (err != nil) != c.wantErr || killed != c.wantKill || n != c.attempts || slept != c.attempts-1 {
				t.Fatalf("err=%v killed=%v attempts=%d sleeps=%d", err, killed, n, slept)
			}
		})
	}
}

func TestParseUptime(t *testing.T) {
	// starttime (field 22) is 12000 ticks = 120s; uptime 300.5s.
	stat := "1 (my app) S 0 1 1 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 12000 1000 100"
	got, err := parseUptime("300.50 1000.00\n", stat)
	if err != nil || got != 180500*time.Millisecond {
		t.Fatalf("uptime %s %v", got, err)
	}
	if _, err := parseUptime("1.0", "garbage"); err == nil {
		t.Fatal("malformed stat must fail")
	}
}

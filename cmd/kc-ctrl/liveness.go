package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// liveness is the -healthcheck loop for runtimes whose healthchecks
// cannot restart a container on failure (Docker; Podman uses
// HealthOnFailure=restart instead). The kube-compose Docker driver adds
// the -liveness-* flags to kc-ctrl's healthcheck, because the scratch
// image has no shell for its generic wrapper script.
type liveness struct {
	retries     int
	interval    time.Duration
	timeout     time.Duration
	startPeriod time.Duration

	check  func(timeout time.Duration) error
	uptime func() (time.Duration, error)
	kill   func() error
	sleep  func(time.Duration)
	log    io.Writer
}

// run probes up to retries times, interval apart. When every attempt
// fails and the container is past its start period, it sends SIGTERM to
// PID 1 (the container's init, which forwards it to kc-ctrl), so the
// container exits and its restart policy restarts it.
func (l *liveness) run() error {
	var err error
	for i := 0; i < l.retries; i++ {
		if i > 0 {
			l.sleep(l.interval)
		}
		if err = l.check(l.timeout); err == nil {
			return nil
		}
	}
	if up, uerr := l.uptime(); uerr == nil && up < l.startPeriod {
		return fmt.Errorf("%w (in start period: %s of %s)", err, up.Round(time.Second), l.startPeriod)
	}
	fmt.Fprintf(l.log, "kc-ctrl liveness: %d consecutive failures (%v); restarting\n", l.retries, err)
	if kerr := l.kill(); kerr != nil {
		return errors.Join(err, fmt.Errorf("signal PID 1: %w", kerr))
	}
	return err
}

// containerUptime is how long PID 1 has run: /proc/uptime minus its
// starttime (field 22 of /proc/1/stat, in USER_HZ ticks, which is 100 on
// every Linux architecture kube-compose ships for).
func containerUptime() (time.Duration, error) {
	up, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	stat, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		return 0, err
	}
	return parseUptime(string(up), string(stat))
}

func parseUptime(uptime, stat string) (time.Duration, error) {
	f := strings.Fields(uptime)
	if len(f) == 0 {
		return 0, errors.New("empty /proc/uptime")
	}
	sys, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, err
	}
	// Fields after "(comm)" start at field 3; starttime is field 22.
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, errors.New("malformed /proc/1/stat")
	}
	rest := strings.Fields(stat[i+1:])
	if len(rest) < 20 {
		return 0, errors.New("short /proc/1/stat")
	}
	ticks, err := strconv.ParseFloat(rest[19], 64)
	if err != nil {
		return 0, err
	}
	return time.Duration((sys - ticks/100) * float64(time.Second)), nil
}

func killPID1() error { return syscall.Kill(1, syscall.SIGTERM) }

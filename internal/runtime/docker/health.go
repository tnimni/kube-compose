package docker

import (
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Docker healthchecks only report status: unlike Podman's
// HealthOnFailure=restart, nothing acts on an unhealthy container. For
// OnFailure "restart" the check therefore does it itself. One Docker
// check runs the probe up to Retries times, Interval apart (each attempt
// bounded by Timeout). When every attempt fails and the container is
// past its StartPeriod, it sends SIGTERM to PID 1. The container runs
// with an init process (HostConfig.Init) as PID 1, which forwards the
// signal to the app. A plain app as PID 1 would ignore it. The container
// then exits and its restart policy restarts it, as the kubelet does for
// a failed livenessProbe. Docker itself is told Retries=1 because the
// consecutive-failure count happens inside the check.
//
// The wrapper is a /bin/sh script. Images without a shell cannot run it
// and are only reported unhealthy, never restarted. kc-ctrl's scratch
// image has no shell, so its own `-healthcheck` mode runs the same loop
// natively (see livenessArgs).

// healthcheck maps a runtime healthcheck to Docker's. init reports
// whether the container needs an init process as PID 1.
func healthcheck(hc *runtime.HealthCheck) (h *healthConfig, init bool) {
	h = &healthConfig{Test: hc.Test, Interval: hc.Interval, Timeout: hc.Timeout, StartPeriod: hc.StartPeriod, Retries: hc.Retries}
	if hc.OnFailure != "restart" || len(hc.Test) < 2 {
		return h, false
	}
	retries := max(hc.Retries, 1)
	interval := durationOr(hc.Interval, 30*time.Second)
	timeout := durationOr(hc.Timeout, 30*time.Second)
	if args, ok := livenessArgs(hc.Test, retries, interval, timeout, hc.StartPeriod); ok {
		h.Test = args
	} else {
		h.Test = []string{"CMD-SHELL", livenessScript(hc.Test, retries, interval, timeout, hc.StartPeriod)}
	}
	h.Retries = 1
	// The whole loop must fit in one Docker check.
	h.Timeout = time.Duration(retries)*(timeout+interval) + 10*time.Second
	h.Interval = interval
	return h, true
}

func durationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// livenessArgs extends an exec-form `kc-ctrl -healthcheck` test with
// its native liveness loop flags.
func livenessArgs(test []string, retries int, interval, timeout, startPeriod time.Duration) ([]string, bool) {
	if test[0] != "CMD" || path.Base(test[1]) != "kc-ctrl" {
		return nil, false
	}
	hasFlag := false
	for _, a := range test[2:] {
		hasFlag = hasFlag || a == "-healthcheck"
	}
	if !hasFlag {
		return nil, false
	}
	out := append([]string{}, test...)
	return append(out,
		"-liveness-retries", strconv.Itoa(retries),
		"-liveness-interval", interval.String(),
		"-liveness-timeout", timeout.String(),
		"-liveness-start-period", startPeriod.String(),
	), true
}

// livenessScript returns the /bin/sh liveness loop around test (exec
// form ["CMD", args...] or ["CMD-SHELL", script]).
func livenessScript(test []string, retries int, interval, timeout, startPeriod time.Duration) string {
	var probe string
	switch test[0] {
	case "CMD-SHELL":
		probe = "/bin/sh -c " + shellQuote(test[1])
	default:
		q := make([]string, 0, len(test)-1)
		for _, a := range test[1:] {
			q = append(q, shellQuote(a))
		}
		probe = strings.Join(q, " ")
	}
	secs := func(d time.Duration) int { return max(int((d+time.Second-1)/time.Second), 1) }
	// uptime: seconds since PID 1 started (the container's start), from
	// /proc/uptime and field 22 (starttime, in clock ticks) of
	// /proc/1/stat, read after the "(comm)" field. Empty when awk or
	// /proc is unavailable, which counts as past the start period.
	return fmt.Sprintf(`kc_t() { if command -v timeout >/dev/null 2>&1; then timeout "$@"; else shift; "$@"; fi; }
n=0
while :; do
  if kc_t %d %s; then exit 0; fi
  n=$((n+1))
  [ "$n" -ge %d ] && break
  sleep %d
done
up=$(awk -v hz="$(getconf CLK_TCK 2>/dev/null || echo 100)" 'NR==1{u=$1} NR==2{sub(/^.*\) /,""); split($0,f," "); print int(u-f[20]/hz)}' /proc/uptime /proc/1/stat 2>/dev/null)
if [ -n "$up" ] && [ "$up" -lt %d ]; then exit 1; fi
echo "liveness probe failed %d times; restarting" >&2
kill -TERM 1
exit 1`, secs(timeout), probe, retries, secs(interval), int(startPeriod/time.Second), retries)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

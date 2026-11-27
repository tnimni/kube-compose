package status

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/reload"
)

func fetch(t *testing.T, url string) (int, []byte) {
	t.Helper()
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(url) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestAdminEndpointsAndRebind(t *testing.T) {
	var loaded atomic.Bool
	src := func() Report {
		return Report{Generation: 7, Release: "r", Config: reload.Status{Loaded: loaded.Load(), Generation: 7},
			Pods: []Pod{{PodID: "p1", Ready: true}}}
	}
	s := NewServer(Handler(src), nil)
	if err := s.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	base := "http://" + s.Addr().String()

	if code, _ := fetch(t, base+"/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz %d", code)
	}
	if code, _ := fetch(t, base+"/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before load %d", code)
	}
	loaded.Store(true)
	if code, _ := fetch(t, base+"/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz after load %d", code)
	}
	code, body := fetch(t, base+"/status")
	if code != http.StatusOK {
		t.Fatalf("/status %d", code)
	}
	var r Report
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}
	if r.Generation != 7 || len(r.Pods) != 1 || !r.Pods[0].Ready {
		t.Fatalf("report = %+v", r)
	}

	// Moving to a new address binds it before the old one closes.
	old := s.Addr().String()
	if err := s.Listen("127.0.0.1:0"); err != nil || s.Addr().String() != old {
		t.Fatalf("rebinding the same address must be a no-op: err=%v addr=%s", err, s.Addr())
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	next := ln.Addr().String()
	_ = ln.Close()
	if err := s.Listen(next); err != nil {
		t.Fatal(err)
	}
	if s.Addr().String() != next {
		t.Fatalf("addr %s, want %s", s.Addr(), next)
	}
	if code, _ := fetch(t, "http://"+s.Addr().String()+"/healthz"); code != http.StatusOK {
		t.Fatalf("new listener /healthz %d", code)
	}
}

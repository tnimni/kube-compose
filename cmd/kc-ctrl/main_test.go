package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchStatusStreamsLinesUntilStdinCloses(t *testing.T) {
	var gen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		// Pretty-printed, as the admin server writes it.
		_, _ = io.WriteString(w, "{\n  \"generation\": "+itoa(gen.Add(1))+"\n}\n")
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	stdinR, stdinW := io.Pipe()
	outR, outW := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		errc <- watchStatus(addr, 5*time.Millisecond, time.Minute, stdinR, outW)
		_ = outW.Close()
	}()
	sc := bufio.NewScanner(outR)
	var last int64
	for i := 0; i < 3; i++ {
		if !sc.Scan() {
			t.Fatalf("stream ended after %d lines: %v", i, sc.Err())
		}
		var r struct {
			Generation int64 `json:"generation"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || strings.Contains(sc.Text(), "\n") {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		if r.Generation <= last {
			t.Fatalf("generation %d after %d", r.Generation, last)
		}
		last = r.Generation
	}
	_ = stdinW.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watchStatus did not return after stdin closed")
	}
}

func TestWatchStatusStopsAfterMax(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"generation":1}`)
	}))
	defer srv.Close()
	stdinR, stdinW := io.Pipe() // never closed: a vanished client
	defer stdinW.Close()
	start := time.Now()
	if err := watchStatus(strings.TrimPrefix(srv.URL, "http://"), 5*time.Millisecond, 50*time.Millisecond, stdinR, io.Discard); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("returned after %s", d)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

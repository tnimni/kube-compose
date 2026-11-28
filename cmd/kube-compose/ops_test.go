package main

import (
	"bytes"
	"sync"
	"testing"
)

func TestPrefixWriterBuffersPartialLines(t *testing.T) {
	var out bytes.Buffer
	w := &prefixWriter{mu: &sync.Mutex{}, out: &out, prefix: "[p/c] "}
	for _, chunk := range []string{"one\ntw", "o\n", "", "three\nfo"} {
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	if got, want := out.String(), "[p/c] one\n[p/c] two\n[p/c] three\n"; got != want {
		t.Fatalf("before flush: %q, want %q", got, want)
	}
	w.Flush()
	if got, want := out.String(), "[p/c] one\n[p/c] two\n[p/c] three\n[p/c] fo\n"; got != want {
		t.Fatalf("after flush: %q, want %q", got, want)
	}
}

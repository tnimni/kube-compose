package engineapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s))) //nolint:gosec // short test strings
	return append(h, s...)
}

func TestDemux(t *testing.T) {
	in := append(append(frame(1, "out1\n"), frame(2, "err\n")...), frame(1, "out2\n")...)
	var o, e bytes.Buffer
	if err := Demux(bytes.NewReader(in), &o, &e); err != nil {
		t.Fatal(err)
	}
	if o.String() != "out1\nout2\n" || e.String() != "err\n" {
		t.Fatalf("stdout %q stderr %q", o.String(), e.String())
	}
	o.Reset()
	if err := Demux(bytes.NewReader([]byte("raw tty output")), &o, &e); err != nil || o.String() != "raw tty output" {
		t.Fatalf("tty: %q %v", o.String(), err)
	}
}

func TestClientErrorsAndPrefix(t *testing.T) {
	dir, err := os.MkdirTemp("", "kce")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v9/ok":
			_, _ = w.Write([]byte(`{"Id":"abc"}`))
		case "/v9/gone":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"no such container"}`))
		default:
			w.WriteHeader(500)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	c := New("docker", sock, "/v9")
	var out struct{ ID string }
	if err := c.Do(context.Background(), http.MethodGet, "/ok", nil, nil, &out); err != nil || out.ID != "abc" {
		t.Fatalf("ok: %+v %v", out, err)
	}
	err = c.Do(context.Background(), http.MethodGet, "/gone", nil, nil, nil)
	if !errors.Is(err, runtime.ErrNotFound) || err.Error() != "docker GET /v9/gone: 404 no such container" {
		t.Fatalf("404: %v", err)
	}
	if ok, err := c.Exists(context.Background(), "/gone"); ok || err != nil {
		t.Fatalf("exists: %v %v", ok, err)
	}
	if _, err := c.Exists(context.Background(), "/boom"); !IsStatus(err, 500) {
		t.Fatalf("500: %v", err)
	}
}

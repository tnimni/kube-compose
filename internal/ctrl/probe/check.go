package probe

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Probe types accepted in ctrlv1.ProbeSpec.Type.
const (
	TypeHTTPGet   = "httpGet"
	TypeTCPSocket = "tcpSocket"
	TypeGRPC      = "grpc"
)

// maxProbeBody bounds how much of a probe response body is read.
const maxProbeBody = 10 << 10

// Checker runs single probe attempts. The zero value dials with
// backend.DefaultDial.
type Checker struct {
	Dial backend.DialFunc
}

func (c *Checker) dial() backend.DialFunc {
	if c.Dial != nil {
		return c.Dial
	}
	return backend.DefaultDial
}

// Check runs one probe attempt against podIP. A nil error means success.
// The caller bounds the attempt with ctx (timeoutSeconds).
func (c *Checker) Check(ctx context.Context, podIP string, spec *ctrlv1.ProbeSpec) error {
	host := spec.Host
	if host == "" {
		host = podIP
	}
	if spec.Port <= 0 || spec.Port > 65535 {
		return fmt.Errorf("invalid probe port %d", spec.Port)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(spec.Port)))
	switch spec.Type {
	case TypeHTTPGet:
		return c.checkHTTP(ctx, addr, spec)
	case TypeTCPSocket:
		conn, err := c.dial()(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return conn.Close()
	case TypeGRPC:
		return c.checkGRPC(ctx, addr, spec.GRPCService)
	default:
		return fmt.Errorf("unsupported probe type %q", spec.Type)
	}
}

func (c *Checker) checkHTTP(ctx context.Context, addr string, spec *ctrlv1.ProbeSpec) error {
	scheme := "http"
	if strings.EqualFold(spec.Scheme, "HTTPS") {
		scheme = "https"
	}
	path := spec.Path
	if path == "" {
		path = "/"
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+addr+path, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "kube-probe/kc-ctrl")
	req.Header.Set("Accept", "*/*")
	for k, v := range spec.HTTPHeaders {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	dial := c.dial()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:       dial,
			DisableKeepAlives: true,
			// Kubelet does not verify probe certificates either.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // matches kubelet probe semantics
		},
		// Like kubelet, a redirect status counts as success without following.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProbeBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP probe failed with status %d", resp.StatusCode)
	}
	return nil
}

// grpcServing is grpc.health.v1.HealthCheckResponse_SERVING.
const grpcServing = 1

// checkGRPC calls grpc.health.v1.Health/Check over plaintext HTTP/2, like
// kubelet's gRPC probe, without depending on the gRPC library.
func (c *Checker) checkGRPC(ctx context.Context, addr, service string) error {
	dial := c.dial()
	// HTTP/2 with prior knowledge over plaintext (h2c), as gRPC requires.
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	tr := &http.Transport{
		Protocols:   &protos,
		DialContext: dial,
	}
	defer tr.CloseIdleConnections()

	var msg []byte
	if service != "" {
		msg = append(msg, 0x0a) // field 1, wire type 2
		msg = binary.AppendUvarint(msg, uint64(len(service)))
		msg = append(msg, service...)
	}
	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg))) //nolint:gosec // service names are short
	frame = append(frame, msg...)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+addr+"/grpc.health.v1.Health/Check", bytes.NewReader(frame))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("User-Agent", "kube-probe/kc-ctrl")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gRPC probe: HTTP status %d", resp.StatusCode)
	}
	status := resp.Trailer.Get("Grpc-Status")
	if status == "" {
		status = resp.Header.Get("Grpc-Status") // trailers-only response
	}
	if status != "0" {
		return fmt.Errorf("gRPC probe: grpc-status %s: %s", status,
			firstNonEmpty(resp.Trailer.Get("Grpc-Message"), resp.Header.Get("Grpc-Message")))
	}
	if len(body) < 5 {
		return errors.New("gRPC probe: short response")
	}
	if body[0] != 0 {
		return errors.New("gRPC probe: compressed response not supported")
	}
	n := binary.BigEndian.Uint32(body[1:5])
	if uint64(len(body)-5) < uint64(n) { //nolint:gosec // len(body) >= 5 checked above
		return errors.New("gRPC probe: truncated response")
	}
	st, err := parseHealthStatus(body[5 : 5+n])
	if err != nil {
		return err
	}
	if st != grpcServing {
		return fmt.Errorf("gRPC probe: service not serving (status %d)", st)
	}
	return nil
}

// parseHealthStatus extracts field 1 (status enum) of a HealthCheckResponse.
func parseHealthStatus(b []byte) (uint64, error) {
	var status uint64
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, errors.New("gRPC probe: malformed response")
		}
		b = b[n:]
		field, wire := tag>>3, tag&7
		switch wire {
		case 0:
			v, m := binary.Uvarint(b)
			if m <= 0 {
				return 0, errors.New("gRPC probe: malformed varint")
			}
			b = b[m:]
			if field == 1 {
				status = v
			}
		case 1:
			if len(b) < 8 {
				return 0, errors.New("gRPC probe: malformed fixed64")
			}
			b = b[8:]
		case 2:
			l, m := binary.Uvarint(b)
			if m <= 0 || uint64(len(b)-m) < l { //nolint:gosec // m <= len(b) after a successful Uvarint
				return 0, errors.New("gRPC probe: malformed bytes field")
			}
			b = b[m+int(l):] //nolint:gosec // bounded by len(b) above
		case 5:
			if len(b) < 4 {
				return 0, errors.New("gRPC probe: malformed fixed32")
			}
			b = b[4:]
		default:
			return 0, fmt.Errorf("gRPC probe: unsupported wire type %d", wire)
		}
	}
	return status, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

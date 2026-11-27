package ingress

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// TLS modes accepted in ctrlv1.IngressConfig.TLSMode.
const (
	TLSModeSelfSigned = "selfsigned"
	TLSModeACME       = "acme"
	TLSModeSecret     = "secret"
)

// defaultCertName is the self-signed certificate subject served when SNI
// matches no TLS host.
const defaultCertName = "kc-ctrl.invalid"

// tlsHost is the certificate source for one host (lower-case; may be a
// "*." wildcard or "" for the catch-all).
type tlsHost struct {
	mode string
	cert *tls.Certificate // for TLSModeSecret
}

// tlsTable maps hosts to certificate sources for one config generation.
type tlsTable struct {
	hosts     map[string]tlsHost
	acmeHosts map[string]struct{}
}

func (t *tlsTable) lookup(sni string) (tlsHost, bool) {
	if h, ok := t.hosts[sni]; ok {
		return h, true
	}
	if i := strings.IndexByte(sni, '.'); i > 0 {
		if h, ok := t.hosts["*"+sni[i:]]; ok {
			return h, true
		}
	}
	h, ok := t.hosts[""]
	return h, ok
}

// selfSigned caches generated self-signed certificates by name across
// reloads.
type selfSigned struct {
	mu    sync.Mutex
	certs map[string]*tls.Certificate
}

func (s *selfSigned) get(name string) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.certs == nil {
		s.certs = map[string]*tls.Certificate{}
	}
	if c, ok := s.certs[name]; ok && time.Now().Before(c.Leaf.NotAfter.Add(-24*time.Hour)) {
		return c, nil
	}
	c, err := generateSelfSigned(name)
	if err != nil {
		return nil, err
	}
	s.certs[name] = c
	return c, nil
}

// generateSelfSigned issues a one-year ECDSA P-256 certificate for name
// (DNS name or IP).
func generateSelfSigned(name string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name, Organization: []string{"kube-compose dev"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(name); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

// loadKeyPair reads a PEM certificate chain and key (a materialized
// kubernetes.io/tls Secret).
func loadKeyPair(certPath, keyPath string) (*tls.Certificate, error) {
	if certPath == "" || keyPath == "" {
		return nil, errors.New("tlsCertPath and tlsKeyPath are required for tlsMode \"secret\"")
	}
	certPEM, err := os.ReadFile(certPath) //nolint:gosec // paths come from the trusted config file
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(keyPath) //nolint:gosec // paths come from the trusted config file
	if err != nil {
		return nil, err
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse key pair %s/%s: %w", certPath, keyPath, err)
	}
	return &c, nil
}

// newACMEManager returns an autocert manager whose host policy consults
// the live TLS table.
func newACMEManager(opts *Options, hosts func() map[string]struct{}) *autocert.Manager {
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		Email:  opts.ACMEEmail,
		HostPolicy: func(_ context.Context, host string) error {
			if _, ok := hosts()[strings.ToLower(host)]; ok {
				return nil
			}
			return fmt.Errorf("acme: host %q is not configured for ACME", host)
		},
	}
	if opts.ACMECacheDir != "" {
		m.Cache = autocert.DirCache(opts.ACMECacheDir)
	}
	if opts.ACMEDirectoryURL != "" {
		m.Client = &acme.Client{DirectoryURL: opts.ACMEDirectoryURL}
	}
	return m
}

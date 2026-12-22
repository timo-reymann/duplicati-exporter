package duplicati

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// certKeyMaterial is a certificate and its private key, both written to disk.
type certKeyMaterial struct {
	certPath string
	keyPath  string
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
}

// tlsCert builds a tls.Certificate for use in test servers.
func (m *certKeyMaterial) tlsCert() tls.Certificate {
	return tls.Certificate{Certificate: [][]byte{m.cert.Raw}, PrivateKey: m.key}
}

// newCert issues a certificate signed by signer. A nil signer produces a
// self-signed CA certificate.
func newCert(t *testing.T, dir, name string, signer *certKeyMaterial) *certKeyMaterial {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if signer == nil {
		tmpl.IsCA = true
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	parent := tmpl
	parentKey := key
	if signer != nil {
		parent = *signer.cert
		parentKey = signer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return &certKeyMaterial{
		certPath: writePEMFile(t, dir, name+".pem", "CERTIFICATE", der),
		keyPath:  writePEMFile(t, dir, name+"-key.pem", "EC PRIVATE KEY", keyDER),
		cert:     cert,
		key:      key,
	}
}

// writePEMFile writes a PEM block and returns its path.
func writePEMFile(t *testing.T, dir, name, typ string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// TestClientMTLS verifies the client presents a certificate when the server
// requires one, and that the handshake fails without it.
func TestClientMTLS(t *testing.T) {
	dir := t.TempDir()
	ca := newCert(t, dir, "ca", nil)
	serverCert := newCert(t, dir, "server", ca)
	clientCert := newCert(t, dir, "client", ca)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/systeminfo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(SystemInfo{MachineName: "test-host"})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverCert.tlsCert()},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs: func() *x509.CertPool {
			pool := x509.NewCertPool()
			pool.AddCert(ca.cert)
			return pool
		}(),
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}

	c, err := NewClient(u, ClientOptions{
		Token:          "test-token",
		Timeout:        5 * time.Second,
		CAFile:         ca.certPath,
		ClientCertFile: clientCert.certPath,
		ClientKeyFile:  clientCert.keyPath,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	info, err := c.SystemInfo(context.Background())
	if err != nil {
		t.Fatalf("SystemInfo() error = %v", err)
	}
	if info.MachineName != "test-host" {
		t.Errorf("MachineName = %q, want test-host", info.MachineName)
	}

	// Without a client certificate the server must reject the handshake.
	bare, err := NewClient(u, ClientOptions{Token: "test-token", Timeout: 5 * time.Second, CAFile: ca.certPath})
	if err != nil {
		t.Fatalf("NewClient (no cert): %v", err)
	}
	if _, err := bare.SystemInfo(context.Background()); err == nil {
		t.Fatal("SystemInfo() without client certificate error = nil, want error")
	}
}

// TestClientCustomCA verifies a self-signed server certificate is trusted via
// the CA override and rejected otherwise.
func TestClientCustomCA(t *testing.T) {
	f := newFakeDuplicati(t)
	srv := httptest.NewTLSServer(f.server.Config.Handler)
	t.Cleanup(srv.Close)

	caPath := writePEMFile(t, t.TempDir(), "ca.pem", "CERTIFICATE", srv.Certificate().Raw)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}

	c, err := NewClient(u, ClientOptions{Password: f.password, Timeout: 5 * time.Second, CAFile: caPath})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.SystemInfo(context.Background()); err != nil {
		t.Fatalf("SystemInfo() with CA override error = %v", err)
	}

	bare, err := NewClient(u, ClientOptions{Password: f.password, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewClient (no CA): %v", err)
	}
	_, err = bare.SystemInfo(context.Background())
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("SystemInfo() without CA error = %v, want certificate verification failure", err)
	}
}

// TestClientOptionsErrors verifies TLS material problems fail construction.
func TestClientOptionsErrors(t *testing.T) {
	dir := t.TempDir()
	ca := newCert(t, dir, "ca", nil)
	u, _ := url.Parse("https://duplicati.example.com")

	tests := []struct {
		name string
		opts ClientOptions
		want string
	}{
		{"cert without key", ClientOptions{ClientCertFile: ca.certPath}, "must be set together"},
		{"key without cert", ClientOptions{ClientKeyFile: ca.keyPath}, "must be set together"},
		{"missing cert file", ClientOptions{ClientCertFile: filepath.Join(dir, "nope.pem"), ClientKeyFile: ca.keyPath}, "load client certificate"},
		{"missing CA file", ClientOptions{CAFile: filepath.Join(dir, "nope.pem")}, "read CA file"},
		{"CA file without certificates", ClientOptions{CAFile: ca.keyPath}, "contains no PEM certificates"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewClient(u, tt.opts)
			if err == nil {
				t.Fatal("NewClient() error = nil, want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("NewClient() error = %v, want contains %q", err, tt.want)
			}
		})
	}
}

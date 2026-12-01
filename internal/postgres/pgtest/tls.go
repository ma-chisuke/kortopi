//go:build integration

package pgtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
)

// Authority is a certificate authority that a test makes, for the servers of
// the test with TLS (Server.StartTLS). Its key stays in the memory of the
// test, and its certificate is a file in a temporary directory of the test:
// nothing of it is committed, and it is gone when the test ends.
type Authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	// PEM is the certificate of the authority in PEM, and File the file
	// that holds it, which sslrootcert names to trust the authority.
	PEM  []byte
	File string
}

// NewAuthority makes a new authority, named name, for the test.
func NewAuthority(t *testing.T, name string) *Authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serialNumber(t),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Authority{cert: cert, key: key, PEM: certPEM, File: file}
}

// Issue returns the certificate of a server for names, host names or IP
// addresses, which the authority signs, and its key, both in PEM.
func (a *Authority) Issue(t *testing.T, names ...string) (cert, key []byte) {
	t.Helper()
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serialNumber(t),
		Subject:      pkix.Name{CommonName: names[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, name)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &serverKey.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// serialNumber returns a random serial number for a certificate.
func serialNumber(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// tlsInit is a script of the initialization of the image, which runs as the
// user postgres: it copies the certificate and the key of the server into
// the data directory, where the key must belong to that user and be readable
// by it alone, and turns TLS on. The settings go into postgresql.conf, not
// into the arguments of the server, which the server of the initialization
// gets too, before the files are in place.
const tlsInit = `#!/bin/sh
set -e
cp /tmp/kortopi-server.crt "$PGDATA/server.crt"
cp /tmp/kortopi-server.key "$PGDATA/server.key"
chmod 600 "$PGDATA/server.key"
printf "ssl = on\nssl_cert_file = 'server.crt'\nssl_key_file = 'server.key'\n" >> "$PGDATA/postgresql.conf"
`

// StartTLS starts a server of its own for one test, as Start does, with TLS
// on, whose certificate and key are cert and key in PEM, as Issue returns
// them. The server takes connections with and without TLS, and the settings
// of its databases connect without it.
func (s *Server) StartTLS(t *testing.T, cert, key []byte, args ...string) *Server {
	t.Helper()
	// Each attempt to start the container reads the files anew.
	files := func() []testcontainers.ContainerCustomizer {
		return []testcontainers.ContainerCustomizer{testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: bytes.NewReader(cert), ContainerFilePath: "/tmp/kortopi-server.crt", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: bytes.NewReader(key), ContainerFilePath: "/tmp/kortopi-server.key", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: strings.NewReader(tlsInit), ContainerFilePath: "/docker-entrypoint-initdb.d/kortopi-tls.sh", FileMode: 0o755},
		)}
	}
	srv := s.start(t, files, args...)
	srv.requireTLS(t)
	return srv
}

// requireTLS fails the test unless the server runs with TLS on, so that a
// server without it never reaches a test that expects it.
func (s *Server) requireTLS(t *testing.T) {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), s.config)
	if err != nil {
		t.Fatalf("connect to the server of %s with TLS: %v", s.image, err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var ssl string
	if err := conn.QueryRow(t.Context(), "SHOW ssl").Scan(&ssl); err != nil {
		t.Fatalf("read the setting ssl of the server of %s: %v", s.image, err)
	}
	if ssl != "on" {
		t.Fatalf("the server of %s started without TLS: its setting ssl is %s", s.image, ssl)
	}
}

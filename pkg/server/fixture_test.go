// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	pb "github.com/clastix/talos-csr-signer/pkg/proto"
)

// The token the signer is started with, and another one. Letters only, so that a run
// of either found in the logs cannot come from a timestamp or an address.
const (
	validToken = "kqzvwx.jhgfdsplmnbvcxzq" //nolint:gosec // not a credential
	wrongToken = "mnbvcx.qwertyuiopasdfgh"
)

// fixture is a signer under test: its CA, its serving keypair on disk and, once
// started, its address and the number of bytes it has read from its connections.
// The tests use only the gRPC API and the fixture, and start (harness_test.go) runs
// the signer.
type fixture struct {
	caKey ed25519.PrivateKey
	ca    *x509.Certificate
	caPEM []byte
	roots *x509.CertPool

	certPath, keyPath string

	addr string
	read atomic.Int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	f := &fixture{}
	f.caKey, f.ca, f.caPEM = newCA(t)
	f.roots = x509.NewCertPool()
	f.roots.AddCert(f.ca)

	dir := t.TempDir()
	f.certPath, f.keyPath = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	key, der := f.serving(t)
	writePEM(t, f.certPath, "CERTIFICATE", der)
	writePEM(t, f.keyPath, "PRIVATE KEY", key)
	f.start(t)

	return f
}

func newCA(t *testing.T) (ed25519.PrivateKey, *x509.Certificate, []byte) {
	t.Helper()

	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          serial(t),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return key, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func serial(t *testing.T) *big.Int {
	t.Helper()

	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// serving returns a new serving keypair for 127.0.0.1, signed by the CA: the PKCS#8
// key and the certificate's DER.
func (f *fixture) serving(t *testing.T) ([]byte, []byte) {
	t.Helper()

	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial(t),
		Subject:      pkix.Name{CommonName: "talos-csr-signer"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.ca, pub, f.caKey)
	if err != nil {
		t.Fatal(err)
	}

	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	return pkcs8, der
}

// writePEM replaces the file at path in one step, as the kubelet updates a mounted Secret.
func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()

	tmp := path + ".new"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// counting wraps the signer's listener, so that f.read counts the bytes the signer reads.
func (f *fixture) counting(lis net.Listener) net.Listener {
	return countingListener{Listener: lis, read: &f.read}
}

type countingListener struct {
	net.Listener

	read *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	return countingConn{Conn: c, read: l.read}, nil
}

type countingConn struct {
	net.Conn

	read *atomic.Int64
}

func (c countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.read.Add(int64(n))

	return n, err //nolint:wrapcheck
}

// readDuring returns the number of bytes the signer read while do ran and in the
// 200 ms after it.
func (f *fixture) readDuring(do func()) int64 {
	before := f.read.Load()

	do()
	time.Sleep(200 * time.Millisecond)

	return f.read.Load() - before
}

// tlsDial opens a TLS connection to the signer, as gRPC opens one, with the handshake
// done within timeout.
func (f *fixture) tlsDial(timeout time.Duration) (*tls.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	config := &tls.Config{RootCAs: f.roots, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12}

	return tls.DialWithDialer(dialer, "tcp", f.addr, config) //nolint:wrapcheck
}

// client returns a gRPC client of the signer that trusts the CA, as Talos nodes do.
func (f *fixture) client(t *testing.T) pb.SecurityServiceClient { //nolint:ireturn
	t.Helper()

	creds := credentials.NewTLS(&tls.Config{RootCAs: f.roots, MinVersion: tls.VersionTLS12})

	cc, err := grpc.NewClient("passthrough:///"+f.addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = cc.Close() })

	return pb.NewSecurityServiceClient(cc)
}

// call sends csr with token in the "token" metadata field, as Talos does; an empty
// token is not sent.
func call(t *testing.T, c pb.SecurityServiceClient, token string, csr []byte) (*pb.CertificateResponse, error) {
	t.Helper()

	md := metadata.MD{}
	if token != "" {
		md.Append("token", token)
	}

	return callWith(t, c, md, csr)
}

// callWith sends csr with the metadata md.
func callWith(t *testing.T, c pb.SecurityServiceClient, md metadata.MD, csr []byte) (*pb.CertificateResponse, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(t.Context(), md), 10*time.Second)
	defer cancel()

	return c.Certificate(ctx, &pb.CertificateRequest{Csr: csr}) //nolint:wrapcheck
}

// issue sends csr with the valid token and returns the signed certificate, after
// checking that the CA returned with it is the signer's.
func (f *fixture) issue(t *testing.T, csr []byte) *x509.Certificate {
	t.Helper()

	resp, err := call(t, f.client(t), validToken, csr)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(resp.GetCa(), f.caPEM) {
		t.Fatalf("the CA returned is not the signer's:\n%s", resp.GetCa())
	}

	block, _ := pem.Decode(resp.GetCrt())
	if block == nil {
		t.Fatalf("no certificate returned: %q", resp.GetCrt())
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	return cert
}

// csr returns a PEM CSR as a Talos node sends it, with the organizations given.
func csr(t *testing.T, cn string, orgs ...string) []byte {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:     pkix.Name{CommonName: cn, Organization: orgs},
		DNSNames:    []string{cn},
		IPAddresses: []net.IP{net.ParseIP("10.0.0.5")},
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// syncBuffer receives the log output during a test.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureLog sends the standard logger's output to a buffer until the test ends.
// Tests that use it must not run in parallel.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()

	b := &syncBuffer{}
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	return b
}

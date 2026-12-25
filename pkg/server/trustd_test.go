// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/clastix/talos-csr-signer/pkg/server"
)

// The value Talos defines in pkg/machinery/constants/trustd.go.
func TestTrustdServerExtKeyUsageValue(t *testing.T) {
	t.Parallel()

	if got := server.TrustdServerExtKeyUsage.String(); got != "1.3.6.1.4.1.67497.1.1.1" {
		t.Fatalf("TrustdServerExtKeyUsage is %s, want 1.3.6.1.4.1.67497.1.1.1", got)
	}
}

// talosTLSConfig is the TLS configuration a Talos worker dials trustd with when
// .machine.features.trustdCheckExtKeyUsage is enabled: the chain, the address and server
// authentication are verified first, then the trustd extended key usage
// (pkg/grpc/middleware/auth/basic in Talos).
func talosTLSConfig(roots *x509.CertPool) *tls.Config {
	return &tls.Config{
		RootCAs:          roots,
		MinVersion:       tls.VersionTLS12,
		VerifyConnection: func(cs tls.ConnectionState) error { return hasTrustdExtKeyUsage(cs.PeerCertificates[0]) },
	}
}

var errNoTrustdExtKeyUsage = errors.New("server certificate doesn't have the required extended key usage")

func hasTrustdExtKeyUsage(cert *x509.Certificate) error {
	if !slices.ContainsFunc(cert.UnknownExtKeyUsage, server.TrustdServerExtKeyUsage.Equal) {
		return fmt.Errorf("%w %s", errNoTrustdExtKeyUsage, server.TrustdServerExtKeyUsage)
	}

	return nil
}

// A Talos worker that requires the trustd extended key usage accepts the signer, which
// serves its certificate from the files with that usage added, and nothing else changed
// but the serial number.
func TestServingCertificateHasTrustdExtKeyUsage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", f.addr, talosTLSConfig(f.roots))
	if err != nil {
		t.Fatalf("a Talos worker that requires the trustd extended key usage refused the signer: %v", err)
	}

	defer func() { _ = conn.Close() }()

	served := conn.ConnectionState().PeerCertificates[0]
	source := f.fileCertificate(t)

	if !slices.Equal(served.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) ||
		!slices.EqualFunc(served.UnknownExtKeyUsage, []asn1.ObjectIdentifier{server.TrustdServerExtKeyUsage}, asn1.ObjectIdentifier.Equal) {
		t.Errorf("extended key usage %v and %v: want server authentication and %s", served.ExtKeyUsage,
			served.UnknownExtKeyUsage, server.TrustdServerExtKeyUsage)
	}

	if !bytes.Equal(publicKey(t, served), publicKey(t, source)) ||
		served.Subject.String() != source.Subject.String() || served.KeyUsage != source.KeyUsage ||
		!served.NotBefore.Equal(source.NotBefore) || !served.NotAfter.Equal(source.NotAfter) ||
		!slices.EqualFunc(served.IPAddresses, source.IPAddresses, net.IP.Equal) || served.IsCA {
		t.Errorf("served %q %v %v-%v %v CA %v, want the certificate on disk: %q %v %v-%v %v", served.Subject,
			served.KeyUsage, served.NotBefore, served.NotAfter, served.IPAddresses, served.IsCA, source.Subject,
			source.KeyUsage, source.NotBefore, source.NotAfter, source.IPAddresses)
	}

	if served.SerialNumber.Cmp(source.SerialNumber) == 0 {
		t.Error("the copy has the serial number of the certificate on disk, both signed by the same CA")
	}

	// Control: the certificate on disk, served as it is, is refused by the same worker.
	if err := hasTrustdExtKeyUsage(source); err == nil {
		t.Error("the certificate on disk passes the trustd check, so this test proves nothing")
	}
}

// A certificate the signer signs for a worker never carries the trustd extended key
// usage, so a worker's API certificate cannot be presented as trustd's.
func TestIssuedCertificateHasNoTrustdExtKeyUsage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	cert := f.issue(t, csr(t, "worker-2"))

	if len(cert.UnknownExtKeyUsage) != 0 || hasTrustdExtKeyUsage(cert) == nil {
		t.Fatalf("the certificate signed for a worker carries the extended key usages %v", cert.UnknownExtKeyUsage)
	}
}

// What the signer serves for the certificates it can be given.
//
//nolint:paralleltest // captureLog
func TestTrustdExtKeyUsageCases(t *testing.T) {
	caKey, ca, _ := newCA(t)
	otherKey, other, _ := newCA(t)

	for _, tc := range []struct {
		name string
		// signer and parent sign the certificate on disk
		signer      ed25519.PrivateKey
		parent      *x509.Certificate
		extKeyUsage []x509.ExtKeyUsage
		unknown     []asn1.ObjectIdentifier

		asIs        bool
		wantExt     []x509.ExtKeyUsage
		wantWarning bool
	}{
		{
			name: "server auth from cert-manager", signer: caKey, parent: ca,
			extKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			wantExt:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		},
		{
			// cert-manager's default usages carry no extended key usage, which allows any;
			// the copy is narrowed to server authentication, as trustd's own certificate.
			name: "no extended key usage", signer: caKey, parent: ca,
			wantExt: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		},
		{
			name: "already carries it", signer: caKey, parent: ca,
			extKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			unknown:     []asn1.ObjectIdentifier{server.TrustdServerExtKeyUsage},
			asIs:        true,
		},
		{
			name: "signed by another CA", signer: otherKey, parent: other,
			extKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			asIs:        true, wantWarning: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)

			dir := t.TempDir()
			certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
			key, der := servingCertificate(t, tc.signer, tc.parent, tc.extKeyUsage, tc.unknown)
			writePEM(t, certPath, "CERTIFICATE", der)
			writePEM(t, keyPath, "PRIVATE KEY", key)

			keypair, err := server.LoadKeypair(certPath, keyPath, server.WithTrustdExtKeyUsage(ca, caKey))
			if err != nil {
				t.Fatal(err)
			}

			served, err := keypair.GetCertificate(nil)
			if err != nil {
				t.Fatal(err)
			}

			if asIs := bytes.Equal(served.Certificate[0], der); asIs != tc.asIs {
				t.Fatalf("served as it is: %v, want %v", asIs, tc.asIs)
			}

			if warned := strings.Contains(logs.String(), "not signed by the signer's CA"); warned != tc.wantWarning {
				t.Errorf("warning logged: %v, want %v; logs:\n%s", warned, tc.wantWarning, logs)
			}

			if tc.asIs {
				return
			}

			leaf := served.Leaf
			if err := hasTrustdExtKeyUsage(leaf); err != nil || !slices.Equal(leaf.ExtKeyUsage, tc.wantExt) {
				t.Errorf("extended key usage %v and %v, want %v and %s", leaf.ExtKeyUsage, leaf.UnknownExtKeyUsage,
					tc.wantExt, server.TrustdServerExtKeyUsage)
			}

			roots := x509.NewCertPool()
			roots.AddCert(ca)

			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
				t.Errorf("the served certificate does not verify against the CA for server authentication: %v", err)
			}

			// The keypair served must be usable: its key matches the copy.
			if _, err := tls.X509KeyPair(pemBytes("CERTIFICATE", served.Certificate[0]), pemBytes("PRIVATE KEY", key)); err != nil {
				t.Errorf("the served certificate does not match the key on disk: %v", err)
			}
		})
	}
}

// A file that is reloaded unchanged is not signed again: the served serial number stays.
func TestUnchangedCertificateIsNotSignedAgain(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	first := f.servedSerialNumber(t)

	time.Sleep(100 * time.Millisecond) // ten reloads at the harness's 10 ms

	if got := f.servedSerialNumber(t); got != first {
		t.Fatalf("the served serial number changed from %s to %s while the files did not", first, got)
	}
}

func (f *fixture) servedSerialNumber(t *testing.T) string {
	t.Helper()

	conn, err := f.tlsDial(2 * time.Second)
	if err != nil {
		t.Fatalf("TLS handshake with the signer: %v", err)
	}

	defer func() { _ = conn.Close() }()

	return conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
}

// fileCertificate returns the certificate on disk.
func (f *fixture) fileCertificate(t *testing.T) *x509.Certificate {
	t.Helper()

	pair, err := tls.LoadX509KeyPair(f.certPath, f.keyPath)
	if err != nil {
		t.Fatal(err)
	}

	if pair.Leaf == nil {
		t.Fatal("no leaf parsed")
	}

	return pair.Leaf
}

// servingCertificate returns a serving keypair for 127.0.0.1 signed by parent: the
// PKCS#8 key and the certificate's DER.
func servingCertificate(t *testing.T, signer ed25519.PrivateKey, parent *x509.Certificate,
	extKeyUsage []x509.ExtKeyUsage, unknown []asn1.ObjectIdentifier,
) ([]byte, []byte) {
	t.Helper()

	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:       serial(t),
		Subject:            pkix.Name{CommonName: "talos-csr-signer"},
		NotBefore:          time.Now().Add(-time.Minute),
		NotAfter:           time.Now().Add(time.Hour),
		KeyUsage:           x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:        extKeyUsage,
		UnknownExtKeyUsage: unknown,
		IPAddresses:        []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}

	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	return pkcs8, der
}

func pemBytes(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

// publicKey returns the Ed25519 public key of cert.
func publicKey(t *testing.T, cert *x509.Certificate) ed25519.PublicKey {
	t.Helper()

	key, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("the certificate's key is a %T, want Ed25519", cert.PublicKey)
	}

	return key
}

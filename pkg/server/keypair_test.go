// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"testing"
	"time"
)

// The signer serves a renewed serving certificate without a restart, and keeps the one
// it has while the files on disk do not match.
func TestServingCertificateIsReloaded(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	first := f.servedKey(t)

	key, der := f.serving(t)

	renewed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	// The certificate first: it does not match the key on disk, so the signer keeps the
	// keypair it has.
	writePEM(t, f.certPath, "CERTIFICATE", der)
	time.Sleep(100 * time.Millisecond)

	if got := f.servedKey(t); !bytes.Equal(got, first) {
		t.Fatalf("served the key %x while the files did not match, want the first one %x", got, first)
	}

	writePEM(t, f.keyPath, "PRIVATE KEY", key)

	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Equal(f.servedKey(t), publicKey(t, renewed)) {
		if time.Now().After(deadline) {
			t.Fatalf("the renewed certificate %v is not served after 5 seconds", renewed.SerialNumber)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// servedKey returns the public key of the certificate the signer serves. The served
// certificate is a copy of the one on disk with the trustd extended key usage added, so
// the two have the same key and different serial numbers.
func (f *fixture) servedKey(t *testing.T) ed25519.PublicKey {
	t.Helper()

	conn, err := f.tlsDial(2 * time.Second)
	if err != nil {
		t.Fatalf("TLS handshake with the signer: %v", err)
	}

	defer func() { _ = conn.Close() }()

	return publicKey(t, conn.ConnectionState().PeerCertificates[0])
}

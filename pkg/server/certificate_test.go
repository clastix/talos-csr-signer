// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"crypto/x509"
	"net"
	"slices"
	"testing"
	"time"
)

// The signer signs the common name and the addresses asked for, but never an
// Organization, such as a Talos role, and only for server authentication.
func TestIssuedCertificateHasNoOrganization(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	cert := f.issue(t, csr(t, "worker-1", "os:admin", "os:operator"))

	if cert.Subject.CommonName != "worker-1" || !slices.Equal(cert.DNSNames, []string{"worker-1"}) ||
		len(cert.IPAddresses) != 1 || !cert.IPAddresses[0].Equal(net.ParseIP("10.0.0.5")) {
		t.Errorf("subject %q, DNS names %q, IP addresses %v: want worker-1, worker-1 and 10.0.0.5 kept",
			cert.Subject, cert.DNSNames, cert.IPAddresses)
	}

	if len(cert.Subject.Organization) != 0 {
		t.Errorf("the Organization %q was signed, want none", cert.Subject.Organization)
	}

	if !slices.Equal(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || cert.IsCA {
		t.Errorf("extended key usage %v, CA %v: want server authentication only, not a CA", cert.ExtKeyUsage, cert.IsCA)
	}

	serverAuth := x509.VerifyOptions{Roots: f.roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if _, err := cert.Verify(serverAuth); err != nil {
		t.Errorf("the certificate does not verify against the CA for server authentication: %v", err)
	}

	clientAuth := x509.VerifyOptions{Roots: f.roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if _, err := cert.Verify(clientAuth); err == nil {
		t.Error("the certificate verifies against the CA for client authentication")
	}
}

// A signed certificate is valid from the time it is signed, for 30 days.
func TestIssuedCertificateLifetime(t *testing.T) {
	t.Parallel()

	const validity = 30 * 24 * time.Hour

	f := newFixture(t)
	began := time.Now().Truncate(time.Second)
	cert := f.issue(t, csr(t, "worker-1"))
	ended := time.Now()

	if cert.NotBefore.Before(began) || cert.NotBefore.After(ended) {
		t.Errorf("valid from %s, want between %s and %s", cert.NotBefore, began, ended)
	}

	if got := cert.NotAfter.Sub(cert.NotBefore); got < validity-time.Second || got > validity+time.Second {
		t.Errorf("valid for %s, want %s", got, validity)
	}
}

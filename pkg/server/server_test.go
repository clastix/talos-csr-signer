// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/clastix/talos-csr-signer/pkg/proto"
	"github.com/clastix/talos-csr-signer/pkg/server"
)

func testServer(t *testing.T) *server.Server {
	t.Helper()

	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{"talos"}},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, template, template, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}

	return &server.Server{
		CACert:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		CAPrivateKey: caKey,
		ValidToken:   "abcdef.0123456789abcdef",
	}
}

func testCSR(t *testing.T) []byte {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "worker"}}, key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func TestCertificateToken(t *testing.T) {
	t.Parallel()

	s := testServer(t)
	req := &pb.CertificateRequest{Csr: testCSR(t)}

	for name, tc := range map[string]struct {
		md   metadata.MD
		code codes.Code
	}{
		"missing":   {md: metadata.Pairs("other", "x"), code: codes.Unauthenticated},
		"empty":     {md: metadata.Pairs("token", ""), code: codes.Unauthenticated},
		"wrong":     {md: metadata.Pairs("token", "abcdef.0123456789abcdee"), code: codes.Unauthenticated},
		"prefix":    {md: metadata.Pairs("token", "abcdef.0123456789abcdef0"), code: codes.Unauthenticated},
		"truncated": {md: metadata.Pairs("token", "abcdef.0123456789abcde"), code: codes.Unauthenticated},
		"valid":     {md: metadata.Pairs("token", "abcdef.0123456789abcdef"), code: codes.OK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			resp, err := s.Certificate(metadata.NewIncomingContext(context.Background(), tc.md), req)
			if got := status.Code(err); got != tc.code {
				t.Fatalf("code = %v, want %v (err: %v)", got, tc.code, err)
			}

			if tc.code == codes.OK && len(resp.GetCrt()) == 0 {
				t.Fatal("no certificate returned")
			}
		})
	}
}

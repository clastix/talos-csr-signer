// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"crypto/tls"
	"testing"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/clastix/talos-csr-signer/pkg/server"
)

// start runs the signer as main.go does, on a loopback port, with the serving keypair
// read again every 10 ms rather than every ReloadInterval.
func (f *fixture) start(t *testing.T) {
	t.Helper()

	keypair, err := server.LoadKeypair(f.certPath, f.keyPath, server.WithTrustdExtKeyUsage(f.ca, f.caKey))
	if err != nil {
		t.Fatalf("load the serving keypair: %v", err)
	}

	go keypair.Run(t.Context(), 10*time.Millisecond)

	creds := credentials.NewTLS(&tls.Config{GetCertificate: keypair.GetCertificate, MinVersion: tls.VersionTLS12})
	g := server.NewGRPCServer(creds, &server.Server{CACert: f.caPEM, CAPrivateKey: f.caKey, Guard: server.NewGuard(validToken)})

	lis, err := server.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() { _ = g.Serve(f.counting(lis)) }()

	t.Cleanup(g.Stop)

	f.addr = lis.Addr().String()
}

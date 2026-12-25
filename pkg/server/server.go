// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

// Package server is the gRPC implementation for the Talos SecurityServiceServer interface signature.
package server

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/clastix/talos-csr-signer/pkg/proto"
)

// CertificateValidity is how long a signed certificate lasts. Talos requests a new
// certificate long before this, so it bounds how long a certificate signed in error
// stays valid while leaving a signer outage of days without effect on the nodes.
const CertificateValidity = 30 * 24 * time.Hour

// Server is the struct satisfying the SecurityServiceServer interface.
type Server struct {
	pb.UnimplementedSecurityServiceServer
	CACert       []byte
	CAPrivateKey interface{}
	// Guard checks the token of each request; without one, every request is refused.
	Guard *Guard
}

// Certificate implements the SecurityService.Certificate RPC.
//
//nolint:wrapcheck
func (s *Server) Certificate(ctx context.Context, req *pb.CertificateRequest) (*pb.CertificateResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if !s.Guard.Allows(md) {
		return nil, s.Guard.Refuse(ctx, codes.Unauthenticated, "invalid token")
	}

	block, _ := pem.Decode(req.GetCsr())
	if block == nil {
		return nil, s.Guard.Refuse(ctx, codes.InvalidArgument, "failed to decode PEM CSR")
	}

	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, s.Guard.Refuse(ctx, codes.InvalidArgument, fmt.Sprintf("failed to parse CSR: %v", err))
	}

	// Verify CSR signature
	if err := csr.CheckSignature(); err != nil {
		return nil, s.Guard.Refuse(ctx, codes.InvalidArgument, fmt.Sprintf("invalid CSR signature: %v", err))
	}

	// Parse CA certificate
	caBlock, _ := pem.Decode(s.CACert)
	if caBlock == nil {
		return nil, status.Error(codes.Internal, "failed to decode CA certificate")
	}

	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to parse CA cert: %v", err))
	}

	// Create certificate template
	serialNumber, err := generateSerialNumber()
	if err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to generate serial: %v", err))
	}

	// The subject is the requested common name only. An Organization in the CSR, such as
	// a Talos role (os:admin), is never signed: the certificate serves the Talos API and
	// must not be usable to claim a role.
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               pkix.Name{CommonName: csr.Subject.CommonName},
		NotBefore:             now,
		NotAfter:              now.Add(CertificateValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              csr.DNSNames,
		IPAddresses:           csr.IPAddresses,
	}

	// Sign the certificate
	certDER, err := x509.CreateCertificate(nil, template, caCert, csr.PublicKey, s.CAPrivateKey)
	if err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to create certificate: %v", err))
	}

	// Encode signed certificate to PEM
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certDER,
	})

	log.Printf("signed a certificate for %q (DNS names %q, IP addresses %v), valid until %s",
		csr.Subject.CommonName, csr.DNSNames, csr.IPAddresses, template.NotAfter.UTC().Format(time.RFC3339))

	return &pb.CertificateResponse{
		Ca:  s.CACert,
		Crt: certPEM,
	}, nil
}

func generateSerialNumber() (*big.Int, error) {
	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)

	return rand.Int(rand.Reader, serialNumberLimit) //nolint:wrapcheck
}

// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"fmt"
	"log"
	"math/big"
	"slices"
	"sync"
	"time"
)

// ReloadInterval is how often the serving keypair is read again from its files. When
// the serving certificate is renewed in its Secret, the kubelet updates the mounted
// files, and the signer serves the renewed certificate within this interval, without
// a restart.
const ReloadInterval = time.Minute

// TrustdServerExtKeyUsage is the extended key usage that marks a trustd server
// certificate. It is the value of TrustdServerExtKeyUsage in the Talos machinery
// package (pkg/machinery/constants/trustd.go), under the Sidero Labs private
// enterprise number 67497, first released in Talos v1.15.0-beta.0. Talos workers with
// .machine.features.trustdCheckExtKeyUsage enabled, the default for configurations
// generated for Talos 1.15 and later, refuse a trustd server certificate without it.
// It is defined here rather than imported, so the signer does not depend on the Talos
// machinery module for one value; a test pins it.
var TrustdServerExtKeyUsage = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 67497, 1, 1, 1} //nolint:gochecknoglobals,mnd

// Keypair is the signer's serving keypair, read from its files and served through
// tls.Config.GetCertificate.
type Keypair struct {
	certPath, keyPath string
	issuer            *trustdIssuer

	mu sync.RWMutex
	// source is the certificate read from certPath, cert and leaf are what is served:
	// the same certificate, or a copy that carries TrustdServerExtKeyUsage.
	source *x509.Certificate
	cert   *tls.Certificate
	leaf   *x509.Certificate
}

// KeypairOption configures a Keypair.
type KeypairOption func(*Keypair)

// WithTrustdExtKeyUsage makes the signer serve its certificate with
// TrustdServerExtKeyUsage, as Talos trustd does. cert-manager cannot add a custom
// extended key usage to a Certificate, so when the certificate read from the files does
// not carry it and was signed by ca, the signer serves a copy signed by ca with it
// added: the same subject, addresses, validity and public key, a new serial number.
// A certificate signed by another CA is served as it is, with a warning.
func WithTrustdExtKeyUsage(ca *x509.Certificate, key crypto.Signer) KeypairOption {
	return func(k *Keypair) {
		k.issuer = &trustdIssuer{ca: ca, key: key}
	}
}

// LoadKeypair reads the serving keypair from certPath and keyPath.
func LoadKeypair(certPath, keyPath string, opts ...KeypairOption) (*Keypair, error) {
	k := &Keypair{certPath: certPath, keyPath: keyPath}
	for _, opt := range opts {
		opt(k)
	}

	if err := k.Reload(); err != nil {
		return nil, err
	}

	return k, nil
}

// Reload reads the keypair's files again. On an error, the keypair already loaded is
// kept: a read while the files are being replaced can see a certificate and a key that
// do not match, and the next Reload reads them again.
func (k *Keypair) Reload() error {
	pair, err := tls.LoadX509KeyPair(k.certPath, k.keyPath)
	if err != nil {
		return err //nolint:wrapcheck
	}

	source := pair.Leaf
	if source == nil {
		if source, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return err //nolint:wrapcheck
		}
	}

	k.mu.RLock()
	unchanged := k.source != nil && bytes.Equal(k.source.Raw, source.Raw)
	k.mu.RUnlock()

	if unchanged {
		return nil
	}

	cert, leaf := &pair, source

	if k.issuer != nil {
		if cert, leaf, err = k.issuer.serve(&pair, source); err != nil {
			return err
		}
	}

	k.mu.Lock()
	k.source, k.cert, k.leaf = source, cert, leaf
	k.mu.Unlock()

	log.Printf("serving the certificate valid until %s", leaf.NotAfter.UTC().Format(time.RFC3339))

	return nil
}

// Run reloads the keypair every interval until ctx is done.
func (k *Keypair) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := k.Reload(); err != nil {
				k.mu.RLock()
				notAfter := k.leaf.NotAfter
				k.mu.RUnlock()

				log.Printf("failed to reload the serving keypair, still serving the certificate valid until %s: %v",
					notAfter.UTC().Format(time.RFC3339), err)
			}
		}
	}
}

// GetCertificate returns the keypair loaded last. It is the tls.Config hook.
func (k *Keypair) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()

	return k.cert, nil
}

// trustdIssuer adds TrustdServerExtKeyUsage to the serving certificate.
type trustdIssuer struct {
	ca  *x509.Certificate
	key crypto.Signer
}

// serve returns the keypair to serve for pair, whose certificate is source.
func (i *trustdIssuer) serve(pair *tls.Certificate, source *x509.Certificate) (*tls.Certificate, *x509.Certificate, error) {
	if slices.ContainsFunc(source.UnknownExtKeyUsage, TrustdServerExtKeyUsage.Equal) {
		return pair, source, nil
	}

	if err := source.CheckSignatureFrom(i.ca); err != nil {
		log.Printf("the serving certificate is not signed by the signer's CA, so it is served without the trustd "+
			"extended key usage %s, and Talos workers with trustdCheckExtKeyUsage enabled refuse it: %v",
			TrustdServerExtKeyUsage, err)

		return pair, source, nil
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) //nolint:mnd
	if err != nil {
		return nil, nil, fmt.Errorf("serial number: %w", err)
	}

	// No extended key usage means any usage; the copy is narrowed to server
	// authentication, as Talos trustd's own certificate is.
	extKeyUsage := source.ExtKeyUsage
	if len(extKeyUsage) == 0 && len(source.UnknownExtKeyUsage) == 0 {
		extKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}

	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               source.Subject,
		NotBefore:             source.NotBefore,
		NotAfter:              source.NotAfter,
		KeyUsage:              source.KeyUsage,
		ExtKeyUsage:           extKeyUsage,
		UnknownExtKeyUsage:    append(slices.Clone(source.UnknownExtKeyUsage), TrustdServerExtKeyUsage),
		BasicConstraintsValid: true,
		DNSNames:              source.DNSNames,
		IPAddresses:           source.IPAddresses,
		URIs:                  source.URIs,
		EmailAddresses:        source.EmailAddresses,
		SubjectKeyId:          source.SubjectKeyId,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, i.ca, source.PublicKey, i.key)
	if err != nil {
		return nil, nil, fmt.Errorf("add the trustd extended key usage to the serving certificate: %w", err)
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parse the serving certificate: %w", err)
	}

	cert := &tls.Certificate{
		Certificate: append([][]byte{der}, pair.Certificate[1:]...),
		PrivateKey:  pair.PrivateKey,
		Leaf:        leaf,
	}

	return cert, leaf, nil
}

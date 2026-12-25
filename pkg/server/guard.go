// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
)

// RefusalLogInterval is the shortest time between two log lines about refused requests.
const RefusalLogInterval = time.Second

// Guard checks the token carried by a request and logs the requests it refuses.
// It never logs a token, or any part of one.
type Guard struct {
	digest [sha256.Size]byte

	mu         sync.Mutex
	next       time.Time
	suppressed int
}

// NewGuard returns a Guard that accepts the given token.
func NewGuard(token string) *Guard {
	return &Guard{digest: sha256.Sum256([]byte(token))}
}

// Allows reports whether md carries exactly one token, and it is the valid one.
// Talos sends the token in the "token" metadata field, not as an authorization header.
// The SHA-256 digests of both tokens are compared with crypto/subtle, so the time
// taken does not depend on how much of the token presented matches the valid one,
// nor on the valid token's length.
func (g *Guard) Allows(md metadata.MD) bool {
	if g == nil {
		return false
	}

	got := md.Get("token")
	if len(got) != 1 {
		return false
	}

	digest := sha256.Sum256([]byte(got[0]))

	return subtle.ConstantTimeCompare(digest[:], g.digest[:]) == 1
}

// Tap refuses a request without the valid token on its headers, before gRPC reads its
// body, so that a client without the token never has a message read or decoded. It is
// installed with grpc.InTapHandle; Server.Certificate checks the token again.
func (g *Guard) Tap(ctx context.Context, info *tap.Info) (context.Context, error) {
	if !g.Allows(info.Header) {
		return ctx, g.Refuse(ctx, codes.Unauthenticated, "invalid token")
	}

	return ctx, nil
}

// Refuse logs a refused request and returns the status error for the client.
// At most one line is written every RefusalLogInterval, with the number of refusals
// not logged since the previous line, so that a client cannot flood the log.
// The reason is logged as given, so it must never carry the token.
//
//nolint:wrapcheck
func (g *Guard) Refuse(ctx context.Context, code codes.Code, reason string) error {
	err := status.Error(code, reason)
	if g == nil {
		return err
	}

	g.mu.Lock()

	now := time.Now()
	if now.Before(g.next) {
		g.suppressed++
		g.mu.Unlock()

		return err
	}

	suppressed := g.suppressed
	g.suppressed, g.next = 0, now.Add(RefusalLogInterval)
	g.mu.Unlock()

	from := "an unknown peer"
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		from = p.Addr.String()
	}

	log.Printf("refused a request from %s: %s (%d more refused since the last such line)", from, reason, suppressed)

	return err
}

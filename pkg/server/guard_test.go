// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/clastix/talos-csr-signer/pkg/server"
)

// The time the token check takes does not depend on how much of the token presented
// matches the valid one. The tokens are long, so that a comparison that stops at the
// first differing byte shows clearly: it is more than ten times faster on a token
// that differs at its first byte than on one that differs at its last.
func TestTokenCheckTimeDoesNotDependOnTheMatch(t *testing.T) { //nolint:paralleltest // measures time
	const (
		size   = 64 << 10
		rounds = 200
		calls  = 10
	)

	valid := strings.Repeat("a", size)
	g := server.NewGuard(valid)
	differsFirst := metadata.Pairs("token", "b"+valid[1:])
	differsLast := metadata.Pairs("token", valid[:size-1]+"b")

	if g.Allows(differsFirst) || g.Allows(differsLast) {
		t.Fatal("a wrong token is allowed")
	}

	measure := func(md metadata.MD) time.Duration {
		began := time.Now()

		for range calls {
			g.Allows(md)
		}

		return time.Since(began)
	}

	// The fastest of many rounds, taken in turn, leaves out the scheduler's noise.
	first, last := time.Duration(1<<62), time.Duration(1<<62)
	for range rounds {
		first = min(first, measure(differsFirst))
		last = min(last, measure(differsLast))
	}

	t.Logf("%d checks of a token that differs at its first byte: %s, at its last byte: %s", calls, first, last)

	if fast, slow := min(first, last), max(first, last); fast <= 0 || float64(slow)/float64(fast) > 1.5 {
		t.Errorf("checking a token that differs at its first byte takes %s, at its last byte %s: want about the same", first, last)
	}
}

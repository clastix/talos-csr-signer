// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// refusalLogInterval is how often, at most, the signer logs a refused request.
const refusalLogInterval = time.Second

// No run of six characters of a token, the valid one or one presented, reaches the
// logs: not for a wrong token, a short one, a token sent in another metadata field,
// a request that is not a CSR, or a signed certificate.
func TestNoTokenInTheLogs(t *testing.T) { //nolint:paralleltest // captures the standard logger
	logs := captureLog(t)
	f := newFixture(t)
	c := f.client(t)
	pause := func() { time.Sleep(refusalLogInterval + 100*time.Millisecond) }

	if _, err := call(t, c, wrongToken, csr(t, "worker-1")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a wrong token: got %v, want Unauthenticated", err)
	}

	pause()

	if _, err := call(t, c, wrongToken[:8], csr(t, "worker-1")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a short token: got %v, want Unauthenticated", err)
	}

	pause()

	md := metadata.Pairs("authorization", "Bearer "+validToken)
	if _, err := callWith(t, c, md, csr(t, "worker-1")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("the token in the authorization field: got %v, want Unauthenticated", err)
	}

	pause()

	if _, err := call(t, c, validToken, []byte("not a CSR")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a request that is not a CSR: got %v, want InvalidArgument", err)
	}

	if _, err := call(t, c, validToken, csr(t, "worker-1")); err != nil {
		t.Fatal(err)
	}

	out := logs.String()
	if !strings.Contains(out, "worker-1") {
		t.Fatalf("the signed certificate was not logged, so the capture proves nothing:\n%s", out)
	}

	for _, token := range []string{validToken, wrongToken} {
		for i := 0; i+6 <= len(token); i++ {
			if run := token[i : i+6]; strings.Contains(out, run) {
				t.Errorf("the logs carry %q, from the token %q:\n%s", run, token, out)

				break
			}
		}
	}
}

// The signer signs for exactly one token, the valid one: not for no token, an empty
// one, a wrong one, a prefix or an extension of the valid one, or several tokens.
func TestTokenCheck(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.client(t)

	for _, tc := range []struct {
		name   string
		tokens []string
		want   codes.Code
	}{
		{"the valid token", []string{validToken}, codes.OK},
		{"no token", nil, codes.Unauthenticated},
		{"an empty token", []string{""}, codes.Unauthenticated},
		{"a wrong token", []string{wrongToken}, codes.Unauthenticated},
		{"a prefix of the valid token", []string{validToken[:8]}, codes.Unauthenticated},
		{"the valid token extended", []string{validToken + "a"}, codes.Unauthenticated},
		{"the valid token, then a wrong one", []string{validToken, wrongToken}, codes.Unauthenticated},
		{"a wrong token, then the valid one", []string{wrongToken, validToken}, codes.Unauthenticated},
	} {
		md := metadata.MD{}
		for _, token := range tc.tokens {
			md.Append("token", token)
		}

		if _, err := callWith(t, c, md, csr(t, "worker-1")); status.Code(err) != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

// A flood of refused requests writes about one log line a second, not one or more
// lines per request.
func TestRefusalsAreLoggedAtALimitedRate(t *testing.T) { //nolint:paralleltest // captures the standard logger
	f := newFixture(t)
	c := f.client(t)
	logs := captureLog(t)

	const flood = 50

	began := time.Now()

	for range flood {
		if _, err := call(t, c, wrongToken, csr(t, "worker-1")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("a wrong token: got %v, want Unauthenticated", err)
		}
	}

	elapsed := time.Since(began)

	lines := strings.Count(logs.String(), "\n")
	if lines < 1 {
		t.Fatal("no refusal logged")
	}

	if most := int(elapsed/refusalLogInterval) + 2; lines > most {
		t.Fatalf("%d refused requests in %s wrote %d log lines, want at most %d:\n%s", flood, elapsed, lines, most, logs)
	}

	time.Sleep(refusalLogInterval + 100*time.Millisecond)

	if _, err := call(t, c, wrongToken, csr(t, "worker-1")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a wrong token: got %v, want Unauthenticated", err)
	}

	if after := strings.Count(logs.String(), "\n"); after != lines+1 {
		t.Fatalf("a refusal after a pause wrote %d log lines, want 1", after-lines)
	}
}

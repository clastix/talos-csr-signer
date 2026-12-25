// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net"
	"time"

	"golang.org/x/net/netutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	pb "github.com/clastix/talos-csr-signer/pkg/proto"
)

// Limits on what a client can make the signer read and hold, most of it before its token
// is checked. A Talos node sends one request at a time: a CSR of under 2 KiB, with well
// under 1 KiB of headers.
const (
	// MaxRequestBytes is the largest request message read (gRPC's default is 4 MiB).
	MaxRequestBytes = 16 << 10
	// MaxHeaderListBytes is the largest header list read (gRPC's default is 16 MiB).
	// A header longer than this, or a header list that goes on past it, closes the connection.
	MaxHeaderListBytes = 8 << 10
	// MaxConcurrentStreams is the most requests one connection carries at once (gRPC's
	// default is unlimited).
	MaxConcurrentStreams = 4
	// MaxConnections is the most connections served at once. A further connection waits
	// to be accepted until one of them closes.
	MaxConnections = 64
	// HandshakeTimeout is how long a new connection has to finish its TLS and HTTP/2
	// handshake before it is closed (gRPC's default is 120 seconds), so that connections
	// opened and left silent cannot hold every place for long.
	HandshakeTimeout = 5 * time.Second
	// IdleTimeout closes a connection with no request open for this long. A connection
	// whose peer stops answering pings is closed too.
	IdleTimeout = 2 * time.Minute
	// PingTimeout is how long the peer has to answer a ping.
	PingTimeout = 20 * time.Second
)

// NewGRPCServer returns the signer's gRPC server with srv registered. The token is
// checked on the request headers, before the body is read (Guard.Tap), and the limits
// above apply.
func NewGRPCServer(creds credentials.TransportCredentials, srv *Server) *grpc.Server {
	g := grpc.NewServer(
		grpc.Creds(creds),
		grpc.InTapHandle(srv.Guard.Tap),
		grpc.MaxRecvMsgSize(MaxRequestBytes),
		grpc.MaxHeaderListSize(MaxHeaderListBytes),
		grpc.MaxConcurrentStreams(MaxConcurrentStreams),
		grpc.ConnectionTimeout(HandshakeTimeout),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: IdleTimeout,
			Time:              IdleTimeout,
			Timeout:           PingTimeout,
		}),
	)
	pb.RegisterSecurityServiceServer(g, srv)

	return g
}

// Listen returns the signer's TCP listener on address, which serves at most
// MaxConnections connections at once.
func Listen(address string) (net.Listener, error) {
	lis, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	return netutil.LimitListener(lis, MaxConnections), nil
}

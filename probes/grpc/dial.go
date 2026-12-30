// Copyright 2026 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package grpc

import (
	"context"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	xdscreds "google.golang.org/grpc/credentials/xds"
)

// blockingDial dials address with creds and blocks until the connection is
// ready or a dial/handshake error occurs.
func blockingDial(ctx context.Context, network, address string, creds credentials.TransportCredentials, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}

	if strings.HasPrefix(address, "xds:///") {
		var err error
		creds, err = xdscreds.NewClientCredentials(xdscreds.ClientOptions{FallbackCreds: creds})
		if err != nil {
			return nil, err
		}
	}

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	defer close(done)

	connCh := make(chan *grpc.ClientConn)
	errCh := make(chan error, 1)
	writeErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	creds = &errSignalingCreds{
		TransportCredentials: creds,
		writeErr:             writeErr,
	}

	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			writeErr(err)
		}
		return conn, err
	}

	go func() {
		// Intentionally use grpc.DialContext + WithBlock + FailOnNonTempDialError
		// (see rationale in Probe.connect): probers need connection errors to
		// fail fast with actionable diagnostics before sending RPCs.
		dialOpts := append([]grpc.DialOption{grpc.FailOnNonTempDialError(true)}, opts...)
		dialOpts = append(dialOpts, grpc.WithBlock(), grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(creds))

		conn, err := grpc.DialContext(dialCtx, address, dialOpts...)
		if err != nil {
			writeErr(err)
			return
		}
		select {
		case connCh <- conn:
		case <-done:
			// Caller already returned (error or ctx.Done); close to avoid leaking.
			conn.Close()
		}
	}()

	select {
	case conn := <-connCh:
		return conn, nil
	case err := <-errCh:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type errSignalingCreds struct {
	credentials.TransportCredentials
	writeErr func(error)
}

func (c *errSignalingCreds) Clone() credentials.TransportCredentials {
	return &errSignalingCreds{
		TransportCredentials: c.TransportCredentials.Clone(),
		writeErr:             c.writeErr,
	}
}

func (c *errSignalingCreds) ClientHandshake(ctx context.Context, addr string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, auth, err := c.TransportCredentials.ClientHandshake(ctx, addr, rawConn)
	if err != nil {
		c.writeErr(err)
	}
	return conn, auth, err
}

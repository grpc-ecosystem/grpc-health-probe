// Copyright 2026 Google LLC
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

package gracefulconn

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// TestClose_GRPCDoesNotExtendDrain checks the drain bound under a real grpc-go
// client whose server answers the health check but never closes its socket.
// grpc-go's transport sets a read deadline of its own, one second ahead, every
// time it is closed, including when its reader fails during the drain.
func TestClose_GRPCDoesNotExtendDrain(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	open := &keepOpenListener{Listener: ln, conns: make(chan net.Conn, 1)}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(open) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = (<-open.conns).Close()
	})

	const drain = 200 * time.Millisecond
	cc, err := grpc.NewClient("passthrough:///"+ln.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(Dialer(drain)))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := healthpb.NewHealthClient(cc).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("health check: %v", err)
	}

	start := time.Now()
	if err := cc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed < drain || elapsed > drain+500*time.Millisecond {
		t.Errorf("Close took %v, want about %v", elapsed, drain)
	}
}

// keepOpenListener accepts connections whose Close leaves the socket open, so
// the client never sees a FIN. It hands the first real connection to conns.
type keepOpenListener struct {
	net.Listener
	conns chan net.Conn
}

func (l *keepOpenListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.conns <- c
	return keepOpenConn{c}, nil
}

type keepOpenConn struct{ net.Conn }

func (keepOpenConn) Close() error { return nil }

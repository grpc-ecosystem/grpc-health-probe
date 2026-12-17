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

package e2e

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// TestDrainDoesNotDelayExit runs the probe against a server that answers
// SERVING and then never closes its socket. Waiting for the server's FIN must
// not keep the probe running past the RPC deadline, nor past the time after
// which whoever runs it may kill it, or a successful check becomes a failed one.
// A probe that is given more time with -drain-budget must use it, or a server
// that is slow to answer sees a reset.
//
// The time is measured from the server's answer to the probe's exit, which
// leaves out how long the probe takes to start.
func TestDrainDoesNotDelayExit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		connectAfter time.Duration
		answerAfter  time.Duration
		rpcTimeout   time.Duration
		drainBudget  time.Duration // the probe's default if zero
		// minExit is set where the probe has to wait for the server's FIN.
		minExit time.Duration
		// maxExit leaves room for a slow machine, but is less than the probe
		// would take without the limit that the case is about.
		maxExit time.Duration
	}{
		{
			// The RPC deadline is 250ms after the answer; the probe would
			// otherwise wait 500ms.
			name:        "rpc deadline",
			answerAfter: 50 * time.Millisecond,
			rpcTimeout:  300 * time.Millisecond,
			maxExit:     375 * time.Millisecond,
		},
		{
			// Connecting and the RPC use up the probe's budget for waiting,
			// though the RPC deadline is still 400ms away.
			name:         "slow connection and answer",
			connectAfter: 150 * time.Millisecond,
			answerAfter:  600 * time.Millisecond,
			rpcTimeout:   time.Second,
			maxExit:      200 * time.Millisecond,
		},
		{
			// The default budget is used up before the answer, but this probe
			// may take longer, so it waits its usual 500ms.
			name:        "raised drain budget",
			answerAfter: 800 * time.Millisecond,
			rpcTimeout:  3 * time.Second,
			drainBudget: 3 * time.Second,
			minExit:     400 * time.Millisecond,
			maxExit:     time.Second,
		},
	} {
		for _, useTLS := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/tls=%t", tc.name, useTLS), func(t *testing.T) {
				handler := &slowHealth{delay: tc.answerAfter, answered: make(chan time.Time, 1)}
				srv := startHealthServer(t, serverConfig{
					tls:     useTLS,
					handler: handler,
					wrapListener: func(ln net.Listener) net.Listener {
						return &noFINListener{Listener: ln, t: t, delay: tc.connectAfter}
					},
				})
				args := []string{"-addr", srv.addr, "-connect-timeout", "5s", "-rpc-timeout", tc.rpcTimeout.String()}
				if tc.drainBudget > 0 {
					args = append(args, "-drain-budget", tc.drainBudget.String())
				}
				if useTLS {
					args = append(args, "-tls", "-tls-no-verify")
				}
				code, out := runProbe(t, args...)
				exited := time.Now()
				if code != 0 || !strings.Contains(out, "status: SERVING") {
					t.Fatalf("exit %d, output:\n%s", code, out)
				}
				// The handler reports before it answers, so there is nothing to
				// wait for: an empty channel means it was never called.
				select {
				case answered := <-handler.answered:
					if took := exited.Sub(answered); took < tc.minExit || took > tc.maxExit {
						t.Errorf("probe exited %v after the server's answer, want %v to %v", took, tc.minExit, tc.maxExit)
					}
				default:
					t.Fatalf("probe reported SERVING without calling the health service, output:\n%s", out)
				}
			})
		}
	}
}

// TestFailedHandshakeDoesNotDelayRetry runs the probe against a server whose
// first TLS handshake fails and whose socket then stays open. grpc-go closes
// that connection before it retries, so waiting for the server's FIN there
// would delay the retry and could use up the connect timeout, whatever the
// drain budget.
func TestFailedHandshakeDoesNotDelayRetry(t *testing.T) {
	// grpc-go retries a second after the first failure; the wait for a FIN
	// would add 500ms.
	const maxGap = 1300 * time.Millisecond
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"default drain budget", nil},
		{"no drain budget", []string{"-drain-budget", "0"}},
		{"raised drain budget", []string{"-drain-budget", "5s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted := make(chan time.Time, 2)
			srv := startHealthServer(t, serverConfig{
				tls: true,
				wrapListener: func(ln net.Listener) net.Listener {
					return &brokenFirstListener{Listener: ln, t: t, accepted: accepted}
				},
			})
			args := append([]string{"-addr", srv.addr, "-tls", "-tls-no-verify", "-connect-timeout", "5s"}, tc.args...)
			code, out := runProbe(t, args...)
			if code != 0 || !strings.Contains(out, "status: SERVING") {
				t.Fatalf("exit %d, output:\n%s", code, out)
			}
			if len(accepted) != 2 {
				t.Fatalf("server accepted %d connections, want 2; output:\n%s", len(accepted), out)
			}
			first, second := <-accepted, <-accepted
			if gap := second.Sub(first); gap > maxGap {
				t.Errorf("probe connected again %v after the first connection, want at most %v", gap, maxGap)
			}
		})
	}
}

// brokenFirstListener answers the first connection with something other than
// TLS and keeps its socket open until the test ends. It hands later connections
// to the server, and reports when it accepted each of the first two.
type brokenFirstListener struct {
	net.Listener
	t        *testing.T
	accepted chan time.Time
	broken   bool
}

func (l *brokenFirstListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.accepted <- time.Now():
		default:
		}
		if l.broken {
			return c, nil
		}
		l.broken = true
		l.t.Cleanup(func() { _ = c.Close() })
		_, _ = c.Write([]byte("this is not TLS"))
	}
}

// slowHealth answers SERVING after delay and reports when it did.
type slowHealth struct {
	healthpb.UnimplementedHealthServer
	delay    time.Duration
	answered chan time.Time
}

func (h *slowHealth) Check(context.Context, *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	time.Sleep(h.delay)
	h.answered <- time.Now()
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

// noFINListener accepts connections whose sockets stay open until the test
// ends, even after the server has closed them. The server gets to serve a
// connection only after delay, which is how long connecting then takes.
type noFINListener struct {
	net.Listener
	t     *testing.T
	delay time.Duration
}

func (l *noFINListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.t.Cleanup(func() { _ = c.Close() })
	time.Sleep(l.delay)
	return noFINConn{c}, nil
}

type noFINConn struct{ net.Conn }

func (noFINConn) Close() error { return nil }

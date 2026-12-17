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
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// TestConnectProxy runs the probe against a server that it can reach only
// through the CONNECT proxy in HTTPS_PROXY, which grpc-go's own dialer uses.
// The server's host name does not resolve, so a probe that connects directly
// fails.
func TestConnectProxy(t *testing.T) {
	const target = "health.invalid:50051"
	for _, useTLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%t", useTLS), func(t *testing.T) {
			srv := startHealthServer(t, serverConfig{tls: useTLS})
			proxy, connects := startConnectProxy(t, srv.addr)
			t.Setenv("HTTPS_PROXY", "http://"+proxy)
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			args := []string{"-addr", target}
			if useTLS {
				args = append(args, "-tls", "-tls-no-verify")
			}
			code, out := runProbe(t, args...)
			if code != 0 || !strings.Contains(out, "status: SERVING") {
				t.Fatalf("exit %d, output:\n%s", code, out)
			}
			select {
			case got := <-connects:
				if got != target {
					t.Errorf("proxy was asked to connect to %q, want %q", got, target)
				}
			default:
				t.Error("probe did not use the proxy")
			}
		})
	}
}

// startConnectProxy runs an HTTP proxy that answers every CONNECT request with
// a tunnel to addr. It returns its own address and the requested targets.
func startConnectProxy(t *testing.T, addr string) (proxy string, connects <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	targets := make(chan string, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				req, err := http.ReadRequest(r)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				targets <- req.Host
				up, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer up.Close()
				if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
					return
				}
				go func() {
					_, _ = io.Copy(up, r)
					_ = up.(*net.TCPConn).CloseWrite()
				}()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String(), targets
}

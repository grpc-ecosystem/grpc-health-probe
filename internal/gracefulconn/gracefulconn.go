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

// Package gracefulconn provides a net.Conn whose Close ends the TCP
// connection with a FIN/ACK exchange instead of a reset.
//
// A plain close() makes the kernel send RST when the receive buffer still
// holds unread data (Linux), or when the peer sends anything after the socket
// is gone (every OS). Both happen at the end of a health check: the server
// answers the client's GOAWAY or TLS close_notify, and the client has already
// closed. grpc-go's ClientConn.Close does a hard close of the socket and offers
// no hook to change that, but it passes the net.Conn through the transport
// credentials, which may replace it. This package half-closes the socket (sending FIN), drains whatever
// the peer still sends until its FIN arrives, and only then closes.
//
// See https://github.com/grpc-ecosystem/grpc-health-probe/issues/34.
package gracefulconn

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/credentials"
)

// DefaultDrainTimeout bounds how long Close waits for the peer's FIN after
// sending ours. A well-behaved server closes as soon as it reads EOF, so the
// wait is one round trip. The bound matters for a peer that closes late or
// never, which may still have answered the health check: the wait then delays
// the result of a successful check. See Credentials.SetDrainDeadline.
const DefaultDrainTimeout = 500 * time.Millisecond

// Credentials wraps the transport credentials of a grpc-go client so that its
// connections close gracefully. Create it with NewCredentials.
//
// The handshake is where grpc-go hands the raw connection to its caller's code.
// Wrapping the connection there, rather than in a custom dialer, keeps grpc-go's
// own dialer and with it the support for CONNECT proxies (HTTPS_PROXY).
type Credentials struct {
	credentials.TransportCredentials
	limit *limit // shared with the clones that grpc-go makes
}

// NewCredentials returns creds with connections that drain for at most
// drainTimeout when they are closed.
func NewCredentials(creds credentials.TransportCredentials, drainTimeout time.Duration) *Credentials {
	return &Credentials{TransportCredentials: creds, limit: &limit{timeout: drainTimeout}}
}

// SetDrainDeadline makes every drain that starts after the call end by t, even
// if the drain timeout has not passed yet. It applies to connections that are
// already open, so the caller can set it once it knows its own deadline.
func (c *Credentials) SetDrainDeadline(t time.Time) {
	c.limit.deadline.Store(&t)
}

// ClientHandshake implements credentials.TransportCredentials.
func (c *Credentials) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return c.TransportCredentials.ClientHandshake(ctx, authority, &conn{Conn: rawConn, drainLimit: c.limit.get})
}

// Clone implements credentials.TransportCredentials.
func (c *Credentials) Clone() credentials.TransportCredentials {
	return &Credentials{TransportCredentials: c.TransportCredentials.Clone(), limit: c.limit}
}

type limit struct {
	timeout  time.Duration
	deadline atomic.Pointer[time.Time]
}

// get returns how long a drain that starts now may take. It is zero or negative
// once the deadline has passed.
func (l *limit) get() time.Duration {
	if t := l.deadline.Load(); t != nil {
		return min(l.timeout, time.Until(*t))
	}
	return l.timeout
}

// Wrap returns c with a graceful Close. Connections without CloseWrite (for
// example net.Pipe, or grpc-go's own wrapper around a proxied connection whose
// server sent data right behind the proxy's response) are closed normally.
func Wrap(c net.Conn, drainTimeout time.Duration) net.Conn {
	return &conn{Conn: c, drainLimit: func() time.Duration { return drainTimeout }}
}

type conn struct {
	net.Conn
	drainLimit func() time.Duration // asked when the drain starts

	mu       sync.Mutex
	draining bool

	once     sync.Once
	closeErr error
}

func (c *conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draining {
		return nil
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draining {
		return c.Conn.SetWriteDeadline(t)
	}
	return c.Conn.SetDeadline(t)
}

type closeWriter interface {
	CloseWrite() error
}

// Close half-closes the connection, drains it until the peer closes its side
// or the drain limit passes, then closes the socket. It is safe to call while
// another goroutine is blocked in Read on the same connection: both readers
// observe the peer's EOF, and the final close unblocks whatever remains.
func (c *conn) Close() error {
	c.once.Do(func() {
		closeSocket := sync.OnceValue(c.Conn.Close)
		if cw, ok := c.Conn.(closeWriter); ok {
			// A failed CloseWrite means the socket is already dead; skip the wait.
			if err := cw.CloseWrite(); err == nil {
				// The caller shares the read deadline and may move it during the
				// drain: grpc-go sets it a second ahead on every transport close,
				// also when its reader fails. So a timer enforces the bound, and
				// a deadline left from before or updated during the drain must not
				// cut it short.
				c.mu.Lock()
				c.draining = true
				_ = c.Conn.SetReadDeadline(time.Time{})
				c.mu.Unlock()
				timer := time.AfterFunc(c.drainLimit(), func() { _ = closeSocket() })
				_, _ = io.Copy(io.Discard, c.Conn)
				timer.Stop()
			}
		}
		c.closeErr = closeSocket()
		c.mu.Lock()
		c.draining = false
		c.mu.Unlock()
	})
	return c.closeErr
}

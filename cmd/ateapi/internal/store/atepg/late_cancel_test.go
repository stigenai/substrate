// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package atepg

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPoolReusesConnectionAfterLateCancel cancels a query after pgx has
// buffered its response. The next query on the same connection must not get the
// read timeout of the canceled one (jackc/pgx#2673).
func TestPoolReusesConnectionAfterLateCancel(t *testing.T) {
	requirePool(t)
	cfg, err := poolConfig(containerDSN, "atepg")
	if err != nil {
		t.Fatalf("poolConfig: %v", err)
	}
	cfg.MaxConns = 1
	// A ping after an idle second would use the armed write.
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	conn := &lateCancelConn{responded: make(chan struct{}, 1), timedOut: make(chan struct{}, 1)}
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil || conn.Conn != nil {
			return c, err
		}
		conn.Conn = c
		return conn, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	defer pool.Close()

	query := func(ctx context.Context) error {
		var got int
		return pool.QueryRow(ctx, "SELECT $1::int", 1).Scan(&got)
	}
	// Prepare the statement, so that the next write runs it.
	if err := query(t.Context()); err != nil {
		t.Fatalf("first query: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn.cancel = cancel
	if err := query(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the query was not canceled")
	}
	if err := query(t.Context()); err != nil {
		t.Errorf("query after the canceled one: %v", err)
	}
	if got := pool.Stat().NewConnsCount(); got != 1 {
		t.Errorf("new connections = %d, want 1", got)
	}
}

// lateCancelConn holds one write open until pgx's background reader has read
// the whole response, then cancels the query and waits for the read to time out.
type lateCancelConn struct {
	net.Conn
	cancel    context.CancelFunc // set to arm the next write
	responded chan struct{}
	timedOut  chan struct{}
}

func (c *lateCancelConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	// ReadyForQuery, idle: the last message of a response.
	if bytes.HasSuffix(b[:n], []byte{'Z', 0, 0, 0, 5, 'I'}) {
		select {
		case c.responded <- struct{}{}:
		default:
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		select {
		case c.timedOut <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (c *lateCancelConn) Write(b []byte) (int, error) {
	cancel := c.cancel
	if cancel == nil {
		return c.Conn.Write(b)
	}
	c.cancel = nil
	// Drop the signal of an earlier response.
	select {
	case <-c.responded:
	default:
	}
	n, err := c.Conn.Write(b)
	if err != nil {
		return n, err
	}
	select {
	case <-c.responded:
		cancel()
	case <-time.After(10 * time.Second):
		return n, errors.New("lateCancelConn: pgx did not read the response in the background")
	}
	select {
	case <-c.timedOut:
		return n, nil
	case <-time.After(10 * time.Second):
		return n, errors.New("lateCancelConn: the background read did not time out after the cancel")
	}
}

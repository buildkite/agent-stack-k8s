package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent-stack-k8s/v2/api"
)

// Use in-memory connections so synctest can advance the real health check timers.
type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	c, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l pipeListener) Close() error   { close(l); return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

type pollConn struct {
	net.Conn
	silent atomic.Bool
}

func (c *pollConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestScheduledJobsRecoversFromSilentHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var protocols http.Protocols
		protocols.SetUnencryptedHTTP2(true)
		listener := make(pipeListener)
		server := &http.Server{Protocols: &protocols}
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				// A slow response should survive as long as the server answers PINGs.
				time.Sleep(50 * time.Second)
				fmt.Fprint(w, `{"jobs":[]}`)
				return
			}
			fmt.Fprint(w, `{"key":"test","cluster_queue_key":"default"}`)
		})
		go func() { _ = server.Serve(listener) }()
		defer server.Close()

		original := http.DefaultTransport
		defer func() { http.DefaultTransport = original }()
		var first atomic.Pointer[pollConn]
		transport := &http.Transport{Protocols: &protocols}
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			client, peer := net.Pipe()
			listener <- peer
			conn := &pollConn{Conn: client}
			first.CompareAndSwap(nil, conn)
			return conn, nil
		}
		http.DefaultTransport = transport

		ctx := t.Context()
		client, err := api.NewAgentClient(ctx, api.AgentClientOpts{Endpoint: "http://test", Token: "test", Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := client.GetScheduledJobs(ctx, "", 1); err != nil {
			t.Fatalf("slow poll: %v", err)
		}

		first.Load().silent.Store(true)
		start := time.Now()
		if _, _, err := client.GetScheduledJobs(ctx, "", 1); err == nil {
			t.Fatal("poll unexpectedly succeeded on a silent connection")
		}
		if elapsed := time.Since(start); elapsed != 45*time.Second {
			t.Fatalf("silent poll failed after %v, want 45s", elapsed)
		}
		if _, _, err := client.GetScheduledJobs(ctx, "", 1); err != nil {
			t.Fatalf("poll on fresh connection: %v", err)
		}
	})
}

package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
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

type testConn struct {
	net.Conn
	silent atomic.Bool
	closed atomic.Bool
}

func (c *testConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *testConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// connNumber is the context key for the number of the connection that a request
// to serveHTTP2 arrived on, starting from 1.
type connNumber struct{}

// serveHTTP2 points http.DefaultTransport at an in-memory HTTP/2 server for the
// rest of the test. It returns the client connections in the order they open.
func serveHTTP2(t *testing.T, handler http.HandlerFunc) <-chan *testConn {
	t.Helper()
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	listener := make(pipeListener)
	accepted := 0
	server := &http.Server{
		Protocols: &protocols,
		Handler:   handler,
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			accepted++
			return context.WithValue(ctx, connNumber{}, accepted)
		},
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	conns := make(chan *testConn, 10)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Protocols = &protocols
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		listener <- peer
		conn := &testConn{Conn: client}
		conns <- conn
		return conn, nil
	}
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })
	return conns
}

func TestAgentClientRecoversFromSilentHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conns := serveHTTP2(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet:
				// A slow response should survive as long as the server answers PINGs.
				time.Sleep(50 * time.Second)
				fmt.Fprint(w, `{"jobs":[]}`)
			case strings.HasSuffix(r.URL.Path, "/job-acquisition-tokens"):
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{}`)
			default:
				fmt.Fprint(w, `{"key":"test","cluster_queue_key":"default"}`)
			}
		})

		ctx := t.Context()
		client, err := api.NewAgentClient(ctx, api.AgentClientOpts{Endpoint: "http://test", Token: "test", Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := client.GetScheduledJobs(ctx, "", 1); err != nil {
			t.Fatalf("slow poll: %v", err)
		}

		(<-conns).silent.Store(true)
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

		// Token requests need the same health check as polls.
		(<-conns).silent.Store(true)
		start = time.Now()
		if _, _, err := client.IssueJobAcquisitionTokens(ctx, []string{"job"}, 0); err == nil {
			t.Fatal("token request unexpectedly succeeded on a silent connection")
		}
		if elapsed := time.Since(start); elapsed != 45*time.Second {
			t.Fatalf("silent token request failed after %v, want 45s", elapsed)
		}
		if _, _, err := client.IssueJobAcquisitionTokens(ctx, []string{"job"}, 0); err != nil {
			t.Fatalf("token request on fresh connection: %v", err)
		}
	})
}

func TestAgentClientReplacesConnectionAfterTimeout(t *testing.T) {
	const jobID = "018d84b9-4608-4865-9b56-73cc38b02cf2"

	tests := []struct {
		name        string
		sendHeaders bool // send response headers before stalling
		call        func(context.Context, *api.AgentClient) error
	}{
		{
			name: "scheduled jobs",
			call: func(ctx context.Context, c *api.AgentClient) error {
				_, _, err := c.GetScheduledJobs(ctx, "", 1)
				return err
			},
		},
		{
			name: "job acquisition tokens",
			call: func(ctx context.Context, c *api.AgentClient) error {
				_, _, err := c.IssueJobAcquisitionTokens(ctx, []string{jobID}, 0)
				return err
			},
		},
		{
			name:        "scheduled jobs body",
			sendHeaders: true,
			call: func(ctx context.Context, c *api.AgentClient) error {
				_, _, err := c.GetScheduledJobs(ctx, "", 1)
				return err
			},
		},
		{
			name:        "job acquisition tokens body",
			sendHeaders: true,
			call: func(ctx context.Context, c *api.AgentClient) error {
				_, _, err := c.IssueJobAcquisitionTokens(ctx, []string{jobID}, 0)
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conns := serveHTTP2(t, func(w http.ResponseWriter, r *http.Request) {
					registering := strings.HasSuffix(r.URL.Path, "/register")
					if r.Context().Value(connNumber{}) == 1 && !registering {
						// The server still answers PINGs on this connection.
						if tc.sendHeaders {
							w.WriteHeader(http.StatusCreated)
							_ = http.NewResponseController(w).Flush()
						}
						<-r.Context().Done()
						return
					}
					if strings.HasSuffix(r.URL.Path, "/job-acquisition-tokens") {
						w.WriteHeader(http.StatusCreated)
					}
					fmt.Fprint(w, `{"key":"test","cluster_queue_key":"default"}`)
				})
				ctx := t.Context()
				client, err := api.NewAgentClient(ctx, api.AgentClientOpts{Endpoint: "http://test", Token: "test", Logger: slog.Default()})
				if err != nil {
					t.Fatalf("api.NewAgentClient() error = %v, want nil", err)
				}

				// Another request that is still in flight must not keep later
				// requests on the stuck connection.
				go func() {
					time.Sleep(30 * time.Second)
					_ = client.FailJob(ctx, jobID, "test")
				}()

				start := time.Now()
				if err := tc.call(ctx, client); err == nil {
					t.Error("first request error = nil, want timeout")
				}
				if got, want := time.Since(start), api.DefaultHTTPTimeout; got != want {
					t.Errorf("first request failed after %v, want %v", got, want)
				}
				if err := tc.call(ctx, client); err != nil {
					t.Errorf("second request error = %v, want nil", err)
				}

				// The stuck connection closes once its last request ends.
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if got, want := len(conns), 2; got != want {
					t.Errorf("connections opened = %d, want %d", got, want)
				}
				if !(<-conns).closed.Load() {
					t.Error("stuck connection is still open")
				}
			})
		})
	}
}

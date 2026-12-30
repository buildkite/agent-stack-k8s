package api

import (
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// reconnectTransport sends new requests over a new connection after a request
// times out. net/http cancels a timed-out HTTP/2 request but keeps its
// connection for reuse. Health checks only close a connection that stops
// answering PINGs, not one that answers them but never responds to requests.
//
// net/http keeps those connections on purpose, because replacing one after every
// canceled request creates too many: https://github.com/golang/go/issues/60818.
// Here, only a request that reaches its deadline replaces the connection.
type reconnectTransport struct {
	current atomic.Pointer[http.Transport]
}

func newReconnectTransport(t *http.Transport) *reconnectTransport {
	rt := &reconnectTransport{}
	rt.current.Store(t)
	return rt
}

func (rt *reconnectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t := rt.current.Load()
	resp, err := t.RoundTrip(req)
	if err != nil {
		rt.replaceAfterTimeout(req, t)
		return resp, err
	}
	// The request can also time out while the caller reads the body.
	resp.Body = &reconnectBody{ReadCloser: resp.Body, onError: func() { rt.replaceAfterTimeout(req, t) }}
	return resp, nil
}

// replaceAfterTimeout replaces t if the failed request req reached its deadline.
func (rt *reconnectTransport) replaceAfterTimeout(req *http.Request, t *http.Transport) {
	// Compare the deadline because the error for a timeout varies: http.Client
	// also cancels the request, which can win the race with the context.
	deadline, ok := req.Context().Deadline()
	if ok && !time.Now().Before(deadline) {
		// Only the first timeout on t replaces it. Other requests on t can
		// finish, then its connections close after IdleConnTimeout.
		rt.current.CompareAndSwap(t, t.Clone())
	}
}

type reconnectBody struct {
	io.ReadCloser
	onError func()
}

func (b *reconnectBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.onError()
	}
	return n, err
}

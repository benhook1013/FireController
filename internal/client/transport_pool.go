package client

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/benhook1013/FireController/internal/profile"
)

// TransportPool shares connections and their ephemeral session label. It
// retains no binding, credential or authenticated client. Its owner closes it when that owner's session ends.
type TransportPool struct {
	mu        sync.Mutex
	transport *http.Transport
	sessionID string
	closed    bool
}

func NewTransportPool() *TransportPool { return &TransportPool{} }

// NewWithTransportPool performs the same fresh credential validation and
// authenticated instance verification as New. Closing this client does not
// close the borrowed pool. A nil pool retains New's owned-transport behavior.
func NewWithTransportPool(ctx context.Context, binding profile.Binding, pool *TransportPool) (*Client, error) {
	return newClient(ctx, binding, pool)
}

func newTransport() *http.Transport {
	// Identity bootstrap can use ten seconds on the same reusable connection.
	// Every ordinary request retains its own five-second context/client limit.
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second, ExpectContinueTimeout: time.Second}
	transport.DialContext = (&net.Dialer{Timeout: bootstrapTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = bootstrapTimeout
	transport.TLSHandshakeTimeout = bootstrapTimeout
	transport.MaxConnsPerHost = 4
	transport.MaxIdleConns = 4
	transport.DisableCompression = true
	return transport
}

func (p *TransportPool) borrow() (*http.Transport, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, "", contextError(context.Canceled)
	}
	if p.transport == nil {
		p.transport = newTransport()
		p.sessionID = newSessionID()
		// The pool is shared by independent finite calls, including bounded
		// waits. Limit retained idle sockets, not concurrent request admission.
		p.transport.MaxConnsPerHost = 0
	}
	return p.transport, p.sessionID, nil
}

func (p *TransportPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.transport != nil {
		p.transport.CloseIdleConnections()
	}
}

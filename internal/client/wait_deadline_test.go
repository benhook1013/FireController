package client

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

// NewWaitDeadlineTestClient connects the production client and a real HTTP
// server over net.Pipe so reads can block while synctest advances the clock.
func NewWaitDeadlineTestClient(t *testing.T, binding profile.Binding, handler http.Handler) *Client {
	t.Helper()
	listener := &waitDeadlineListener{accepted: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; err != http.ErrServerClosed {
			t.Error(err)
		}
	})
	pool := NewTransportPool()
	t.Cleanup(pool.Close)
	transport, _, _, err := pool.borrow()
	if err != nil {
		t.Fatal(err)
	}
	transport.DialContext = listener.dial
	client, err := NewWithTransportPool(t.Context(), binding, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

type waitDeadlineListener struct {
	accepted chan net.Conn
	closed   chan struct{}
	close    sync.Once
}

func (l *waitDeadlineListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accepted:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *waitDeadlineListener) Close() error {
	l.close.Do(func() { close(l.closed) })
	return nil
}

func (l *waitDeadlineListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func (l *waitDeadlineListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.accepted <- server:
		return client, nil
	case <-l.closed:
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, net.ErrClosed
}

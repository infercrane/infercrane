package specswitch

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// memNetwork is an in-memory network for tests that run in a synctest bubble.
// Its connections are net.Pipe pairs, and a goroutine waiting on one is durably
// blocked, so the bubble's fake clock moves only when the clients, the switch
// and the engines all wait on it. A real socket is not durably blocking: on
// one, the host's scheduling would decide what the test measures.
type memNetwork struct {
	mu        sync.Mutex
	listeners map[string]*memListener
	next      int
}

func newMemNetwork() *memNetwork { return &memNetwork{listeners: map[string]*memListener{}} }

// serve starts an HTTP server for handler on a new address of the network.
// The address looks like a loopback one, as the switch's configuration
// requires, but no socket is opened. Close it like any httptest.Server.
func (n *memNetwork) serve(handler http.Handler) *httptest.Server {
	n.mu.Lock()
	n.next++
	listener := &memListener{network: n, address: memAddr(fmt.Sprintf("127.0.0.1:%d", 20000+n.next)), conns: make(chan net.Conn), done: make(chan struct{})}
	n.listeners[listener.address.String()] = listener
	n.mu.Unlock()
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	return server
}

func (n *memNetwork) dial(ctx context.Context, _, address string) (net.Conn, error) {
	n.mu.Lock()
	listener := n.listeners[address]
	n.mu.Unlock()
	if listener == nil {
		return nil, fmt.Errorf("dial %s: no listener", address)
	}
	client, server := net.Pipe()
	select {
	case listener.conns <- server:
		return client, nil
	case <-listener.done:
	case <-ctx.Done():
	}
	client.Close()
	server.Close()
	return nil, fmt.Errorf("dial %s: refused", address)
}

// client is an HTTP client on the network, with a connection kept per
// concurrent request.
func (n *memNetwork) client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: n.transport()}
}

func (n *memNetwork) transport() *http.Transport {
	return &http.Transport{DialContext: n.dial, MaxIdleConns: MaxRoom, MaxIdleConnsPerHost: MaxRoom}
}

type memAddr string

func (memAddr) Network() string  { return "mem" }
func (a memAddr) String() string { return string(a) }

type memListener struct {
	network *memNetwork
	address memAddr
	conns   chan net.Conn
	done    chan struct{}
	once    sync.Once
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		l.network.mu.Lock()
		delete(l.network.listeners, l.address.String())
		l.network.mu.Unlock()
	})
	return nil
}

func (l *memListener) Addr() net.Addr { return l.address }

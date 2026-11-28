package testing

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// tcpRelay is a TCP relay the harness puts between one instance and a server
// the run shares between its instances: the k8senv API server of
// Kubernetes-mode instances, and the Postgres server of instances with
// pre_configuration.postgres. muster is configured with the relay's address
// (its kubeconfig, its MUSTER_POSTGRES_DSN); the relay dials the server.
// Closing it is the only way to take the server away from one instance while
// the others keep theirs -- a shared server cannot pause for one instance --
// and it is what test_set_apiserver_reachable,
// pre_configuration.apiserver.reachable_after and test_set_postgres_reachable
// operate.
//
// The relay is byte-for-byte, so TLS runs end to end between muster and the
// server; the API server's serving certificate covers 127.0.0.1, which is
// what the kubeconfig points at.
type tcpRelay struct {
	listenAddr string
	targetAddr string

	mu       sync.Mutex
	listener net.Listener
	// reserved is the allocator's probe listener the first open serves on,
	// nil when the server is reachable only after a delay. Taking it over
	// instead of closing it and binding the port again closes the gap in
	// which the port was lost: a socket closed while the harness forks a
	// child lives on in the child until its exec, and a bind in that window
	// fails with "address already in use".
	reserved net.Listener
	conns    map[net.Conn]struct{}
	// generation counts opens; an accept loop that outlives its listener
	// (closed under it) must not touch the connections of the next open.
	generation int
	wg         sync.WaitGroup
}

// newTCPRelay returns a closed relay for listenAddr; reserved, when not
// nil, is a listener already bound to listenAddr that the first open serves
// on, and the relay owns it from then on.
func newTCPRelay(listenAddr, targetAddr string, reserved net.Listener) *tcpRelay {
	return &tcpRelay{
		listenAddr: listenAddr,
		targetAddr: targetAddr,
		reserved:   reserved,
		conns:      make(map[net.Conn]struct{}),
	}
}

// addr is the address muster is configured with.
func (p *tcpRelay) addr() string {
	return p.listenAddr
}

// reachable reports whether the relay accepts connections right now.
func (p *tcpRelay) reachable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listener != nil
}

// open starts accepting connections and relaying them to the server: on
// the reserved listener the first time, on a fresh bind of listenAddr after a
// close. Opening an open relay is a no-op.
func (p *tcpRelay) open() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener != nil {
		return nil
	}
	listener := p.reserved
	p.reserved = nil
	if listener == nil {
		var err error
		if listener, err = net.Listen("tcp", p.listenAddr); err != nil {
			return fmt.Errorf("failed to listen on %s: %w", p.listenAddr, err)
		}
	}
	p.listener = listener
	p.generation++
	p.wg.Add(1)
	go p.accept(listener, p.generation)
	return nil
}

// close stops accepting and severs every relayed connection: to muster the
// server is gone -- an API server's watches end, a database connection
// breaks -- and its next connect is refused. A reserved listener not served
// yet is released. Closing a closed relay is a no-op.
func (p *tcpRelay) close() {
	p.mu.Lock()
	listener := p.listener
	p.listener = nil
	if p.reserved != nil {
		_ = p.reserved.Close()
		p.reserved = nil
	}
	conns := p.conns
	p.conns = make(map[net.Conn]struct{})
	p.mu.Unlock()

	if listener != nil {
		_ = listener.Close()
	}
	for conn := range conns {
		_ = conn.Close()
	}
}

// shutdown closes the relay and waits for its accept loop to return, so a
// destroyed instance leaves no goroutine behind.
func (p *tcpRelay) shutdown() {
	p.close()
	p.wg.Wait()
}

func (p *tcpRelay) accept(listener net.Listener, generation int) {
	defer p.wg.Done()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		if !p.track(conn, generation) {
			_ = conn.Close()
			return
		}
		go p.relay(conn, generation)
	}
}

// track records an accepted connection under the current generation; it
// reports false when the relay was closed (or reopened) meanwhile.
func (p *tcpRelay) track(conn net.Conn, generation int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener == nil || p.generation != generation {
		return false
	}
	p.conns[conn] = struct{}{}
	return true
}

func (p *tcpRelay) untrack(conn net.Conn, generation int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.generation == generation {
		delete(p.conns, conn)
	}
}

// relay copies bytes both ways between an accepted connection and the
// server until either side closes; a close of the relay closes both.
func (p *tcpRelay) relay(client net.Conn, generation int) {
	defer p.untrack(client, generation)
	defer func() { _ = client.Close() }()

	upstream, err := net.DialTimeout("tcp", p.targetAddr, 5*time.Second)
	if err != nil {
		return
	}
	if !p.track(upstream, generation) {
		_ = upstream.Close()
		return
	}
	defer p.untrack(upstream, generation)
	defer func() { _ = upstream.Close() }()

	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tcp, ok := dst.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(upstream, client)
	go pipe(client, upstream)
	<-done
	<-done
}

// openAfter opens the relay once delay has passed, unless ctx ends first --
// the server that is reachable only some time after muster serve started.
func (p *tcpRelay) openAfter(ctx context.Context, delay time.Duration, onOpen func(error)) {
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		onOpen(p.open())
	}()
}

// newInstanceRelay returns a closed relay to target for the instance on a
// port from the harness's allocator; what names the relay in errors. Without
// a delay the relay's first open serves on the allocator's probe listener
// itself; with one the probe is released at once, so until the relay opens
// a connect is refused rather than accepted and left unanswered.
func (m *musterInstanceManager) newInstanceRelay(instanceID, what, target string, delay time.Duration, logger TestLogger) (*tcpRelay, int, error) {
	port, err := m.findAvailablePort(instanceID, logger)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to find available port for the %s: %w", what, err)
	}
	var reserved net.Listener
	if delay <= 0 {
		reserved = m.takeReservedListener(port)
	} else {
		m.closeReservedListener(port)
	}
	return newTCPRelay(fmt.Sprintf("127.0.0.1:%d", port), target, reserved), port, nil
}

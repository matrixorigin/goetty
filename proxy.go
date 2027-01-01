package goetty

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// Proxy simple reverse proxy
type Proxy interface {
	// Start start the proxy
	Start() error
	// Stop cancels upstream I/O and waits for the proxy sessions to exit.
	Stop() error
	// AddUpStream add upstream
	AddUpStream(address string, connectTimeout time.Duration)
}

// NewProxy returns a simple tcp proxy
func NewProxy(address string, logger *zap.Logger) Proxy {
	p := &proxy{
		address: address,
		logger:  adjustLogger(logger),
	}
	p.mu.active = make(map[net.Conn]struct{})
	return p
}

type proxy struct {
	logger    *zap.Logger
	address   string
	lifecycle sync.Mutex
	server    NetApplication
	mu        struct {
		sync.Mutex
		seq       uint64
		upstreams []*upstream
		active    map[net.Conn]struct{}
	}
}

func (p *proxy) Start() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	if p.server != nil {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	handle := func(client IOSession) error {
		err := p.handleSession(ctx, client)
		if ctx.Err() != nil {
			return nil // Shutdown interrupts both dialing and active copies.
		}
		return err
	}
	stop := func() {
		cancel()
		p.interruptUpstreams()
	}
	server, err := NewApplication(p.address, nil,
		WithAppLogger(p.logger),
		WithAppHandleSessionFunc(handle),
		func(s *server) { s.options.onStop = stop },
	)
	if err != nil {
		cancel()
		return err
	}
	if err := server.Start(); err != nil {
		cancel()
		_ = server.StopAndWait()
		return err
	}
	p.server = server
	return nil
}

func (p *proxy) Stop() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	if p.server == nil {
		return nil
	}
	err := p.server.StopAndWait()
	p.server = nil
	return err
}

// Closing the client alone cannot wake a read from a silent upstream
// after the client has already sent EOF.
func (p *proxy) interruptUpstreams() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for conn := range p.mu.active {
		_ = conn.SetDeadline(now)
	}
}

func (p *proxy) AddUpStream(address string, connectTimeout time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mu.upstreams = append(p.mu.upstreams, &upstream{
		address:        address,
		connectTimeout: connectTimeout,
	})
}

func (p *proxy) getUpStream() *upstream {
	p.mu.Lock()
	defer p.mu.Unlock()

	n := uint64(len(p.mu.upstreams))
	if n == 0 {
		return nil
	}
	up := p.mu.upstreams[p.mu.seq%n]
	p.mu.seq++
	return up
}

func (p *proxy) handleSession(ctx context.Context, client IOSession) error {
	up := p.getUpStream()
	if up == nil {
		return errors.New("no upstream")
	}
	network, address, err := parseAdddress(up.address)
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: up.connectTimeout}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return err
	}
	defer conn.Close()

	// A successful dial may race with shutdown. Either Stop sees this
	// connection or we see the cancellation before starting either copy.
	p.mu.Lock()
	if ctx.Err() != nil {
		p.mu.Unlock()
		return nil
	}
	p.mu.active[conn] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.mu.active, conn)
		p.mu.Unlock()
	}()

	return relay(client.RawConn(), conn)
}

func relay(srcConn, dstConn net.Conn) error {
	// Forward EOF without cutting off a final response in the other direction.
	// On failure interrupt both reads and writes, leaving Close to each connection owner.
	var firstErr error
	var once sync.Once
	forward := func(dst, src net.Conn) {
		err := copyAndCloseWrite(dst, src)
		if err == nil {
			return
		}
		once.Do(func() {
			firstErr = err
			now := time.Now()
			_ = src.SetDeadline(now)
			_ = dst.SetDeadline(now)
		})
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		forward(srcConn, dstConn)
	}()
	forward(dstConn, srcConn)
	wg.Wait()
	return firstErr
}

func copyAndCloseWrite(dst, src net.Conn) error {
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	w, ok := dst.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("proxy connection does not support CloseWrite")
	}
	// The peer may have closed before we could forward EOF. Let the
	// reverse copy drain any remaining data in that case.
	err := w.CloseWrite()
	if errors.Is(err, syscall.ENOTCONN) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

type upstream struct {
	address        string
	connectTimeout time.Duration
}

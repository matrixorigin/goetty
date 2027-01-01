package goetty

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Proxy simple reverse proxy
type Proxy interface {
	// Start start the proxy
	Start() error
	// Stop stop the proxy
	Stop() error
	// AddUpStream add upstream
	AddUpStream(address string, connectTimeout time.Duration)
}

// NewProxy returns a simple tcp proxy
func NewProxy(address string, logger *zap.Logger) Proxy {
	return &proxy{
		address: address,
		logger:  adjustLogger(logger),
	}
}

type proxy struct {
	logger  *zap.Logger
	address string
	server  NetApplication
	mu      struct {
		sync.Mutex
		seq       uint64
		upstreams []*upstream
	}
}

func (p *proxy) Start() error {
	server, err := NewApplication(p.address, nil, WithAppHandleSessionFunc(p.handleSession))
	if err != nil {
		return err
	}
	p.server = server
	return p.server.Start()
}

func (p *proxy) Stop() error {
	return p.server.Stop()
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

func (p *proxy) handleSession(conn IOSession) error {
	upstream := p.getUpStream()
	if upstream == nil {
		return errors.New("no upstream")
	}
	upstreamConn := NewIOSession()
	err := upstreamConn.Connect(upstream.address, upstream.connectTimeout)
	if err != nil {
		return err
	}

	defer func() {
		if err := upstreamConn.Close(); err != nil {
			p.logger.Error("close upstream failed",
				zap.String("upstream", upstream.address),
				zap.Error(err))
		}
	}()

	srcConn := conn.RawConn()
	dstConn := upstreamConn.RawConn()

	// Forward EOF without cutting off a final response in the other direction.
	// On failure interrupt both reads and writes, leaving Close to the sessions.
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
	return w.CloseWrite()
}

type upstream struct {
	address        string
	connectTimeout time.Duration
}

package goetty

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// AppOption application option
type AppOption func(*server)

// WithAppHandleSessionFunc set the app handle session funcpl
func WithAppHandleSessionFunc(value func(IOSession) error) AppOption {
	return func(s *server) {
		s.options.handleSessionFunc = value
	}
}

// WithAppLogger set logger for application
func WithAppLogger(logger *zap.Logger) AppOption {
	return func(s *server) {
		s.logger = logger
	}
}

// WithAppSessionBucketSize set the number of maps to store session
func WithAppSessionBucketSize(value uint64) AppOption {
	return func(s *server) {
		s.options.sessionBucketSize = value
	}
}

// WithAppSessionBucketSize set the app session aware
func WithAppSessionAware(value IOSessionAware) AppOption {
	return func(s *server) {
		s.options.aware = value
	}
}

// WithAppSessionOptions set options to create new connection
func WithAppSessionOptions(options ...Option) AppOption {
	return func(s *server) {
		s.options.sessionOpts = options
	}
}

// WithAppTLS set tls config for application
func WithAppTLS(tlsCfg *tls.Config) AppOption {
	return func(s *server) {
		for idx, listener := range s.listeners {
			s.listeners[idx] = tls.NewListener(listener, tlsCfg)
		}
	}
}

// WithReadTimeout set read timeout for
func WithReadTimeout(timeout time.Duration) AppOption {
	return func(s *server) {
		if timeout < 0 {
			timeout = 0
		}
		s.options.readTimeout.Timeout = timeout
	}
}

// WithAppTLSFromKeys set tls config from cert and key files for application
func WithAppTLSFromCertAndKey(
	certFile string,
	keyFile string,
	caFile string,
	insecureSkipVerify bool) AppOption {
	return func(s *server) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			panic(err)
		}
		var caPool *x509.CertPool
		if caFile != "" {
			certBytes, err := os.ReadFile(caFile)
			if err != nil {
				panic(err)
			}
			caPool = x509.NewCertPool()
			ok := caPool.AppendCertsFromPEM(certBytes)
			if !ok {
				panic("failed to parse root certificate")
			}
		}

		for idx, listener := range s.listeners {
			s.listeners[idx] = tls.NewListener(listener, &tls.Config{
				Certificates:       []tls.Certificate{cert},
				InsecureSkipVerify: insecureSkipVerify,
				ClientAuth:         tls.RequireAndVerifyClientCert,
				ClientCAs:          caPool,
			})
		}
	}
}

// NetApplication is a network based application
type NetApplication interface {
	// Start start the transport server
	Start() error
	// Stop stops accepting connections and disconnects all admitted sessions.
	// It is safe to call Stop from a session handler. Stop does not wait for
	// session handlers to return; use StopAndWait from an external owner when
	// handler completion is required.
	Stop() error
	// StopAndWait stops the transport server and waits for every admitted
	// session handler to finish its final session cleanup. StopAndWait must not
	// be called synchronously from a session handler or IOSessionAware callback,
	// because application-owned callbacks cannot wait for their own completion.
	StopAndWait() error
	// GetSession get session
	GetSession(uint64) (IOSession, error)
}

type sessionMap struct {
	sync.RWMutex
	sessions map[uint64]IOSession
}

type server struct {
	logger     *zap.Logger
	listeners  []net.Listener
	acceptWG   sync.WaitGroup
	handlerWG  sync.WaitGroup
	sessions   map[uint64]*sessionMap
	handleFunc func(IOSession, any, uint64) error

	mu struct {
		sync.RWMutex
		running      bool
		stopDone     chan struct{}
		handlersDone chan struct{}
		stopErr      error
	}

	atomic struct {
		id uint64
	}

	options struct {
		sessionOpts       []Option
		sessionBucketSize uint64
		aware             IOSessionAware
		handleSessionFunc func(IOSession) error
		onStop            func()
		// doConnection waits the message from client until readTimeout expires.
		readTimeout ReadOptions
	}
}

// NewApplicationWithListener returns a net application with listener
func NewApplicationWithListeners(listeners []net.Listener, handleFunc func(IOSession, any, uint64) error, opts ...AppOption) (NetApplication, error) {
	s := &server{
		listeners:  listeners,
		handleFunc: handleFunc,
	}

	for _, opt := range opts {
		opt(s)
	}

	s.adjust()

	addresses := "["
	for idx, listener := range s.listeners {
		addresses += listener.Addr().String()
		if idx != len(s.listeners)-1 {
			addresses += ","
		}
	}
	addresses += "]"
	s.logger = s.logger.With(zap.String("listen-addresses", addresses))
	s.sessions = make(map[uint64]*sessionMap, s.options.sessionBucketSize)
	for i := uint64(0); i < s.options.sessionBucketSize; i++ {
		s.sessions[i] = &sessionMap{
			sessions: make(map[uint64]IOSession),
		}
	}
	return s, nil
}

// NewApplication returns a application
func NewApplication(address string, handleFunc func(IOSession, any, uint64) error, opts ...AppOption) (NetApplication, error) {
	network, address, err := parseAdddress(address)
	if err != nil {
		return nil, err
	}

	listenConfig := &net.ListenConfig{
		Control: listenControl,
	}

	listener, err := listenConfig.Listen(context.TODO(), network, address)
	if err != nil {
		return nil, err
	}

	return NewApplicationWithListeners([]net.Listener{listener}, handleFunc, opts...)
}

// NewApplicationWithListenAddress create a net application with listen multi addresses
func NewApplicationWithListenAddress(addresses []string, handleFunc func(IOSession, any, uint64) error, opts ...AppOption) (NetApplication, error) {
	listeners := make([]net.Listener, 0, len(addresses))
	for _, address := range addresses {
		network, address, err := parseAdddress(address)
		if err != nil {
			return nil, err
		}

		listenConfig := &net.ListenConfig{
			Control: listenControl,
		}

		listener, err := listenConfig.Listen(context.TODO(), network, address)
		if err != nil {
			return nil, err
		}
		listeners = append(listeners, listener)
	}

	return NewApplicationWithListeners(listeners, handleFunc, opts...)
}

func (s *server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mu.running {
		return nil
	}
	if s.mu.stopDone != nil {
		return errors.New("application cannot be restarted after Stop")
	}

	s.mu.running = true
	s.doStart()
	s.logger.Debug("application started")
	return nil
}

func (s *server) Stop() error {
	s.mu.Lock()
	if !s.mu.running {
		done := s.mu.stopDone
		s.mu.Unlock()
		if done == nil {
			return nil
		}
		<-done
		return s.stopError()
	}
	s.mu.running = false
	s.mu.stopDone = make(chan struct{})
	s.mu.handlersDone = make(chan struct{})
	s.mu.Unlock()

	// A custom session handler may also be blocked on non-client I/O.
	if s.options.onStop != nil {
		s.options.onStop()
	}

	var errors []error
	for _, listener := range s.listeners {
		if err := listener.Close(); err != nil {
			errors = append(errors, err)
		}
	}
	s.logger.Debug("application listener closed")
	s.acceptWG.Wait()

	// No new handler can be admitted after the accept loops stop. Remove and
	// disconnect every current session to release handlers blocked in Read.
	// Final Close remains owned by the handler goroutine.
	for _, m := range s.sessions {
		m.Lock()
		current := make([]IOSession, 0, len(m.sessions))
		for id, rs := range m.sessions {
			current = append(current, rs)
			delete(m.sessions, id)
		}
		m.Unlock()
		for _, rs := range current {
			if err := rs.Disconnect(); err != nil {
				s.logger.Error("session closed failed",
					zap.Error(err))
			}
		}
	}

	go func() {
		s.handlerWG.Wait()
		close(s.mu.handlersDone)
		s.logger.Debug("application handlers stopped")
	}()

	var stopErr error
	if len(errors) > 0 {
		stopErr = errors[0]
	}
	s.mu.Lock()
	s.mu.stopErr = stopErr
	close(s.mu.stopDone)
	s.mu.Unlock()
	s.logger.Debug("application stopped")
	return stopErr
}

func (s *server) StopAndWait() error {
	err := s.Stop()
	s.mu.RLock()
	done := s.mu.handlersDone
	s.mu.RUnlock()
	if done != nil {
		<-done
	}
	return err
}

func (s *server) stopError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mu.stopErr
}

func (s *server) GetSession(id uint64) (IOSession, error) {
	if !s.isStarted() {
		return nil, errors.New("server is not started")
	}

	m := s.sessions[id%s.options.sessionBucketSize]
	m.RLock()
	session := m.sessions[id]
	m.RUnlock()
	return session, nil
}

func (s *server) adjust() {
	s.logger = adjustLogger(s.logger)
	s.options.sessionOpts = append(s.options.sessionOpts, WithSessionLogger(s.logger))
	if s.options.sessionBucketSize == 0 {
		s.options.sessionBucketSize = defaultSessionBucketSize
	}
}

func (s *server) doStart() {
	s.logger.Debug("application accept loop started")
	defer func() {
		s.logger.Debug("application accept loop stopped")
	}()

	listenFunc := func(listener net.Listener) {
		defer s.acceptWG.Done()

		var tempDelay time.Duration
		for {
			conn, err := listener.Accept()
			if err != nil {
				if !s.isStarted() {
					return
				}

				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					if tempDelay == 0 {
						tempDelay = 5 * time.Millisecond
					} else {
						tempDelay *= 2
					}
					if max := 1 * time.Second; tempDelay > max {
						tempDelay = max
					}
					time.Sleep(tempDelay)
					continue
				}
				return
			}
			tempDelay = 0

			var options []Option
			options = append(options,
				WithSessionConn(s.nextID(), conn),
				WithSessionAware(s.options.aware))
			options = append(options, s.options.sessionOpts...)
			rs := NewIOSession(options...)
			if !s.addSession(rs) {
				if err := rs.Close(); err != nil {
					s.logger.Error("close session failed", zap.Error(err))
				}
				return
			}

			handle := s.options.handleSessionFunc
			if handle == nil {
				handle = s.doConnection
			}
			go s.handleSession(rs, handle)
		}
	}

	for _, listener := range s.listeners {
		s.acceptWG.Add(1)
		go listenFunc(listener)
	}
}

func (s *server) handleSession(rs IOSession, handle func(IOSession) error) {
	defer s.handlerWG.Done()
	defer func() {
		s.deleteSession(rs)
		if err := rs.Close(); err != nil {
			s.logger.Error("close session failed", zap.Error(err))
		}
	}()
	if err := handle(rs); err != nil {
		s.logger.Error("handle session failed", zap.Error(err))
	}
}

func (s *server) doConnection(rs IOSession) error {
	logger := s.logger.With(zap.Uint64("session-id", rs.ID()),
		zap.String("addr", rs.RemoteAddress()))

	logger.Debug("session connected")

	received := uint64(0)
	for {
		msg, err := rs.Read(s.options.readTimeout)
		if err != nil {
			if err == io.EOF {
				return nil
			}

			logger.Info("session read failed",
				zap.Error(err))
			return err
		}

		received++
		if ce := logger.Check(zap.DebugLevel, "session read message"); ce != nil {
			ce.Write(zap.Uint64("seqence", received))
		}

		err = s.handleFunc(rs, msg, received)
		if err != nil {
			logger.Error("session handle failed, close this session",
				zap.Error(err))
			return err
		}
	}
}

func (s *server) addSession(session IOSession) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.mu.running {
		return false
	}

	m := s.sessions[session.ID()%s.options.sessionBucketSize]
	m.Lock()
	m.sessions[session.ID()] = session
	m.Unlock()
	s.handlerWG.Add(1)
	return true
}

func (s *server) deleteSession(session IOSession) {
	m := s.sessions[session.ID()%s.options.sessionBucketSize]
	m.Lock()
	delete(m.sessions, session.ID())
	m.Unlock()
}

func (s *server) nextID() uint64 {
	return atomic.AddUint64(&s.atomic.id, 1)
}

func (s *server) isStarted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.mu.running
}

func parseAdddress(address string) (string, string, error) {
	if !strings.Contains(address, "//") {
		return "tcp4", address, nil
	}

	u, err := url.Parse(address)
	if err != nil {
		return "", "", err
	}

	if strings.ToUpper(u.Scheme) == "UNIX" {
		return u.Scheme, u.Path, nil
	}

	return u.Scheme, u.Host, nil
}

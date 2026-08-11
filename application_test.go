package goetty

import (
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/fagongzi/goetty/v2/codec"
	"github.com/fagongzi/goetty/v2/codec/simple"
	"github.com/lni/goutils/leaktest"
	"github.com/stretchr/testify/assert"
)

var (
	testAddr            = "127.0.0.1:12345"
	testUnixSocket      = "unix:///tmp/goetty.sock"
	testListenAddresses = []string{testAddr, testUnixSocket}
	testAddresses       = map[string]string{
		"tcp":  testAddr,
		"unix": testUnixSocket,
	}
)

func TestStart(t *testing.T) {
	defer leaktest.AfterTest(t)()

	for name := range testAddresses {
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t, testListenAddresses, nil)
			defer app.Stop()

			assert.NoError(t, app.Start())
			assert.NoError(t, app.Start())
		})
	}
}

func TestStop(t *testing.T) {
	defer leaktest.AfterTest(t)()

	for name, address := range testAddresses {
		addr := address
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t, testListenAddresses, func(i IOSession, a any, u uint64) error {
				return i.Write(a, WriteOptions{Flush: true})
			}).(*server)
			assert.NoError(t, app.Start())

			n := 10
			wg := &sync.WaitGroup{}
			for i := 0; i < n; i++ {
				session := newTestIOSession(t)
				err := session.Connect(addr, time.Second)
				assert.NoError(t, err)
				wg.Add(1)
				go func(conn IOSession) {
					for {
						_, err := conn.Read(ReadOptions{})
						if err != nil {
							wg.Done()
							return
						}
					}
				}(session)
			}

			assert.NoError(t, app.Stop())
			wg.Wait()
			c := 0
			for _, m := range app.sessions {
				m.Lock()
				c += len(m.sessions)
				m.Unlock()
			}
			assert.Equal(t, 0, c)
		})
	}
}

func TestStopWaitsForAdmittedHandlerBeforeItStarts(t *testing.T) {
	defer leaktest.AfterTest(t)()

	app, err := NewApplicationWithListeners(nil, nil)
	assert.NoError(t, err)
	s := app.(*server)
	assert.NoError(t, s.Start())

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	rs := NewIOSession(
		WithSessionConn(s.nextID(), serverConn),
		WithSessionCodec(simple.NewStringCodec()))
	assert.True(t, s.addSession(rs))

	stopped := make(chan error, 1)
	go func() {
		stopped <- s.Stop()
	}()
	assert.Eventually(t, func() bool { return !s.isStarted() }, time.Second, time.Millisecond)
	select {
	case err := <-stopped:
		assert.Failf(t, "Stop returned before the admitted handler started", "error: %v", err)
	default:
	}

	go s.handleSession(rs, func(IOSession) error { return nil })
	assert.NoError(t, <-stopped)
}

func TestStopClosesIdleAcceptedSession(t *testing.T) {
	defer leaktest.AfterTest(t)()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	assert.NoError(t, err)
	aware := &recordingSessionAware{
		created: make(chan uint64, 2),
		closed:  make(chan uint64, 2),
	}
	app, err := NewApplicationWithListeners(
		[]net.Listener{listener},
		nil,
		WithAppSessionAware(aware),
		WithAppSessionOptions(WithSessionCodec(simple.NewStringCodec())))
	assert.NoError(t, err)
	assert.NoError(t, app.Start())

	conn, err := net.Dial("tcp4", listener.Addr().String())
	assert.NoError(t, err)
	defer conn.Close()
	createdID := <-aware.created

	assert.NoError(t, app.Stop())
	assert.Equal(t, createdID, <-aware.closed)
	select {
	case id := <-aware.closed:
		assert.Failf(t, "session closed more than once", "session ID: %d", id)
	default:
	}
}

func TestStopContinuesCleanupAfterListenerCloseError(t *testing.T) {
	defer leaktest.AfterTest(t)()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	assert.NoError(t, err)
	closeErr := errors.New("close listener failed")
	errorListener := &closeErrorListener{Listener: listener, err: closeErr}
	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	aware := &recordingSessionAware{
		created: make(chan uint64, 1),
		closed:  make(chan uint64, 1),
	}
	app, err := NewApplicationWithListeners(
		[]net.Listener{errorListener},
		nil,
		WithAppSessionAware(aware),
		WithAppHandleSessionFunc(func(IOSession) error {
			close(handlerStarted)
			<-releaseHandler
			return nil
		}),
		WithAppSessionOptions(WithSessionCodec(simple.NewStringCodec())))
	assert.NoError(t, err)
	assert.NoError(t, app.Start())

	conn, err := net.Dial("tcp4", listener.Addr().String())
	assert.NoError(t, err)
	defer conn.Close()
	createdID := <-aware.created
	<-handlerStarted

	stopped := make(chan error, 1)
	go func() {
		stopped <- app.Stop()
	}()
	readDone := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		readDone <- err
	}()
	assert.Error(t, <-readDone)
	select {
	case err := <-stopped:
		assert.Failf(t, "Stop returned before the handler finished", "error: %v", err)
	default:
	}

	close(releaseHandler)
	assert.ErrorIs(t, <-stopped, closeErr)
	assert.Equal(t, createdID, <-aware.closed)
}

type recordingSessionAware struct {
	created chan uint64
	closed  chan uint64
}

func (a *recordingSessionAware) Created(rs IOSession) {
	a.created <- rs.ID()
}

func (a *recordingSessionAware) Closed(rs IOSession) {
	a.closed <- rs.ID()
}

type closeErrorListener struct {
	net.Listener
	err error
}

func (l *closeErrorListener) Close() error {
	_ = l.Listener.Close()
	return l.err
}

func TestStartWithTLS(t *testing.T) {
	defer leaktest.AfterTest(t)()

	for name := range testAddresses {
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t, testListenAddresses, func(i IOSession, a any, u uint64) error {
				return i.Write(a, WriteOptions{Flush: true})
			}, WithAppTLSFromCertAndKey(
				"./etc/server-cert.pem",
				"./etc/server-key.pem",
				"./etc/ca.pem",
				true))
			assert.NoError(t, app.Start())
			defer func() {
				assert.NoError(t, app.Stop())
			}()
		})
	}
}

func newTestApp(t assert.TestingT,
	addresses []string,
	handleFunc func(IOSession, any, uint64) error,
	opts ...AppOption) NetApplication {
	return newTestAppWithCodec(t, addresses, handleFunc, simple.NewStringCodec(), opts...)
}

func newTestAppWithCodec(t assert.TestingT,
	addresses []string,
	handleFunc func(IOSession, any, uint64) error,
	codec codec.Codec,
	opts ...AppOption) NetApplication {
	if handleFunc == nil {
		handleFunc = func(i1 IOSession, i2 any, u uint64) error {
			return nil
		}
	}
	assert.NoError(t, os.RemoveAll(testUnixSocket[7:]))
	opts = append(opts, WithAppSessionOptions(WithSessionCodec(codec)))
	app, err := NewApplicationWithListenAddress(addresses, handleFunc, opts...)
	assert.NoError(t, err)
	return app
}

func newTestIOSession(t *testing.T, opts ...Option) IOSession {
	opts = append([]Option{WithSessionCodec(simple.NewStringCodec())}, opts...)
	return NewIOSession(opts...)
}

func TestParseAddress(t *testing.T) {
	network, address, err := parseAdddress(testAddr)
	assert.NoError(t, err)
	assert.Equal(t, "tcp4", network)
	assert.Equal(t, testAddr, address)

	network, address, err = parseAdddress(testUnixSocket)
	assert.NoError(t, err)
	assert.Equal(t, "unix", network)
	assert.Equal(t, "/tmp/goetty.sock", address)
}

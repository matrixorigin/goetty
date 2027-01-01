package goetty

import (
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	proxyAddress     = "unix:///tmp/proxy.sock"
	upstream1Address = "unix:///tmp/upstream-1.sock"
	upstream2Address = "unix:///tmp/upstream-2.sock"
)

func TestProxy(t *testing.T) {
	assert.NoError(t, os.RemoveAll(proxyAddress[7:]))
	proxy := NewProxy(proxyAddress, nil)
	assert.NoError(t, proxy.Start())
	defer func() {
		assert.NoError(t, proxy.Stop())
	}()

	upstream1 := newTestApp(t, []string{upstream1Address}, func(i IOSession, a any, u uint64) error {
		return i.Write("upstream1", WriteOptions{Flush: true})
	})
	assert.NoError(t, upstream1.Start())
	defer func() {
		assert.NoError(t, upstream1.Stop())
	}()

	upstream2 := newTestApp(t, []string{upstream2Address}, func(i IOSession, a any, u uint64) error {
		return i.Write("upstream2", WriteOptions{Flush: true})
	})
	assert.NoError(t, upstream2.Start())
	defer func() {
		assert.NoError(t, upstream2.Stop())
	}()

	proxy.AddUpStream(upstream1Address, time.Second)
	proxy.AddUpStream(upstream2Address, time.Second)

	c1 := newTestIOSession(t)
	defer func() {
		assert.NoError(t, c1.Close())
	}()

	assert.NoError(t, c1.Connect(proxyAddress, time.Second))
	assert.NoError(t, c1.Write("test", WriteOptions{Flush: true}))
	v, err := c1.Read(ReadOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "upstream1", v)

	c2 := newTestIOSession(t)
	defer func() {
		assert.NoError(t, c2.Close())
	}()
	assert.NoError(t, c2.Connect(proxyAddress, time.Second))
	assert.NoError(t, c2.Write("test", WriteOptions{Flush: true}))
	v, err = c2.Read(ReadOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "upstream2", v)
}

func proxyTCPPair(t *testing.T) (*proxy, *net.TCPConn, *net.TCPConn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()

	p := NewProxy("127.0.0.1:0", nil).(*proxy)
	p.AddUpStream(listener.Addr().String(), time.Second)
	require.NoError(t, p.Start())
	t.Cleanup(func() { assert.NoError(t, p.Stop()) })

	deadline := time.Now().Add(3 * time.Second)
	addr := p.server.(*server).listeners[0].Addr()
	c, err := net.DialTimeout("tcp4", addr.String(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	require.NoError(t, listener.SetDeadline(deadline))
	upstream, err := listener.AcceptTCP()
	require.NoError(t, err)
	t.Cleanup(func() { upstream.Close() })
	require.NoError(t, c.SetDeadline(deadline))
	require.NoError(t, upstream.SetDeadline(deadline))
	return p, c.(*net.TCPConn), upstream
}

func TestProxyHalfClose(t *testing.T) {
	for _, first := range []string{"client", "upstream"} {
		t.Run(first, func(t *testing.T) {
			_, sender, receiver := proxyTCPPair(t)
			if first == "upstream" {
				sender, receiver = receiver, sender
			}
			_, err := sender.Write([]byte("request"))
			require.NoError(t, err)
			require.NoError(t, sender.CloseWrite())
			request, err := io.ReadAll(receiver)
			require.NoError(t, err)
			require.Equal(t, "request", string(request))

			// A peer can wait for EOF before sending its final response.
			_, err = receiver.Write([]byte("response"))
			require.NoError(t, err)
			require.NoError(t, receiver.CloseWrite())
			response, err := io.ReadAll(sender)
			require.NoError(t, err)
			require.Equal(t, "response", string(response))
		})
	}
}

func TestProxyClientReset(t *testing.T) {
	_, client, upstream := proxyTCPPair(t)
	require.NoError(t, client.SetLinger(0))
	require.NoError(t, client.Close())
	_, err := upstream.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestProxyStopAfterHalfClose(t *testing.T) {
	p, client, upstream := proxyTCPPair(t)
	require.NoError(t, client.CloseWrite())
	_, err := io.ReadAll(upstream)
	require.NoError(t, err)

	// Leave the upstream open and silent. Stop must join the reverse copy
	// even though the client-to-upstream copy has already returned.
	server := p.server.(*server)
	done := make(chan error, 1)
	go func() { done <- p.Stop() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("proxy stop blocked on a silent upstream")
	}
	select {
	case <-server.mu.handlersDone:
	default:
		t.Fatal("proxy stop returned before the session handler exited")
	}
}

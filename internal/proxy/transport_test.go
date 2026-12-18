package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTransportReplacesConnectionAfterMaxAge(t *testing.T) {
	t.Parallel()

	var created atomic.Int32

	now := time.Unix(1000, 0)
	transport := newTransport(ConnectionLimits{MaxAge: 5 * time.Minute}, func() *http.Transport {
		created.Add(1)

		return &http.Transport{}
	})
	transport.now = func() time.Time { return now }

	first := transport.transport()
	now = now.Add(4 * time.Minute)

	require.Same(t, first, transport.transport(), "a connection younger than the max age is reused")

	now = now.Add(time.Minute)
	second := transport.transport()
	require.NotSame(t, first, second, "a connection as old as the max age takes no new requests")
	require.EqualValues(t, 2, created.Load())

	now = now.Add(24 * time.Hour)
	transport.limits.MaxAge = 0
	require.Same(t, second, transport.transport(), "a zero max age never replaces the connection")
}

// blackholeConn can be switched to swallow writes and block reads, as a
// path that has stopped delivering packets does.
type blackholeConn struct {
	net.Conn

	closed chan struct{}
	once   sync.Once
	drop   atomic.Bool
}

func (c *blackholeConn) Read(p []byte) (int, error) {
	for c.drop.Load() {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-time.After(10 * time.Millisecond):
		}
	}

	return c.Conn.Read(p)
}

func (c *blackholeConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}

	return c.Conn.Write(p)
}

func (c *blackholeConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return c.Conn.Close()
}

func TestTransportClosesConnectionWhosePingGoesUnanswered(t *testing.T) {
	t.Parallel()

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	conns := make(chan *blackholeConn, 4)
	limits := ConnectionLimits{PingIdle: 50 * time.Millisecond, PingTimeout: 100 * time.Millisecond}
	transport := newTransport(limits, func() *http.Transport {
		base := server.Client().Transport.(*http.Transport).Clone()
		base.ForceAttemptHTTP2 = true
		base.HTTP2 = &http.HTTP2Config{SendPingTimeout: limits.PingIdle, PingTimeout: limits.PingTimeout}
		base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}

			wrapped := &blackholeConn{Conn: conn, closed: make(chan struct{})}
			conns <- wrapped

			return wrapped, nil
		}

		return base
	})
	t.Cleanup(transport.CloseIdleConnections)

	get := func() error {
		request, err := http.NewRequest(http.MethodGet, server.URL, nil)
		require.NoError(t, err)

		response, err := transport.RoundTrip(request)
		if err != nil {
			return err
		}

		defer func() { _ = response.Body.Close() }()

		_, err = io.Copy(io.Discard, response.Body)

		return err
	}

	require.NoError(t, get())

	conn := <-conns
	conn.drop.Store(true)

	select {
	case <-conn.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection whose ping went unanswered was not closed")
	}

	conn.drop.Store(false)
	require.NoError(t, get(), "the next request uses a new connection")
	require.Len(t, conns, 1)
}

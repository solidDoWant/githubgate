package proxy

import (
	"net/http"
	"sync"
	"time"
)

// ConnectionLimits keep one bad connection to GitHub from slowing every
// request. HTTP/2 sends all requests to a host over one connection, so a
// connection on a degraded network path that never goes idle would never be
// replaced. A zero value turns the matching limit off.
type ConnectionLimits struct {
	// MaxAge is how long a connection may take new requests. Past it, new
	// requests go to a fresh connection and the old one is closed once its
	// requests finish.
	MaxAge time.Duration
	// PingIdle is how long a connection may be silent before it is pinged.
	PingIdle time.Duration
	// PingTimeout is how long a ping may go unanswered before the
	// connection is closed.
	PingTimeout time.Duration
}

// DefaultConnectionLimits are the limits used when none are configured.
func DefaultConnectionLimits() ConnectionLimits {
	return ConnectionLimits{MaxAge: 5 * time.Minute, PingIdle: 30 * time.Second, PingTimeout: 15 * time.Second}
}

// Transport is an http.RoundTripper that replaces its underlying transport
// after MaxAge, so that no connection takes new requests for longer than
// that. Requests already on an old connection finish there, and the old
// transport closes its connections when they go idle.
type Transport struct {
	limits ConnectionLimits
	create func() *http.Transport
	now    func() time.Time

	mu      sync.Mutex
	current *http.Transport
	started time.Time
}

func newTransport(limits ConnectionLimits, create func() *http.Transport) *Transport {
	return &Transport{limits: limits, create: create, now: time.Now}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.transport().RoundTrip(request)
}

// CloseIdleConnections closes the idle connections of the current transport.
func (t *Transport) CloseIdleConnections() {
	t.transport().CloseIdleConnections()
}

func (t *Transport) transport() *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()

	if t.current == nil || (t.limits.MaxAge > 0 && now.Sub(t.started) >= t.limits.MaxAge) {
		if t.current != nil {
			// Connections with no request in flight go now; the rest go
			// when the transport's idle timeout finds them idle.
			t.current.CloseIdleConnections()
		}

		t.current, t.started = t.create(), now
	}

	return t.current
}

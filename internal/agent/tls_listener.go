package agent

import (
	"crypto/tls"
	"net"
	"sync"
)

type limitedTLSListener struct {
	net.Listener
	slots chan struct{}
}
type limitedTLSConn struct {
	net.Conn
	once       sync.Once
	release    func()
	mu         sync.Mutex
	unregister func()
	closed     bool
}

// An H2 connection may be idle between streams. Keep the registration
// through the last physical close, including concurrent request teardown.
func (c *limitedTLSConn) registerExit(m *clientTCPBrutal) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.unregister == nil {
		c.unregister = m.register(c.Conn)
	}
}
func (c *limitedTLSConn) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		stop := c.unregister
		c.mu.Unlock()
		if stop != nil {
			stop()
		}
		c.release()
	})
	return c.Conn.Close()
}
func h2Carrier(conn net.Conn) *limitedTLSConn {
	if secured, ok := conn.(*tls.Conn); ok {
		conn = secured.NetConn()
	}
	if capture, ok := conn.(*probeCaptureConn); ok {
		conn = capture.Conn
	}
	carrier, _ := conn.(*limitedTLSConn)
	return carrier
}
func (c *limitedTLSConn) AuthenticatedIngress() int64 { return authenticatedIngress(c.Conn) }
func (l *limitedTLSListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedTLSConn{Conn: conn, release: func() { <-l.slots }}, nil
		default:
			conn.Close()
		}
	}
}

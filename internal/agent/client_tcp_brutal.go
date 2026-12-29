package agent

import (
	"errors"
	pb "github.com/nekopass/nekopass/internal/protocol"
	"github.com/nekopass/nekopass/internal/tunnel"
	"github.com/nekopass/nekopass/internal/tunnelcrypto"
	"net"
	"sync"
)

var errClientTCPRestore = errors.New("TCP Brutal rollback failed")

type clientTCPOriginal struct {
	algorithm  string
	parameters []byte
}
type clientTCPKernel interface {
	Apply(*net.TCPConn, uint64, uint64) (clientTCPOriginal, error)
	Restore(*net.TCPConn, clientTCPOriginal) error
}
type clientTCPEntry struct {
	original clientTCPOriginal
	applied  bool
	failed   bool
}

// One registry per direction, both using the same node upload group.
type clientTCPBrutal struct {
	mu              sync.Mutex
	kernel          clientTCPKernel
	entries         map[*net.TCPConn]*clientTCPEntry
	enabled         bool
	managed, failed uint32
	rate, group     uint64
}

func newClientTCPBrutal() *clientTCPBrutal {
	return &clientTCPBrutal{kernel: systemClientTCPKernel{}, entries: map[*net.TCPConn]*clientTCPEntry{}}
}
func (m *clientTCPBrutal) update(node *pb.NodeConfig) {
	m.configure(node, node.GetEnabled() && node.GetClientTcpBrutalEnabled())
}
func (m *clientTCPBrutal) updateExit(node *pb.NodeConfig) {
	mode := node.GetTunnelProtocol()
	m.configure(node, node.GetEnabled() && node.GetTunnelExitEnabled() && node.GetExitTcpBrutalEnabled() && (tunnel.Raw(mode) || tunnel.H2(mode)))
}
func (m *clientTCPBrutal) status() *pb.TCPBrutalStatus {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return &pb.TCPBrutalStatus{Enabled: m.enabled, Managed: m.managed, Failed: m.failed}
}
func (m *clientTCPBrutal) configure(node *pb.NodeConfig, enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rate := node.GetBandwidthUpBps()
	group := uint64(node.GetNodeId()) ^ uint64(0x4e656b6f50617373)
	if group == 0 {
		group = 1
	}
	if m.enabled == enabled && m.rate == rate && m.group == group {
		return
	}
	m.enabled, m.rate, m.group = enabled, rate, group
	for conn, entry := range m.entries {
		m.configureLocked(conn, entry)
	}
}
func (m *clientTCPBrutal) configureLocked(conn *net.TCPConn, entry *clientTCPEntry) {
	if entry.failed {
		m.failed--
		entry.failed = false
	}
	if !m.enabled {
		if entry.applied {
			if err := m.kernel.Restore(conn, entry.original); err != nil {
				conn.Close()
			}
			m.managed--
			entry.applied = false
		}
		return
	}
	original, err := m.kernel.Apply(conn, m.rate, m.group)
	if err != nil {
		entry.failed = true
		m.failed++
		if errors.Is(err, errClientTCPRestore) {
			conn.Close()
		}
		return
	}
	if !entry.applied {
		m.managed++
		entry.original = original
		entry.applied = true
	}
}
func clientTCPSocket(conn net.Conn) *net.TCPConn {
	for depth := 0; depth < 8 && conn != nil; depth++ {
		switch c := conn.(type) {
		case *net.TCPConn:
			return c
		case *limitedTLSConn:
			conn = c.Conn
		case *probeCaptureConn:
			conn = c.Conn
		case *tunnelcrypto.Conn:
			conn = c.Conn
		case *bufferedConn:
			conn = c.Conn
		case interface{ NetConn() net.Conn }:
			conn = c.NetConn()
		default:
			return nil
		}
	}
	return nil
}
func (m *clientTCPBrutal) register(conn net.Conn) func() {
	tcp := clientTCPSocket(conn)
	if tcp == nil || m == nil {
		return func() {}
	}
	m.mu.Lock()
	if m.entries[tcp] != nil {
		m.mu.Unlock()
		return func() {}
	}
	entry := &clientTCPEntry{}
	m.entries[tcp] = entry
	m.configureLocked(tcp, entry)
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.entries[tcp] == entry {
				if entry.applied {
					m.managed--
				}
				if entry.failed {
					m.failed--
				}
				delete(m.entries, tcp)
			}
		})
	}
}

package agent

import (
	"context"
	"errors"
	pb "github.com/nekopass/nekopass/internal/protocol"
	"github.com/nekopass/nekopass/internal/tunnelcrypto"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExitTCPBrutalLiveForwarding(t *testing.T) {
	for _, name := range []string{"plain_tcp", "tls_tcp", "random_tcp", "plain_h2", "tls_h2", "random_h2", "mux-plain_tcp", "mux-tls_tcp", "mux-random_tcp"} {
		t.Run(name, func(t *testing.T) {
			target, _ := inboundEcho(t, false)
			e, h, c, r := h2Fixture(t, target)
			mode := strings.TrimPrefix(name, "mux-")
			c.Node.TunnelProtocol = mode
			r.TunnelProtocol = mode
			r.Protocol = "tcp"
			r.Tls.PoolSize = 1
			if name != mode {
				c.Node.Mux = &pb.MuxConfig{Enabled: true, MaxStreams: 4, MaxConnections: 1, IdleTimeoutSeconds: 30}
				r.Mux = c.Node.Mux
			}
			if strings.HasPrefix(mode, "random") {
				randomFixture(t, c, r, tunnelcrypto.ChaCha20Poly1305)
			}
			k := &testClientTCPKernel{}
			real := os.Getenv("NEKOPASS_TEST_TCP_BRUTAL") == "1"
			if !real {
				e.exitTCPBrutal.kernel = k
				e.clientTCPBrutal.kernel = k
			}
			apply := func() {
				t.Helper()
				if err := e.Apply(c); err != nil {
					t.Fatal(err)
				}
				assertTunnelTestApplied(t, e)
			}
			apply()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if name != mode {
				if err := probeEgress(ctx, r, h, &e.udpQueued); err != nil {
					t.Fatal(err)
				}
				e.exitTCPBrutal.mu.Lock()
				registered := len(e.exitTCPBrutal.entries)
				e.exitTCPBrutal.mu.Unlock()
				if registered != 0 {
					t.Fatal("health-only Mux carrier registered")
				}
			}
			conn, err := dialEgress(ctx, ctx, r, target, false, h, &e.udpQueued)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			check := func(n uint32) {
				t.Helper()
				muxExchange(t, conn, []byte("same socket"), false)
				report, err := e.Report()
				if err != nil || report.ExitTcpBrutal.Managed != n || report.ExitTcpBrutal.Failed != 0 {
					t.Fatal(err, report.ExitTcpBrutal)
				}
			}
			check(0)
			ingress, _ := clientTCPPair(t)
			defer e.clientTCPBrutal.register(ingress)()
			c.Node.BandwidthUpBps = 12500000
			c.Node.ExitTcpBrutalEnabled = true
			apply()
			check(1)
			if e.clientTCPBrutal.status().Managed != 0 {
				t.Fatal("entry changed")
			}
			if name != mode || strings.HasSuffix(mode, "h2") {
				second, err := dialEgress(ctx, ctx, r, target, false, h, &e.udpQueued)
				if err != nil {
					t.Fatal(err)
				}
				defer second.Close()
				muxExchange(t, second, []byte("second stream"), false)
				check(1)
			}
			c.Node.ClientTcpBrutalEnabled = true
			apply()
			check(1)
			c.Node.BandwidthUpBps = 6250000
			apply()
			check(1)
			if !real {
				calls, _ := k.snapshot()
				if len(calls) != 4 || calls[0].group == 0 || calls[0].group != calls[2].group || calls[2].group != calls[3].group || calls[2].rate != 6250000 || calls[3].rate != 6250000 {
					t.Fatal(calls)
				}
			}
			c.Node.ExitTcpBrutalEnabled = false
			apply()
			check(0)
			if e.clientTCPBrutal.status().Managed != 1 {
				t.Fatal("entry disabled")
			}
			c.Node.ClientTcpBrutalEnabled = false
			c.Node.ExitTcpBrutalEnabled = true
			apply()
			check(1)
			conn.Close()
			h.Close()
			for i := 0; i < 100 && e.exitTCPBrutal.status().Managed > 0; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			if e.exitTCPBrutal.status().Managed != 0 {
				t.Fatal("carrier leaked")
			}
		})
	}
}

func TestExitTCPBrutalUnavailableAndLiveRecovery(t *testing.T) {
	target, _ := inboundEcho(t, false)
	e, h, c, r := h2Fixture(t, target)
	k := &testClientTCPKernel{applyErr: errors.New("module unavailable")}
	e.exitTCPBrutal.kernel = k
	c.Node.BandwidthUpBps = 1250000
	c.Node.ExitTcpBrutalEnabled = true
	if err := e.Apply(c); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe, err := h.Dial(ctx, ctx, r, tunnelHealthTarget)
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()
	if calls, _ := k.snapshot(); len(calls) != 0 {
		t.Fatal("health check registered")
	}
	conn, err := h.Dial(ctx, ctx, r, target)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	muxExchange(t, conn, []byte("fallback"), false)
	if s := e.exitTCPBrutal.status(); s.Failed != 1 || s.Managed != 0 {
		t.Fatal(s)
	}
	k.mu.Lock()
	k.applyErr = nil
	k.mu.Unlock()
	c.Node.BandwidthUpBps *= 2
	if err = e.Apply(c); err != nil {
		t.Fatal(err)
	}
	muxExchange(t, conn, []byte("recovered"), false)
	if s := e.exitTCPBrutal.status(); s.Failed != 0 || s.Managed != 1 {
		t.Fatal(s)
	}
}

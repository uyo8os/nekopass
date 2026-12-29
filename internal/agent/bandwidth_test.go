package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/nekopass/nekopass/internal/protocol"
)

func TestNodeBandwidthLayers(t *testing.T) {
	const speed = 128 << 10
	for _, tc := range []struct {
		name             string
		up, down         uint64
		plan, rule       int64
		minTime, maxTime time.Duration
	}{
		{"unlimited", 0, 0, 0, 0, 0, 0},
		{"send", speed, 0, 0, 0, 990 * time.Millisecond, time.Second},
		{"receive", 0, speed, 0, 0, 990 * time.Millisecond, time.Second},
		{"node", speed, 5 * speed, 2 * speed, 3 * speed, 990 * time.Millisecond, time.Second},
		{"rule", 5 * speed, speed, 2 * speed, speed / 2, 1500 * time.Millisecond, 1800 * time.Millisecond},
		{"plan", speed, 5 * speed, speed / 2, 2 * speed, 1500 * time.Millisecond, 1800 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var limit forwardLimit
				limit.set(nodeForwardRate(tc.up, tc.down))
				account := testAccount(tc.plan)
				rule := newRuleRuntime(&pb.Rule{SpeedBps: tc.rule})
				var usage usageQueue
				src, writer := net.Pipe()
				dst, reader := net.Pipe()
				defer src.Close()
				defer dst.Close()
				go func() { defer writer.Close(); writer.Write(make([]byte, speed)) }()
				go func() { defer reader.Close(); io.Copy(io.Discard, reader) }()
				start := time.Now()
				err := limit.copyData(t.Context(), dst, src, account, trafficSink{queue: &usage, route: 1, rate: 10000}, rule.limiter)
				if err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed < tc.minTime || elapsed > tc.maxTime {
					t.Fatalf("transfer took %v, want %v to %v", elapsed, tc.minTime, tc.maxTime)
				}
				if got := fixtureRouteBytes(&usage, 1, false); got != speed {
					t.Fatalf("metered %d bytes", got)
				}
			})
		})
	}
}

func TestNodeBandwidthReloadAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var limit forwardLimit
		limit.set(1000)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 8)
		go func() { result <- limit.wait(ctx, 10000) }()
		synctest.Wait()
		for range 8 {
			go func() { result <- limit.wait(t.Context(), 125) }()
		}
		synctest.Wait()
		start := time.Now()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel returned %v", err)
		}
		for range 8 {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			limit.set(1000)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("shared budget took %v", elapsed)
		}
		for range 8 {
			go func() { result <- limit.wait(t.Context(), 10000) }()
		}
		synctest.Wait()
		start = time.Now()
		limit.set(0)
		for range 8 {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		}
		if time.Since(start) != 0 {
			t.Fatal("queued senders stayed blocked after removing limit")
		}
	})
}

func TestNodeBandwidthSharedByTCPUDPAndTunnelExit(t *testing.T) {
	target, _ := inboundEcho(t, false)
	engine, transport, cfg, peer := h2Fixture(t, target)
	cfg.Revision++
	cfg.Node.DialTimeoutSeconds = 5
	cfg.Node.IdleTimeoutSeconds = 60
	cfg.Node.BandwidthUpBps = 625000
	if os.Getenv("NEKOPASS_TEST_TCP_BRUTAL") == "1" {
		cfg.Node.ClientTcpBrutalEnabled = true
		cfg.Node.ExitTcpBrutalEnabled = true
	}
	cfg.Node.BandwidthDownBps = 125000
	cfg.Users = []*pb.UserPolicy{{Id: 1, Enabled: true, QuotaUnlimited: true}, {Id: 2, Enabled: true, QuotaUnlimited: true}}
	cfg.Rules = []*pb.Rule{
		{Id: 1, UserId: 1, Enabled: true, Protocol: "tcp", ListenHost: "127.0.0.1", Targets: []string{target}},
		{Id: 2, UserId: 2, Enabled: true, Protocol: "udp", ListenHost: "127.0.0.1", Targets: []string{randomUDPEcho(t)}},
	}
	if err := engine.applyFixture(cfg); err != nil {
		t.Fatal(err)
	}
	assertTunnelTestApplied(t, engine)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tcp, err := net.Dial("tcp", engine.listeners[1].ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.Dial("udp", engine.udpListeners[2].conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	tunnel, err := transport.Dial(ctx, ctx, peer, target)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	payload := bytes.Repeat([]byte("x"), 25000)
	start := time.Now()
	for _, c := range []net.Conn{tcp, udp, tunnel} {
		c.SetDeadline(start.Add(6 * time.Second))
		if _, err := c.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []net.Conn{tcp, udp, tunnel} {
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(c, buf); err != nil || !bytes.Equal(buf, payload) {
			t.Fatalf("%T echo failed: %v tcp bytes=%d udp bytes=%d", c, err, engine.fixtureBytes(1), engine.fixtureBytes(2))
		}
	}
	if cfg.Node.ExitTcpBrutalEnabled && (engine.exitTCPBrutal.status().Managed != 1 || engine.clientTCPBrutal.status().Managed != 1) {
		t.Fatal("both TCP roles must be active")
	}
	// Three echoes, each charged once per direction. 150000 bytes at 1 Mbps.
	elapsed := time.Since(start)
	t.Logf("TCP + UDP + H2 exit: 150000 bytes in %v (%.3f Mbps)", elapsed, 1.2/elapsed.Seconds())
	if elapsed < 1100*time.Millisecond {
		t.Fatal("forwarders did not share one bidirectional budget")
	}

	// Reconfigure without reconnecting. 6.25 MB each way, 100 Mbps out
	// and 500 Mbps in, should still take about one second in aggregate.
	cfg.Revision++
	cfg.Node.BandwidthUpBps = 100 * 125000
	cfg.Node.BandwidthDownBps = 500 * 125000
	if err := engine.applyFixture(cfg); err != nil {
		t.Fatal(err)
	}
	assertTunnelTestApplied(t, engine)
	const size = 6250000
	data := make([]byte, size)
	tcp.SetDeadline(time.Now().Add(8 * time.Second))
	wrote := make(chan error, 1)
	start = time.Now()
	go func() {
		_, err := tcp.Write(data)
		wrote <- err
	}()
	if _, err := io.CopyN(io.Discard, tcp, size); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	elapsed = time.Since(start)
	t.Logf("live TCP after 100/500 Mbps update: %d bytes in %v (%.2f Mbps)", 2*size, elapsed, 100/elapsed.Seconds())
	if elapsed < 950*time.Millisecond {
		t.Fatal("active connection bypassed updated aggregate limit")
	}
}

func TestNodeBandwidthOnEstablishedExitStreams(t *testing.T) {
	for _, mode := range []string{"plain_tcp", "random_tcp", "random_udp", "tls_h3"} {
		t.Run(mode, func(t *testing.T) {
			udp := mode == "random_udp"
			var target string
			if udp {
				target = randomUDPEcho(t)
			} else {
				target, _ = inboundEcho(t, false)
			}
			var e *Engine
			var h *h2Transport
			var cfg *pb.ControlMessage
			var rule *pb.Rule
			switch mode {
			case "tls_h3":
				e, h, cfg, rule = h3Fixture(t, target)
			case "plain_tcp":
				e, h, cfg, rule = h2Fixture(t, target)
				cfg.Node.TunnelProtocol, rule.TunnelProtocol = mode, mode
				if err := e.applyFixture(cfg); err != nil {
					t.Fatal(err)
				}
			default:
				e, h, cfg, rule = muxFixture(t, mode, target)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, err := dialEgress(ctx, ctx, rule, target, udp, h, &atomic.Int64{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			cfg.Revision++
			cfg.Node.BandwidthUpBps = 125000
			if err := e.applyFixture(cfg); err != nil {
				t.Fatal(err)
			}
			assertTunnelTestApplied(t, e)
			start := time.Now()
			muxExchange(t, conn, make([]byte, 12500), udp)
			if elapsed := time.Since(start); elapsed < 175*time.Millisecond {
				t.Fatalf("exit echo bypassed bandwidth limit in %v", elapsed)
			}
		})
	}
}

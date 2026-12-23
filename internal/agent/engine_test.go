package agent

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	pb "github.com/nekopass/nekopass/internal/protocol"
)

func testAccount(speed int64) *Account {
	a := newAccount()
	a.configure(&pb.UserPolicy{Id: 1, Enabled: true, SpeedBps: speed, MaxConnections: 100})
	return a
}

func TestDisabledAndExpiredAccountRejects(t *testing.T) {
	a := testAccount(1 << 20)
	for _, p := range []*pb.UserPolicy{{Id: 1, Enabled: false, Issued: 1 << 20, SpeedBps: 1 << 20}, {Id: 1, Enabled: true, ExpiresUnix: time.Now().Unix() - 1, Issued: 1 << 20, SpeedBps: 1 << 20}} {
		a.configure(p)
		if a.acquire() {
			t.Fatal("inactive account accepted")
		}
		if a.billingAllowed(10000) {
			t.Fatal("inactive account forwarded")
		}
	}
}
func TestTCPHalfCloseAndBidirectionalAccounting(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := target.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		data, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("reply:"), data...))
	}()
	e := NewEngine(100)
	defer e.Close()
	config := &pb.ControlMessage{Revision: 1, Users: []*pb.UserPolicy{{Id: 1, Enabled: true, Issued: 1 << 20, SpeedBps: 1 << 30, MaxConnections: 100}}, Rules: []*pb.Rule{{Id: 1, UserId: 1, ListenHost: "127.0.0.1", ListenPort: 0, TargetHost: "127.0.0.1", TargetPort: int32(target.Addr().(*net.TCPAddr).Port), Enabled: true}}}
	if err = e.applyFixture(config); err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTCP("tcp", nil, e.listeners[1].ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write([]byte("hello"))
	_ = c.CloseWrite()
	reply, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(reply) != "reply:hello" {
		t.Fatalf("reply: %q", reply)
	}
	<-done
	if got := e.fixtureBytes(1); got != 16 {
		t.Fatalf("double-count or missing data: %d", got)
	}
}
func TestIngressPauseClosesOnlySelectedListeners(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	e := NewEngine(100)
	defer e.Close()
	config := &pb.ControlMessage{Users: []*pb.UserPolicy{{Id: 1, Enabled: true, SpeedBps: 1 << 30, MaxConnections: 100}}}
	for i, protocol := range []string{"tcp", "udp", "tcp"} {
		config.Rules = append(config.Rules, &pb.Rule{Id: int64(i + 1), UserId: 1, Protocol: protocol, Enabled: true,
			ListenHost: "127.0.0.1", TargetHost: "127.0.0.1", TargetPort: int32(target.Addr().(*net.TCPAddr).Port)})
	}
	apply := func(enabled bool) {
		t.Helper()
		config.Rules[0].Enabled, config.Rules[1].Enabled = enabled, enabled
		if err := e.applyFixture(config); err != nil {
			t.Fatal(err)
		}
		if (e.listeners[1] != nil) != enabled || (e.udpListeners[2] != nil) != enabled || e.listeners[3] == nil {
			t.Fatal("unexpected listener set", e.syncError)
		}
	}
	dial := func(id int64) net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", e.listeners[id].ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	echo := func(c net.Conn) {
		t.Helper()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		var data [2]byte
		if _, err := io.ReadFull(c, data[:]); err != nil || string(data[:]) != "ok" {
			t.Fatal(err)
		}
	}
	apply(true)
	first, other := dial(1), dial(3)
	echo(first)
	echo(other)
	apply(false)
	first.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err = first.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatalf("paused connection not closed: %v", err)
	}
	echo(other)
	apply(true)
	echo(dial(1))
	echo(other)
	if _, err = e.Report(); err != nil {
		t.Fatal(err)
	}
}

func TestSharedLimiter(t *testing.T) {
	a := testAccount(128 << 10)
	a.limiter.SetBurst(BufferSize)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				if err := a.limiter.WaitN(context.Background(), BufferSize); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 1500*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("combined rate incorrect: %v", elapsed)
	}
}

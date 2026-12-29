package agent

import (
	"encoding/binary"
	"net"
	"os"
	"testing"

	pb "github.com/nekopass/nekopass/internal/protocol"
)

func TestExitTCPBrutalKernelBudget(t *testing.T) {
	if os.Getenv("NEKOPASS_TEST_TCP_BRUTAL") != "1" {
		t.Skip("needs a Linux test guest with TCP Brutal v2")
	}
	a, b := newClientTCPBrutal(), newClientTCPBrutal()
	n := &pb.NodeConfig{NodeId: 7, Enabled: true, TunnelExitEnabled: true, TunnelProtocol: "plain_tcp", ClientTcpBrutalEnabled: true, ExitTcpBrutalEnabled: true}
	in, _ := clientTCPPair(t)
	x, _ := clientTCPPair(t)
	y, _ := clientTCPPair(t)
	defer a.register(in)()
	defer b.register(x)()
	defer b.register(y)()
	inspect := func(c *net.TCPConn) (string, []byte) {
		raw, err := c.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var algo string
		var data []byte
		var op error
		err = raw.Control(func(fd uintptr) {
			s := linuxClientTCPSocket{int(fd)}
			algo, op = s.algorithm()
			if op == nil && algo == "brutal" {
				data, op = s.parameters()
			}
		})
		if err != nil || op != nil {
			t.Fatal(err, op)
		}
		return algo, data
	}
	original, _ := inspect(x)
	for _, rate := range []uint64{12500000, 6250000, 12500000} {
		n.BandwidthUpBps = rate
		a.update(n)
		b.updateExit(n)
		for _, c := range []*net.TCPConn{in, x, y} {
			algo, p := inspect(c)
			if algo != "brutal" || binary.NativeEndian.Uint64(p) != rate || binary.NativeEndian.Uint64(p[12:]) != a.group {
				t.Fatalf("rate=%d algo=%s params=%x", rate, algo, p)
			}
		}
	}
	n.ExitTcpBrutalEnabled = false
	b.updateExit(n)
	if algo, _ := inspect(x); algo != original {
		t.Fatal(algo)
	}
	if algo, _ := inspect(in); algo != "brutal" {
		t.Fatal(algo)
	}
}

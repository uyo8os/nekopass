package control

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	pb "github.com/nekopass/nekopass/internal/protocol"
)

func TestExitTCPBrutalAdminSettingsAndOmissionPreserve(t *testing.T) {
	f := newSecurityFixture(t)
	ctx := context.Background()
	var id int64
	key := Secret()
	if err := f.p.QueryRow(ctx, "INSERT INTO nodes(name,token_hash,token) VALUES($1,$2,$3) RETURNING id", Secret(), Hash(key), key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer f.p.Exec(ctx, "DELETE FROM nodes WHERE id=$1", id)
	path := fmt.Sprintf("admin/nodes/%d", id)
	node, _, err := loadNodeInput(ctx, f.p, id)
	if err != nil {
		t.Fatal(err)
	}
	if node.ExitTCPBrutalEnabled == nil || *node.ExitTCPBrutalEnabled {
		t.Fatal("existing nodes were enabled by default")
	}
	on := true
	node.ExitTCPBrutalEnabled = &on
	securityStatus(t, f.request(f.user, path, "PUT", node), 403)
	securityStatus(t, f.request(f.admin, path, "PUT", node), 400)
	up := int64(20)
	node.BandwidthUpMbps = &up
	securityStatus(t, f.request(f.admin, path, "PUT", node), 200)
	loaded, _, err := loadNodeInput(ctx, f.p, id)
	if err != nil || *loaded.ClientTCPBrutalEnabled || !*loaded.ExitTCPBrutalEnabled || *loaded.BandwidthDownMbps != 0 || *loaded.BrutalEnabled {
		t.Fatal("TCP exit feature incorrectly required or enabled tunnel congestion", err)
	}
	data, _ := json.Marshal(loaded)
	var basic NodeBasicInput
	var protocols NodeProtocolsInput
	json.Unmarshal(data, &basic)
	json.Unmarshal(data, &protocols)
	loaded.ExitTCPBrutalEnabled = nil
	basic.ExitTCPBrutalEnabled = nil
	protocols.ExitTCPBrutalEnabled = nil
	for _, request := range []struct {
		path string
		body any
	}{{path, loaded}, {path + "/basic", basic}, {path + "/protocols", protocols}} {
		securityStatus(t, f.request(f.admin, request.path, "PUT", request.body), 200)
		current, _, err := loadNodeInput(ctx, f.p, id)
		if err != nil || !*current.ExitTCPBrutalEnabled {
			t.Fatal("an older client erased the TCP setting", err)
		}
	}
	off := false
	loaded.ExitTCPBrutalEnabled = &off
	securityStatus(t, f.request(f.admin, path, "PUT", loaded), 200)
	loaded, _, err = loadNodeInput(ctx, f.p, id)
	if err != nil || *loaded.ExitTCPBrutalEnabled {
		t.Fatal("cannot turn off exit TCP Brutal", err)
	}
}

func TestExitTCPBrutalHeartbeatAndCompatibility(t *testing.T) {
	f := newSecurityFixture(t)
	ctx := context.Background()
	var id int64
	if err := f.p.QueryRow(ctx, "INSERT INTO nodes(name,token_hash,bandwidth_up_mbps) VALUES($1,$2,800) RETURNING id", Secret(), Secret()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer f.p.Exec(ctx, "DELETE FROM nodes WHERE id=$1", id)
	tx, err := f.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	count := func() int {
		var n int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM static_config_events").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if _, err := tx.Exec(ctx, "UPDATE nodes SET exit_tcp_brutal_enabled=true WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if count() <= before {
		t.Fatal("missing cache invalidation")
	}
	for _, version := range []int32{40, 41} {
		for _, mode := range []string{"plain_tcp", "random_h2", "tls_h3", "plain_udp"} {
			out := &pb.ControlMessage{Node: &pb.NodeConfig{NodeId: id, TunnelProtocol: mode}}
			if err := appendBrutalControl(ctx, tx, version, out); err != nil {
				t.Fatal(err)
			}
			want := version >= 41 && (mode == "plain_tcp" || mode == "random_h2")
			if out.Node.ExitTcpBrutalEnabled != want || out.Node.ClientTcpBrutalEnabled || out.Node.BrutalEnabled || out.Node.BandwidthUpBps != 100000000 {
				t.Fatal(out.Node)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	report := &pb.AgentMessage{ProtocolVersion: 41, ClientTcpBrutal: &pb.TCPBrutalStatus{}, ExitTcpBrutal: &pb.TCPBrutalStatus{Enabled: true, Managed: 3, Failed: 2}}
	if err := recordAgentHeartbeat(ctx, f.p, id, report, ""); err != nil {
		t.Fatal(err)
	}
	resp := f.request(f.admin, fmt.Sprintf("admin/nodes/%d/protocols", id), "GET", nil)
	securityStatus(t, resp, 200)
	var data struct {
		Runtime struct {
			Exit *pb.TCPBrutalStatus `json:"exit_tcp_brutal_status"`
		}
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &data); err != nil || data.Runtime.Exit.GetManaged() != 3 || data.Runtime.Exit.GetFailed() != 2 {
		t.Fatal(err, resp.Body.String())
	}
	resp = f.request(f.user, "rule-nodes", "GET", nil)
	if strings.Contains(resp.Body.String(), "exit_tcp_brutal") {
		t.Fatal("admin state leaked")
	}
}

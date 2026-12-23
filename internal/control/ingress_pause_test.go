package control

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"testing"

	pb "github.com/nekopass/nekopass/internal/protocol"
)

func TestIngressPauseEarlyThreshold(t *testing.T) {
	s := ingressPause{Policy: assistPauseConfig{Mode: "bandwidth", WindowMinutes: 10, HighPercent: 70}}
	for _, seconds := range []int64{0, 1, 419, 420, 421} {
		s.HighSeconds = seconds
		if s.triggered() != (seconds >= 420) {
			t.Fatalf("unexpected result for %d high seconds in a 600 second window", seconds)
		}
	}
	s.Policy.HighPercent = 70.01
	s.HighSeconds = 420
	if s.triggered() {
		t.Fatal("rounded a fractional percentage down")
	}
}

func TestIngressPauseWindow(t *testing.T) {
	p := testDB(t)
	ctx := t.Context()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var node, group int64
	if err = tx.QueryRow(ctx, "INSERT INTO nodes(name,token_hash) VALUES($1,$2) RETURNING id", Secret(), Secret()).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, "INSERT INTO node_groups(name,group_type,assist_pause) VALUES($1,'ingress','{\"enabled\":true}') RETURNING id", Secret()).Scan(&group); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, "INSERT INTO node_group_members(group_id,node_id) VALUES($1,$2)", group, node); err != nil {
		t.Fatal(err)
	}
	s := ingressPause{Group: group, Policy: assistPauseConfig{Enabled: true, Mode: "bandwidth", WindowMinutes: 1, BandwidthMbps: 0.001, HighPercent: 50, PauseSeconds: 15}}
	tick := func(now int64) {
		t.Helper()
		if err := s.advance(ctx, tx, node, now, true); err != nil {
			t.Fatal(err)
		}
	}
	tick(100)
	// Thirty nonconsecutive seconds exactly at 1 kbps. Lower seconds
	// still contribute to volume but not to the duration threshold.
	if _, err = tx.Exec(ctx, `INSERT INTO ingress_pause_samples(node_id,group_id,second_at,bytes)
 SELECT $1,$2,i,CASE WHEN i%2=0 THEN 125 ELSE 124 END FROM generate_series(100,159) i`, node, group); err != nil {
		t.Fatal(err)
	}
	tick(158)
	if s.Until != 0 || s.HighSeconds != 29 || s.Bandwidth != 124 {
		t.Fatalf("triggered before 30 high seconds: %+v", s)
	}
	tick(159)
	if s.Until != 174 || s.WindowBytes != 29*249+125 || s.HighSeconds != 30 || s.Bandwidth != 125 {
		t.Fatalf("did not trigger before the window filled: %+v", s)
	}
	tick(173)
	if s.Until != 174 {
		t.Fatal("pause extended")
	}
	tick(174)
	if !s.Recovering || s.Until != 0 || s.WindowBytes != 0 || s.HighSeconds != 0 || s.LastTrigger != 159 {
		t.Fatalf("recovery: %+v", s)
	}
	tick(176)
	if s.Recovering {
		t.Fatal("recovery was not acknowledged")
	}
	if _, err = tx.Exec(ctx, "INSERT INTO ingress_pause_samples(node_id,group_id,second_at,bytes) VALUES($1,$2,176,124),($1,$2,177,125)", node, group); err != nil {
		t.Fatal(err)
	}
	tick(178)
	if s.HighSeconds != 1 {
		t.Fatal(s)
	}
	if _, err = tx.Exec(ctx, "UPDATE ingress_pause_samples SET bytes=bytes+1 WHERE node_id=$1", node); err != nil {
		t.Fatal(err)
	}
	tick(179)
	if s.HighSeconds != 2 || s.WindowBytes != 251 {
		t.Fatalf("late bytes counted incorrectly: %+v", s)
	}
	tick(237)
	if s.HighSeconds != 1 || s.WindowBytes != 126 {
		t.Fatalf("expired second: %+v", s)
	}
	tick(238)
	if s.HighSeconds != 0 || s.WindowBytes != 0 {
		t.Fatal(s)
	}
}

func TestIngressPauseMemberIsolation(t *testing.T) {
	f := newSecurityFixture(t)
	ctx := context.Background()
	token := Secret()
	var a, b int64
	for _, n := range []*int64{&a, &b} {
		key := token
		if n == &b {
			key = Secret()
		}
		if err := f.p.QueryRow(ctx, "INSERT INTO nodes(name,token_hash,ingress_rate) VALUES($1,$2,20000) RETURNING id", Secret(), Hash(key)).Scan(n); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, table := range []string{"traffic_reports", "billing_routes", "incremental_usage", "rule_usage", "grants"} {
			f.p.Exec(ctx, "DELETE FROM "+table+" WHERE node_id IN ($1,$2)", a, b)
		}
		f.p.Exec(ctx, "DELETE FROM nodes WHERE id IN ($1,$2)", a, b)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE users SET quota_bytes=-1 WHERE id=$1", f.user)
	policy := assistPauseConfig{Enabled: true, Mode: "traffic", WindowMinutes: 10, TrafficGB: 0.001, PauseSeconds: 60}
	address := "assist.example.test"
	form := nodeGroupInput{GroupType: "ingress", Name: Secret(), ConnectionAddress: &address, Enabled: true, NodeIDs: []int64{a, b}, Strategy: "round_robin", HealthIntervalSeconds: 5, HealthFailures: 3, HealthSuccesses: 2, AssistPause: &policy}
	form.GroupType = "egress"
	securityStatus(t, f.request(f.admin, "admin/node-groups", "POST", form), 400)
	form.GroupType = "ingress"
	addGroup := func() int64 {
		form.Name = Secret()
		w := f.request(f.admin, "admin/node-groups", "POST", form)
		securityStatus(t, w, 200)
		var g struct{ ID int64 }
		if err := json.Unmarshal(w.Body.Bytes(), &g); err != nil {
			t.Fatal(err)
		}
		exec("INSERT INTO user_node_groups(user_id,group_id) VALUES($1,$2)", f.user, g.ID)
		t.Cleanup(func() {
			f.p.Exec(ctx, "DELETE FROM rules WHERE ingress_group_id=$1", g.ID)
			f.p.Exec(ctx, "DELETE FROM user_node_groups WHERE group_id=$1", g.ID)
			f.p.Exec(ctx, "DELETE FROM node_groups WHERE id=$1", g.ID)
		})
		return g.ID
	}
	other, group := addGroup(), addGroup()
	path := fmt.Sprintf("admin/node-groups/%d", group)
	securityStatus(t, f.request(f.user, path+"/assist", "GET", nil), 403)
	for i, id := range []int64{group, other} {
		w := f.request(f.user, "rules", "POST", RuleInput{IngressGroupID: id, ListenPort: 23000 + i, Targets: []string{"1.1.1.1:443"}, Enabled: true})
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	server := &StreamServer{Server: f.s}
	cache := &nodeStaticCache{budget: &f.s.staticCacheBudget}
	defer cache.clear()
	heartbeat := func(node int64, paused bool) int64 {
		t.Helper()
		var c *nodeStaticCache
		if node == a {
			c = cache
		}
		out, err := server.exchangeWithLock(ctx, f.p, node, &pb.AgentMessage{ProtocolVersion: pb.CurrentVersion, SupportsConfigDelta: true}, "", nil, c)
		if err != nil {
			t.Fatal(err)
		}
		if !out.Node.Enabled || len(out.Rules) != 2 || out.Rules[0].Enabled == paused || !out.Rules[1].Enabled {
			t.Fatalf("unexpected rules on %d: %v", node, out.Rules)
		}
		return out.Rules[0].BillingRouteId
	}
	route := heartbeat(a, false)
	heartbeat(b, false)
	batch := func(bytes int64) *pb.TrafficBatch {
		id := make([]byte, 16)
		rand.Read(id)
		var now int64
		if err := f.p.QueryRow(ctx, "SELECT floor(extract(epoch FROM now()))::bigint").Scan(&now); err != nil {
			t.Fatal(err)
		}
		return &pb.TrafficBatch{ReportId: id, Deltas: []*pb.TrafficDelta{{RouteId: route, OccurredUnix: now, Bytes: bytes}}}
	}
	report := func(b *pb.TrafficBatch) {
		t.Helper()
		if err := server.recordTraffic(ctx, Hash(token), b); err != nil {
			t.Fatal(err)
		}
	}
	exact := batch(1000000)
	report(exact)
	report(exact)
	heartbeat(a, false)
	report(batch(1))
	heartbeat(a, true)
	heartbeat(b, false)
	check := func(phase string, bytes int64) {
		t.Helper()
		w := f.request(f.admin, path+"/assist", "GET", nil)
		securityStatus(t, w, 200)
		var data struct {
			Members []struct {
				ID      int64
				Phase   string
				Bytes   int64 `json:"window_bytes"`
				Trigger int64 `json:"last_trigger"`
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || len(data.Members) != 2 {
			t.Fatalf("details: %v %s", err, w.Body.String())
		}
		m := data.Members[0]
		if m.ID != a || m.Phase != phase || m.Bytes != bytes || m.Trigger == 0 || data.Members[1].Phase != "observing" {
			t.Fatal(w.Body.String())
		}
	}
	check("applying", 1000001)
	exec("UPDATE ingress_pause_state SET pause_until=1 WHERE node_id=$1 AND group_id=$2", a, group)
	heartbeat(a, false)
	check("recovering", 0)
	var raw, charged int64
	if err := f.p.QueryRow(ctx, "SELECT traffic,charged_bytes FROM current_grants WHERE node_id=$1 AND user_id=$2", a, f.user).Scan(&raw, &charged); err != nil || raw != 1000001 || charged != 2000002 {
		t.Fatal("lost billing", raw, charged, err)
	}
	// Replay 419 complete seconds at exactly 40 Mbps, then add the
	// missing second. No wall-clock sleeps or full 10-minute window.
	policy.Mode, policy.BandwidthMbps, policy.HighPercent = "bandwidth", 40, 70
	securityStatus(t, f.request(f.admin, path, "PUT", form), 200)
	var now int64
	if err := f.p.QueryRow(ctx, "SELECT floor(extract(epoch FROM now()))::bigint").Scan(&now); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE ingress_pause_state SET started=$3 WHERE node_id=$1 AND group_id=$2", a, group, now-420)
	history := batch(5000000)
	history.Deltas = nil
	for i := int64(1); i < 420; i++ {
		history.Deltas = append(history.Deltas, &pb.TrafficDelta{RouteId: route, OccurredUnix: now - i, Bytes: 5000000})
	}
	report(history)
	heartbeat(a, false)
	missing := batch(5000000)
	missing.Deltas[0].OccurredUnix = now - 420
	report(missing)
	heartbeat(a, true)
	check("applying", 2100000000)
	heartbeat(b, false)
	// A client unaware of the setting can edit the group without clearing it.
	oldClient := form
	oldClient.AssistPause = nil
	securityStatus(t, f.request(f.admin, path, "PUT", oldClient), 200)
	check("applying", 2100000000)
	policy.Enabled = false
	securityStatus(t, f.request(f.admin, path, "PUT", form), 200)
	securityStatus(t, f.request(f.admin, path+"/assist", "GET", nil), 404)
	heartbeat(a, false)
}

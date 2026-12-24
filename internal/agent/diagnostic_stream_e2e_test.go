package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nekopass/nekopass/internal/control"
	pb "github.com/nekopass/nekopass/internal/protocol"
	"github.com/nekopass/nekopass/internal/store"
	"github.com/nekopass/nekopass/internal/tunnelcrypto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This covers the real HTTP request -> StreamServer.Connect -> runSession ->
// target probe -> next heartbeat -> HTTP response path using an isolated DB.
func TestDiagnosticRealAgentControlStream(t *testing.T) {
	dsn := os.Getenv("NEKOPASS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated test database")
	}
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil || !strings.HasSuffix(parsed.ConnConfig.Database, "_test") {
		t.Fatal("requires *_test database")
	}
	ctx := context.Background()
	pool, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE site_settings SET config=config||'{"target_deny_cidrs":[]}'::jsonb WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var plan, user, node, group int64
	if err := pool.QueryRow(ctx, `INSERT INTO plans(name,speed_bps,quota_bytes,max_rules,max_connections) VALUES($1,62500000,1048576,20,1000) RETURNING id`, control.Secret()).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,password_hash,plan_id) VALUES($1,'unused',$2) RETURNING id`, control.Secret(), plan).Scan(&user); err != nil {
		t.Fatal(err)
	}
	key := control.Secret()
	if err := pool.QueryRow(ctx, `INSERT INTO nodes(name,token_hash,token,allow_direct,public_address) VALUES($1,$2,$3,true,'127.0.0.1') RETURNING id`, control.Secret(), control.Hash(key), key).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO node_groups(name) VALUES($1) RETURNING id`, control.Secret()).Scan(&group); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`INSERT INTO node_group_members(group_id,node_id) VALUES($1,$2)`, `INSERT INTO plan_node_groups(group_id,plan_id) VALUES($1,$3)`, `INSERT INTO user_node_groups(group_id,user_id) VALUES($1,$4)`} {
		// Supply only the placeholders used in each statement.
		var args []any
		switch {
		case strings.Contains(statement, "$4"):
			statement = strings.ReplaceAll(statement, "$4", "$2")
			args = []any{group, user}
		case strings.Contains(statement, "$3"):
			statement = strings.ReplaceAll(statement, "$3", "$2")
			args = []any{group, plan}
		default:
			args = []any{group, node}
		}
		if _, err := pool.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	session := control.Secret()
	if _, err := pool.Exec(ctx, `INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,$2,now()+interval '1 hour')`, control.Hash(session), user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM sessions WHERE user_id=$1`, `DELETE FROM grants WHERE user_id=$1`, `DELETE FROM rule_usage WHERE user_id=$1`, `DELETE FROM rules WHERE user_id=$1`, `DELETE FROM user_node_groups WHERE user_id=$1`, `DELETE FROM users WHERE id=$1`} {
			_, _ = pool.Exec(context.Background(), q, user)
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM plan_node_groups WHERE group_id=$1`, group)
		_, _ = pool.Exec(context.Background(), `DELETE FROM node_groups WHERE id=$1`, group)
		_, _ = pool.Exec(context.Background(), `DELETE FROM nodes WHERE id=$1`, node)
		_, _ = pool.Exec(context.Background(), `DELETE FROM plans WHERE id=$1`, plan)
	})
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := closed.Addr().String()
	closed.Close()
	s := control.New(pool)
	h := s.Handler(http.NotFoundHandler())
	request := func(path, method string, value any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(value)
		r := httptest.NewRequest(method, "http://panel.test/api/v1/"+path, bytes.NewReader(b))
		r.RemoteAddr = "198.51.100.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: "nekopass_session_http", Value: session})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := request("rules", "POST", control.RuleInput{NodeID: node, Name: "diagnostic e2e", Protocol: "tcp", ListenPort: availableTunnelTestPort(t), Enabled: true, Targets: []string{target.Addr().String(), unreachable}})
	if w.Code != 200 {
		t.Fatalf("create rule: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	listen, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a gRPC proxy that forwards Connect but rejects
	// ClaimHandshake. A live control stream alone cannot confirm this RPC.
	var denyClaim atomic.Bool
	var blocked atomic.Int32
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if info.FullMethod == pb.Control_ClaimHandshake_FullMethodName && denyClaim.Load() {
			blocked.Add(1)
			return nil, status.Error(codes.PermissionDenied, "private proxy details")
		}
		return next(ctx, req)
	}))
	pb.RegisterControlServer(grpcServer, &control.StreamServer{Server: s})
	go grpcServer.Serve(listen)
	defer grpcServer.Stop()
	engine := NewEngine(100)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, engine, "http://"+listen.Addr().String(), key) }()
	defer func() { cancel(); <-done; engine.Close() }()
	deadline := time.Now().Add(12 * time.Second)
	for {
		var ready bool
		err := pool.QueryRow(ctx, `SELECT n.last_seen IS NOT NULL AND n.protocol_version >= $3 AND n.applied_revision >= r.config_revision AND n.sync_error='' FROM nodes n JOIN rules r ON r.id=$2 WHERE n.id=$1`, node, created.ID, pb.DiagnosticVersion).Scan(&ready)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent failed to synchronize rule")
		}
		time.Sleep(50 * time.Millisecond)
	}
	w = request(fmt.Sprintf("rules/%d/diagnose", created.ID), "POST", nil)
	if w.Code != 200 {
		t.Fatalf("diagnose: %d %s", w.Code, w.Body.String())
	}
	var output struct {
		Links []struct {
			Reason  string `json:"reason"`
			Status  string `json:"status"`
			Latency *int64 `json:"latency_ms"`
		} `json:"links"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Links) != 2 || output.Links[0].Status != "reachable" || output.Links[0].Latency == nil || output.Links[1].Status != "unreachable" {
		t.Fatalf("real agent results: %s", w.Body.String())
	}
	var traffic int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT traffic FROM rule_usage WHERE rule_id=$1),0)`, created.ID).Scan(&traffic); err != nil || traffic != 0 {
		t.Fatalf("diagnostic charged traffic: %d %v", traffic, err)
	}

	t.Run("raw_tcp_security_switch", func(t *testing.T) {
		var exit int64
		exitKey := control.Secret()
		if err := pool.QueryRow(ctx, `INSERT INTO nodes(name,token_hash,token,public_address,ingress_enabled)
 VALUES($1,$2,$3,'127.0.0.1',false) RETURNING id`, control.Secret(), control.Hash(exitKey), exitKey).Scan(&exit); err != nil {
			t.Fatal(err)
		}
		defer func() {
			pool.Exec(ctx, "DELETE FROM rules WHERE egress_node_id=$1", exit)
			pool.Exec(ctx, "DELETE FROM nodes WHERE id=$1", exit)
		}()
		if _, err := pool.Exec(ctx, "INSERT INTO node_group_members(group_id,node_id) VALUES($1,$2)", group, exit); err != nil {
			t.Fatal(err)
		}
		exitEngine := NewEngine(100)
		exitCtx, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- Run(exitCtx, exitEngine, "http://"+listen.Addr().String(), exitKey) }()
		defer func() { stop(); <-stopped; exitEngine.Close() }()
		backend, _ := inboundEcho(t, false)
		port := availableTunnelTestPort(t)
		type route struct {
			proxy string
			id    int64
			port  int
		}
		routes := []route{{proxy: "v1"}, {proxy: "v2"}}
		for _, cipher := range []string{"", tunnelcrypto.ChaCha20Poly1305, tunnelcrypto.AES256GCM} {
			cfg := control.NodeProtocolsInput{TunnelTransport: "raw_tcp", TunnelSecurity: "none", TunnelListenHost: "127.0.0.1", TunnelListenPort: port, TunnelPublicHost: "127.0.0.1", TunnelExitEnabled: true, AllowedIngressIDs: []int64{node}}
			if cipher != "" {
				cfg.TunnelSecurity = "random"
				cfg.Random = &control.TunnelRandomConfig{Cipher: cipher}
			}
			if _, err := pool.Exec(ctx, "UPDATE users SET is_admin=true WHERE id=$1", user); err != nil {
				t.Fatal(err)
			}
			saved := request(fmt.Sprintf("admin/nodes/%d/protocols", exit), "PUT", cfg)
			if _, err := pool.Exec(ctx, "UPDATE users SET is_admin=false WHERE id=$1", user); err != nil {
				t.Fatal(err)
			}
			if saved.Code != 200 {
				t.Fatalf("save: %d %s", saved.Code, saved.Body.String())
			}
			for i, r := range routes {
				if r.id != 0 {
					continue
				}
				forwardPort := availableTunnelTestPort(t)
				for forwardPort == port || forwardPort == routes[0].port {
					forwardPort = availableTunnelTestPort(t)
				}
				w := request("rules", "POST", control.RuleInput{NodeID: node, EgressNodeID: exit, Name: "via exit " + r.proxy, Protocol: "tcp", ListenPort: forwardPort, ProxySend: r.proxy, Enabled: true, Targets: []string{backend}})
				if w.Code != 200 {
					t.Fatalf("rule: %d %s", w.Code, w.Body.String())
				}
				var rule struct{ ID int64 }
				if err := json.Unmarshal(w.Body.Bytes(), &rule); err != nil {
					t.Fatal(err)
				}
				routes[i].id = rule.ID
				routes[i].port = forwardPort
			}
			until := time.Now().Add(12 * time.Second)
			for {
				var ready bool
				if err := pool.QueryRow(ctx, `SELECT count(*)=2 FROM nodes WHERE id IN ($1,$2) AND last_seen IS NOT NULL AND sync_error='' AND applied_revision>=(SELECT value FROM revision WHERE id=1)`, node, exit).Scan(&ready); err != nil {
					t.Fatal(err)
				}
				if ready {
					break
				}
				if time.Now().After(until) {
					a, _ := engine.Report()
					b, _ := exitEngine.Report()
					t.Fatal("sync timeout", cipher, a.AppliedRevision, a.Error, b.AppliedRevision, b.Error)
				}
				time.Sleep(50 * time.Millisecond)
			}
			if cipher == tunnelcrypto.AES256GCM {
				denyClaim.Store(true)
				path := fmt.Sprintf("rules/%d/diagnose", routes[1].id)
				w := request(path, "POST", nil)
				for w.Code == http.StatusTooManyRequests && time.Now().Before(until) {
					time.Sleep(250 * time.Millisecond)
					w = request(path, "POST", nil)
				}
				denyClaim.Store(false)
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &output) != nil || len(output.Links) != 2 ||
					output.Links[0].Status != "unreachable" || output.Links[1].Status != "not_checked" ||
					blocked.Load() != 2 || !strings.Contains(output.Links[0].Reason, "ClaimHandshake 被拒绝") ||
					strings.Contains(w.Body.String(), "private proxy details") {
					t.Fatalf("diagnose %s: %d %s", cipher, w.Code, w.Body.String())
				}
			}
			for _, r := range routes {
				t.Run(cipher+"/"+r.proxy, func(t *testing.T) {
					c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", r.port), time.Second)
					if err != nil {
						t.Fatal(err)
					}
					c.SetDeadline(time.Now().Add(3 * time.Second))
					defer c.Close()
					if _, err := io.WriteString(c, "test"); err != nil {
						t.Fatal(err)
					}
					reader, addrs, err := readProxy(c, r.proxy, []string{"127.0.0.1/32"})
					if err != nil || addrs.src.String() != c.LocalAddr().String() {
						t.Fatal(cipher, r.proxy, addrs, err)
					}
					c.SetDeadline(time.Now().Add(3 * time.Second))
					var b [4]byte
					if _, err := io.ReadFull(reader, b[:]); err != nil || string(b[:]) != "test" {
						t.Fatal(cipher, err, b)
					}
				})
			}
		}
	})
}

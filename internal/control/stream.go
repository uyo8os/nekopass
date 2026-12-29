package control

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nekopass/nekopass/internal/protocol"
	"github.com/nekopass/nekopass/internal/tlsinbound"
	"github.com/nekopass/nekopass/internal/tunnel"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const GrantWindow int64 = 256 << 20
const MaxControlMessageBytes = 16 << 20

// Stream liveness is distinct from transport keepalive: an HTTP/2 connection
// can remain healthy while an individual node stream is no longer making progress.
const nodeStreamIdleTimeout = 60 * time.Second
const nodeExchangeTimeout = 2 * time.Minute

type StreamServer struct {
	pb.UnimplementedControlServer
	Server *Server
	// A test can shorten the stream I/O deadline without changing other streams.
	idleTimeout time.Duration
	// A test can shorten the transaction deadline without changing other streams.
	exchangeTimeout time.Duration
}

func agentToken(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	tokens := md.Get("authorization")
	if len(tokens) != 1 || !strings.HasPrefix(tokens[0], "Bearer ") {
		return "", status.Error(codes.Unauthenticated, "node token required")
	}
	return strings.TrimPrefix(tokens[0], "Bearer "), nil
}

type reportDB interface {
	Begin(context.Context) (pgx.Tx, error)
}

func (s *StreamServer) Connect(stream pb.Control_ConnectServer) error {
	ctx := stream.Context()
	presentedToken, e := agentToken(ctx)
	if e != nil {
		return e
	}
	node, e := s.Server.nodeForToken(ctx, presentedToken)
	if errors.Is(e, pgx.ErrNoRows) {
		return status.Error(codes.Unauthenticated, "invalid node token")
	}
	var version int32
	var lock *nodeStreamLock
	var lockDone <-chan struct{}
	if e != nil {
		return e
	}
	cache := &nodeStaticCache{budget: &s.Server.staticCacheBudget}
	defer cache.clear()
	exchangeCtx, cancelExchange := context.WithCancel(ctx)
	defer cancelExchange()
	lastFullToken := ""
	idleTimeout := s.idleTimeout
	if idleTimeout <= 0 {
		idleTimeout = nodeStreamIdleTimeout
	}
	exchangeTimeout := s.exchangeTimeout
	if exchangeTimeout <= 0 {
		exchangeTimeout = nodeExchangeTimeout
	}
	for {
		// Unblock a stream waiting for a report if the shared lock carrier dies.
		type incoming struct {
			report *pb.AgentMessage
			err    error
		}
		received := make(chan incoming, 1)
		go func() { report, err := stream.Recv(); received <- incoming{report, err} }()
		var report *pb.AgentMessage
		timer := time.NewTimer(idleTimeout)
		select {
		case <-lockDone:
			timer.Stop()
			return status.Error(codes.Unavailable, "node stream lock lost")
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			return status.Error(codes.DeadlineExceeded, "node report timed out")
		case in := <-received:
			timer.Stop()
			report, e = in.report, in.err
		}
		if e != nil {
			return e
		}
		if report.ProtocolVersion < 5 {
			return status.Error(codes.FailedPrecondition, "upgrade Agent to protocol v5 or newer")
		}
		legacy := report.ProtocolVersion < pb.IncrementalUsageVersion
		if (version != 0 && version != report.ProtocolVersion) ||
			(legacy && (len(report.InstanceId) < 16 || len(report.InstanceId) > 128)) ||
			len(report.Usage) > 10000 || len(report.RuleUsage) > 100000 || len(report.RequestUsers) > 10000 ||
			len(report.DiagnosticResults) > 256 || len(report.AppliedConfigToken) > 128 {
			return status.Error(codes.InvalidArgument, "invalid report")
		}
		if version == 0 {
			version = report.ProtocolVersion
			// Only cumulative counters require a single stream for the entire node.
			if legacy {
				lock, e = s.Server.nodeLocks.acquire(ctx, s.Server.Pool, node.ID)
				if errors.Is(e, errNodeAlreadyConnected) {
					return status.Error(codes.AlreadyExists, "legacy node already connected")
				}
				if e != nil {
					return e
				}
				defer lock.release()
				lockDone = lock.done
				go func() {
					select {
					case <-lockDone:
						cancelExchange()
					case <-exchangeCtx.Done():
					}
				}()
			}
		}
		// Never release the node lock while an exchange can still commit: wait
		// for the timed transaction to return before exiting this handler.
		requestCtx, cancelRequest := context.WithTimeout(exchangeCtx, exchangeTimeout)
		result, e := s.exchangeWithLock(requestCtx, s.Server.Pool, node.ID, report, Hash(presentedToken), lock, cache)
		requestErr := requestCtx.Err()
		cancelRequest()
		if e != nil {
			select {
			case <-lockDone:
				return status.Error(codes.Unavailable, "node stream lock lost")
			default:
			}
			if errors.Is(requestErr, context.DeadlineExceeded) {
				return status.Error(codes.DeadlineExceeded, "node exchange timed out")
			}
			if _, ok := status.FromError(e); ok {
				return e
			}
			return status.Error(codes.FailedPrecondition, publicOperationError(e))
		}
		if version >= pb.MultiDDNSVersion {
			result.DdnsPreview = s.Server.ddnsPreviews.exchange(node.ID, report.DdnsPreview)
		}
		if report.ProtocolVersion >= pb.RuleDiagnosticVersion {
			result.RuleDiagnostic = s.Server.pingDiagnostics.exchange(node.ID, result.Revision, report.RuleDiagnostic)
		}
		s.Server.diagnosticExchange(node.ID, report, result)
		if report.SupportsConfigDelta {
			token, err := staticConfigToken(result)
			if err != nil {
				return status.Error(codes.Internal, "cannot encode node configuration")
			}
			result.ConfigToken = token
			if lastFullToken == token && report.AppliedConfigToken == token && !report.RestoreState && result.StateRestore == nil {
				result.ConfigUnchanged = true
				result.Node, result.Rules, result.TunnelLinks, result.EgressRules = nil, nil, nil, nil
			}
		}
		// gRPC checks its send limit after marshaling. Reject an oversized
		// snapshot here rather than allocating that entire wire buffer on each
		// reconnect before gRPC returns the same size-limit error.
		if proto.Size(result) > MaxControlMessageBytes {
			return status.Error(codes.ResourceExhausted, "node configuration exceeds 16 MiB; reduce rules or egress group size")
		}
		sent := make(chan error, 1)
		go func() { sent <- stream.Send(result) }()
		timer = time.NewTimer(idleTimeout)
		select {
		case <-lockDone:
			timer.Stop()
			return status.Error(codes.Unavailable, "node stream lock lost")
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			return status.Error(codes.DeadlineExceeded, "node response timed out")
		case e = <-sent:
			timer.Stop()
			if e != nil {
				return e
			}
			if report.SupportsConfigDelta && !result.ConfigUnchanged {
				lastFullToken = result.ConfigToken
			}
		}
	}
}

func (s *StreamServer) exchange(ctx context.Context, conn reportDB, nodeID int64, r *pb.AgentMessage) (*pb.ControlMessage, error) {
	return s.exchangeWithCredential(ctx, conn, nodeID, r, "")
}

// Both rule listing and node exchanges contain complex parameterized queries.
// Restrict planner search and JIT only in their own transactions: high planner
// memory would otherwise remain in each long-lived PostgreSQL backend process.
func configureControlPlanner(ctx context.Context, tx pgx.Tx) error {
	for _, setting := range []string{"SET LOCAL jit = off", "SET LOCAL join_collapse_limit = 1"} {
		if _, err := tx.Exec(ctx, setting); err != nil {
			return err
		}
	}
	return nil
}

func (s *StreamServer) exchangeWithCredential(ctx context.Context, conn reportDB, nodeID int64, r *pb.AgentMessage, expectedHash string) (*pb.ControlMessage, error) {
	return s.exchangeWithLock(ctx, conn, nodeID, r, expectedHash, nil, nil)
}

func (s *StreamServer) exchangeWithLock(ctx context.Context, conn reportDB, nodeID int64, r *pb.AgentMessage, expectedHash string, lock *nodeStreamLock, cache *nodeStaticCache) (*pb.ControlMessage, error) {
	incremental := r.ProtocolVersion >= pb.IncrementalUsageVersion
	if incremental {
		if e := recordAgentHeartbeat(ctx, conn, nodeID, r, expectedHash); e != nil {
			return nil, e
		}
	}
	tx, e := conn.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	if e = configureControlPlanner(ctx, tx); e != nil {
		return nil, e
	}
	if !incremental {
		if e = acceptLegacyReport(ctx, tx, nodeID, r, expectedHash, lock); e != nil {
			return nil, e
		}
	}
	return s.buildControlSnapshot(ctx, tx, nodeID, r, incremental, cache)
}

func acceptLegacyReport(ctx context.Context, tx pgx.Tx, nodeID int64, r *pb.AgentMessage, expectedHash string, lock *nodeStreamLock) error {
	var instance, currentHash string
	var previousProtocolVersion int32
	var incremental bool
	e := tx.QueryRow(ctx, "SELECT instance_id,token_hash,protocol_version,EXISTS(SELECT 1 FROM incremental_nodes WHERE node_id=$1) FROM nodes WHERE id=$1 FOR UPDATE", nodeID).Scan(&instance, &currentHash, &previousProtocolVersion, &incremental)
	if errors.Is(e, pgx.ErrNoRows) && expectedHash != "" {
		return status.Error(codes.Unauthenticated, "invalid node token")
	}
	if e != nil {
		return e
	}
	if incremental || previousProtocolVersion >= pb.IncrementalUsageVersion && expectedHash != "" {
		return status.Error(codes.Unauthenticated, "node switched to incremental reporting; upgrade Agent")
	}
	if lock != nil {
		if e = lock.validate(ctx, tx); e != nil {
			return e
		}
	}
	if expectedHash != "" && expectedHash != currentHash {
		return status.Error(codes.Unauthenticated, "invalid node token")
	}
	if r.ProtocolVersion > 0 && r.ProtocolVersion < 6 {
		var requiresTunnel bool
		e = tx.QueryRow(ctx, `SELECT n.tunnel_exit_enabled OR EXISTS(SELECT 1 FROM rules r JOIN rule_ingress_nodes ri ON ri.rule_id=r.id WHERE ri.node_id=$1 AND (r.egress_node_id IS NOT NULL OR r.egress_group_id IS NOT NULL)) FROM nodes n WHERE n.id=$1`, nodeID).Scan(&requiresTunnel)
		if e != nil {
			return e
		}
		if requiresTunnel {
			return errors.New("upgrade this Agent to protocol v6 before using node-to-node tunnels")
		}
	}
	if r.ProtocolVersion > 0 && r.ProtocolVersion < 7 {
		var requiresTLS bool
		e = tx.QueryRow(ctx, `SELECT (n.tunnel_exit_enabled AND n.tunnel_protocol='tls_h2') OR EXISTS(SELECT 1 FROM rule_outbound_routes o JOIN nodes exit ON exit.id=o.egress_node_id WHERE o.ingress_node_id=$1 AND exit.tunnel_protocol='tls_h2') FROM nodes n WHERE n.id=$1`, nodeID).Scan(&requiresTLS)
		if e != nil {
			return e
		}
		if requiresTLS {
			return errors.New("upgrade this Agent to protocol v7 before using TLS HTTP/2 tunnels")
		}
	}
	if e = validateStateRestore(r, expectedHash); e != nil {
		return e
	}
	if instance != "" && instance != r.InstanceId {
		if !r.RestoreState {
			return errors.New("node state identity changed; create a new node instead of deleting or cloning agent state")
		}
	}
	if r.RestoreState {
		if e = settleLostNodeState(ctx, tx, nodeID); e != nil {
			return e
		}
	}
	_, e = tx.Exec(ctx, "UPDATE nodes SET instance_id=$2,last_seen=now(),first_connected_at=COALESCE(first_connected_at,now()),applied_revision=$3,sync_error=$4,active_connections=$5,protocol_version=$6,acme_ack=$7,client_tcp_brutal_status=$8,exit_tcp_brutal_status=$9 WHERE id=$1", nodeID, r.InstanceId, r.AppliedRevision, truncate(r.Error, 4000), r.ActiveConnections, r.ProtocolVersion, r.AcmeAck, r.ClientTcpBrutal, r.ExitTcpBrutal)
	if e != nil {
		return e
	}
	sort.Slice(r.Usage, func(i, j int) bool { return r.Usage[i].UserId < r.Usage[j].UserId })
	if r.ProtocolVersion < 25 {
		var incompatible bool
		if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM grants WHERE node_id=$1 AND charged_bytes<>traffic)", nodeID).Scan(&incompatible); e != nil {
			return e
		}
		if incompatible && previousProtocolVersion >= 25 {
			return errors.New("upgrade Agent to preserve metered accounting")
		}
		if _, e = tx.Exec(ctx, "UPDATE grants SET charged_bytes=traffic WHERE node_id=$1 AND charged_bytes<>traffic", nodeID); e != nil {
			return e
		}
	}
	if e = applyUsageBatch(ctx, tx, nodeID, r.ProtocolVersion, r.Usage); e != nil {
		return e
	}
	if e = applyRuleUsageBatch(ctx, tx, nodeID, r.RuleUsage); e != nil {
		return e
	}
	// Every allocator locks the user row first. Concurrent nodes cannot over-allocate its quota.
	sort.Slice(r.RequestUsers, func(i, j int) bool { return r.RequestUsers[i] < r.RequestUsers[j] })
	seen := map[int64]bool{}
	for _, id := range r.RequestUsers {
		if seen[id] {
			continue
		}
		seen[id] = true
		var quota, speed, epoch, baseline int64
		if _, e = tx.Exec(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", id); e != nil {
			return e
		}
		e = tx.QueryRow(ctx, `SELECT quota_bytes,speed_bps,quota_epoch,traffic_base_bytes FROM user_entitlements WHERE id=$1 AND enabled AND (expires_at IS NULL OR expires_at>now())
   AND EXISTS(SELECT 1 FROM user_nodes WHERE user_id=$1 AND node_id=$2)`, id, nodeID).Scan(&quota, &speed, &epoch, &baseline)
		if errors.Is(e, pgx.ErrNoRows) {
			continue
		}
		if e != nil {
			return e
		}
		if quota < 0 {
			continue
		}
		var allocated int64
		e = tx.QueryRow(ctx, "SELECT COALESCE(sum(issued-released+unlimited_spent),0)::bigint FROM current_grants WHERE user_id=$1", id).Scan(&allocated)
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, "INSERT INTO grants(node_id,user_id,quota_epoch) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", nodeID, id, epoch)
		if e != nil {
			return e
		}
		var available int64
		e = tx.QueryRow(ctx, "SELECT issued-spent-released FROM grants WHERE node_id=$1 AND user_id=$2 AND quota_epoch=$3", nodeID, id, epoch).Scan(&available)
		if e != nil {
			return e
		}
		window := max(GrantWindow, min(speed*10, 16<<30))
		if speed == 0 {
			window = 16 << 30
		}
		more := min(window-available, quota-baseline-allocated)
		if more > 0 {
			_, e = tx.Exec(ctx, "UPDATE grants SET issued=issued+$3 WHERE node_id=$1 AND user_id=$2 AND quota_epoch=$4", nodeID, id, more, epoch)
			if e != nil {
				return e
			}
		}
	}
	// Unlimited authorization is persisted before sending a policy, so offline
	// reports remain valid after a plan changes. A finite-mode report closes it.
	if _, e = tx.Exec(ctx, `INSERT INTO grants(node_id,user_id,unlimited_open,quota_epoch)
 SELECT $1,u.id,true,u.quota_epoch FROM user_entitlements u JOIN user_nodes n ON n.user_id=u.id AND n.node_id=$1 WHERE u.quota_bytes=-1
 ON CONFLICT(node_id,user_id,quota_epoch) DO UPDATE SET unlimited_open=true WHERE NOT grants.unlimited_open`, nodeID); e != nil {
		return e
	}
	if r.ProtocolVersion >= 25 {
		if _, e = tx.Exec(ctx, `INSERT INTO grants(node_id,user_id,quota_epoch) SELECT $1,u.id,u.quota_epoch FROM user_entitlements u JOIN user_nodes n ON n.user_id=u.id AND n.node_id=$1 ON CONFLICT DO NOTHING`, nodeID); e != nil {
			return e
		}
	}
	return nil
}

func (s *StreamServer) buildControlSnapshot(ctx context.Context, tx pgx.Tx, nodeID int64, r *pb.AgentMessage, incremental bool, cache *nodeStaticCache) (*pb.ControlMessage, error) {
	var e error
	// Read the change marker before *any* static input, including system ACLs
	// and node settings. Otherwise a concurrent edit can make old inputs appear
	// to belong to a newer marker and persist them in the cache.
	cacheEligible := cache != nil && r.SupportsConfigDelta && !r.RestoreState
	var cacheVersion staticConfigVersion
	var cacheBuiltAt time.Time
	var cached *pb.ControlMessage
	var cacheExpiry *time.Time
	var cacheCandidate []byte
	var cacheStable bool
	if cacheEligible {
		cacheVersion, cacheBuiltAt, e = readStaticConfigVersion(ctx, tx)
		if e != nil {
			return nil, e
		}
	}
	out := &pb.ControlMessage{Node: &pb.NodeConfig{}}
	if !incremental {
		out.AcknowledgedUsage = r.Usage
	}
	settings, e := readSystemSettings(ctx, tx)
	if e != nil {
		return nil, e
	}
	out.Node.SecurityConfigured = true
	out.Node.ProxyTrustedCidrs = settings.ProxyTrustedCIDRs
	out.Node.ProxyNyanpassCompat = settings.ProxyNyanpassCompat
	out.Node.TargetDenyCidrs = settings.TargetDenyCIDRs
	out.Node.ReportPublicIp = r.ProtocolVersion >= 18 && settings.Telegram.Enabled && settings.Telegram.Token != "" && len(settings.Telegram.NotificationChatIDs) > 0
	if e = tx.QueryRow(ctx, "SELECT udp_idle_timeout_seconds FROM nodes WHERE id=$1", nodeID).Scan(&out.Node.UdpIdleTimeoutSeconds); e != nil {
		return nil, e
	}
	var interfaces []byte
	e = tx.QueryRow(ctx, `SELECT id,enabled,listen_host,port_min,port_max,max_connections,dial_timeout_seconds,idle_timeout_seconds,probe_interval_seconds,disk_path,network_interfaces,tunnel_exit_enabled,tunnel_listen_host,tunnel_listen_port,tunnel_protocol FROM nodes WHERE id=$1`, nodeID).Scan(&out.Node.NodeId, &out.Node.Enabled, &out.Node.ListenHost, &out.Node.PortMin, &out.Node.PortMax, &out.Node.MaxConnections, &out.Node.DialTimeoutSeconds, &out.Node.IdleTimeoutSeconds, &out.Node.ProbeIntervalSeconds, &out.Node.DiskPath, &interfaces, &out.Node.TunnelExitEnabled, &out.Node.TunnelListenHost, &out.Node.TunnelListenPort, &out.Node.TunnelProtocol)
	if e != nil {
		return nil, e
	}
	if e = json.Unmarshal(interfaces, &out.Node.NetworkInterfaces); e != nil {
		return nil, e
	}
	if r.Probe != nil && validProbe(r.Probe) {
		if e = acceptProbe(ctx, tx, nodeID, r.Probe, time.Now(), r.ActiveConnections); e != nil {
			return nil, e
		}
	}

	e = tx.QueryRow(ctx, "SELECT value FROM revision WHERE id=1").Scan(&out.Revision)
	if e != nil {
		return nil, e
	}
	rows, e := tx.Query(ctx, `SELECT u.id,(u.enabled AND ($2 OR u.quota_bytes<0 OR (u.traffic_base_bytes<u.quota_bytes AND u.traffic_base_bytes+COALESCE((SELECT sum(issued-released+unlimited_spent) FROM current_grants WHERE user_id=u.id),0)<=u.quota_bytes))),
 COALESCE(extract(epoch FROM CASE WHEN $2 THEN u.expires_at ELSE LEAST(u.expires_at,u.next_reset_at) END)::bigint,0),
 u.speed_bps,CASE WHEN $2 THEN 0 ELSE COALESCE(g.issued,0) END,u.max_connections,u.ip_limit,(u.quota_bytes=-1),u.quota_epoch
 FROM user_entitlements u
 JOIN user_nodes n ON n.user_id=u.id LEFT JOIN grants g ON g.user_id=u.id AND g.node_id=n.node_id AND g.quota_epoch=u.quota_epoch
 WHERE n.node_id=$1 ORDER BY u.id`, nodeID, incremental)
	if e != nil {
		return nil, e
	}
	for rows.Next() {
		u := &pb.UserPolicy{}
		if e = rows.Scan(&u.Id, &u.Enabled, &u.ExpiresUnix, &u.SpeedBps, &u.Issued, &u.MaxConnections, &u.IpLimit, &u.QuotaUnlimited, &u.QuotaEpoch); e != nil {
			rows.Close()
			return nil, e
		}
		out.Users = append(out.Users, u)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	// The stream-local cache holds only the configuration before metering.
	// Dynamic policies, ACKs and commands are still rebuilt on every exchange.
	if cacheEligible {
		var current staticConfigVersion
		var now time.Time
		current, now, e = readStaticConfigVersion(ctx, tx)
		if e != nil {
			return nil, e
		}
		cacheStable = current == cacheVersion
		if cacheStable {
			cached = cache.get(cacheVersion, now, r.ProtocolVersion)
		} else {
			cache.clear()
		}
	}
	if cached != nil {
		out.Node, out.Rules, out.TunnelLinks, out.EgressRules = cached.Node, cached.Rules, cached.TunnelLinks, cached.EgressRules
	} else {
		rows, e = tx.Query(ctx, nodeIngressRulesSQL, nodeID, pb.MultiIngressVersion)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			v := &pb.Rule{}
			var targets, trusted, sni, alpn, origin []byte
			if e = rows.Scan(&v.Id, &v.UserId, &v.ListenHost, &v.ListenPort, &v.TargetHost, &v.TargetPort, &v.Enabled, &targets, &v.Balance, &v.SpeedBps, &v.IpLimit, &v.ConnectionLimit, &v.ProxyAccept, &v.ProxySend, &trusted, &v.EgressNodeId, &v.TunnelHost, &v.TunnelPort, &v.TunnelToken, &v.TunnelProtocol, &v.QuotaEpoch, &v.Protocol, &v.TlsInboundId, &sni, &alpn, &origin, &v.EgressGroupId); e != nil {
				rows.Close()
				return nil, e
			}
			if e = json.Unmarshal(targets, &v.Targets); e != nil {
				rows.Close()
				return nil, e
			}
			if e = json.Unmarshal(trusted, &v.ProxyTrustedCidrs); e != nil {
				rows.Close()
				return nil, e
			}
			var originConfig tlsinbound.OriginTLS
			if e = json.Unmarshal(sni, &v.SniNames); e == nil {
				e = json.Unmarshal(alpn, &v.TlsAlpn)
			}
			if e == nil {
				e = json.Unmarshal(origin, &originConfig)
			}
			if e != nil {
				rows.Close()
				return nil, e
			}
			v.OriginTls = &pb.OriginTLSConfig{Enabled: originConfig.Enabled, ServerName: originConfig.ServerName, RootCa: originConfig.RootCA, Alpn: originConfig.ALPN}
			if v.TlsInboundId != 0 && r.ProtocolVersion < 21 || originConfig.Enabled && r.ProtocolVersion < 20 {
				v.Enabled = false
			}
			v.ProxyTrustedCidrs = settings.ProxyTrustedCIDRs
			if v.ProxyAccept != "off" && len(settings.ProxyTrustedCIDRs) == 0 {
				v.Enabled = false
			}
			v.IngressNodeId = nodeID
			if incremental {
				v.QuotaEpoch = 0
			}
			// Older Agents cannot detect both PROXY header versions. Keep other rules
			// and the update channel usable, but never downgrade an enabled receiver.
			if v.ProxyAccept == "auto" && r.ProtocolVersion < 10 {
				v.Enabled = false
			}
			if v.EgressNodeId != 0 && (v.TunnelHost == "" || v.TunnelToken == "" || v.TunnelPort == 0) {
				v.Enabled = false
			}
			if v.Protocol != "tcp" && r.ProtocolVersion < 16 {
				v.Enabled = false
			}
			out.Rules = append(out.Rules, v)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, e
		}
		if out.Node.TunnelExitEnabled {
			rows, e = tx.Query(ctx, `SELECT l.ingress_node_id,l.token FROM node_tunnel_links l JOIN nodes ingress ON ingress.id=l.ingress_node_id AND ingress.ingress_enabled WHERE l.egress_node_id=$1 ORDER BY l.ingress_node_id`, nodeID)
			if e != nil {
				return nil, e
			}
			for rows.Next() {
				v := &pb.TunnelLink{}
				if e = rows.Scan(&v.IngressNodeId, &v.Token); e != nil {
					rows.Close()
					return nil, e
				}
				out.TunnelLinks = append(out.TunnelLinks, v)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, e
			}
			rows, e = tx.Query(ctx, nodeEgressRulesSQL, nodeID, r.ProtocolVersion, pb.MultiIngressVersion)
			if e != nil {
				return nil, e
			}
			for rows.Next() {
				v := &pb.EgressRule{}
				var targets []byte
				if e = rows.Scan(&v.RuleId, &v.IngressNodeId, &targets, &v.UserId, &v.QuotaEpoch, &v.ExpiresUnix, &v.Protocol); e != nil {
					rows.Close()
					return nil, e
				}
				if e = json.Unmarshal(targets, &v.Targets); e != nil {
					rows.Close()
					return nil, e
				}
				if v.Protocol != "tcp" && r.ProtocolVersion < 16 {
					continue
				}
				out.EgressRules = append(out.EgressRules, v)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, e
			}
		}
		if e = appendTLSInboundControl(ctx, tx, nodeID, out); e != nil {
			return nil, e
		}
		for _, rule := range out.Rules {
			if out.Node.TlsInboundOnly && rule.Protocol == "tcp" && rule.TlsInboundId == 0 {
				rule.Enabled = false
			}
		}
		originalRuleCount := len(out.Rules)
		groupDrafts, groupErr := appendGroupDrafts(ctx, tx, out)
		if groupErr != nil {
			return nil, groupErr
		}
		if e = appendTLSControl(ctx, tx, nodeID, out); e != nil {
			return nil, e
		}
		if e = appendRandomControl(ctx, tx, nodeID, out); e != nil {
			return nil, e
		}
		// Legacy agents terminate TLS. Do not send them shared listener resources.
		if e = appendBrutalControl(ctx, tx, r.ProtocolVersion, out); e != nil {
			return nil, e
		}
		if e = appendMuxControl(ctx, tx, r.ProtocolVersion, out); e != nil {
			return nil, e
		}
		if r.ProtocolVersion < 21 {
			out.Node.TlsInbounds = nil
		}

		// Resolve all distinct exit capabilities in one round trip. Group rules may
		// expand into many drafts, so querying once per exit adds work every heartbeat.
		tlsVersions := map[int64]int{}
		var exitNodeIDs []int64
		for _, rule := range out.Rules {
			if rule.EgressNodeId != 0 {
				if _, exists := tlsVersions[rule.EgressNodeId]; !exists {
					tlsVersions[rule.EgressNodeId] = 0
					exitNodeIDs = append(exitNodeIDs, rule.EgressNodeId)
				}
			}
		}
		if len(exitNodeIDs) > 0 {
			rows, e = tx.Query(ctx, "SELECT id,protocol_version FROM nodes WHERE id=ANY($1::bigint[])", exitNodeIDs)
			if e != nil {
				return nil, e
			}
			found := 0
			for rows.Next() {
				var id int64
				var version int
				if e = rows.Scan(&id, &version); e != nil {
					rows.Close()
					return nil, e
				}
				tlsVersions[id] = version
				found++
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, e
			}
			if found != len(exitNodeIDs) {
				return nil, pgx.ErrNoRows
			}
		}
		for _, rule := range out.Rules {
			if rule.EgressNodeId != 0 {
				version := tlsVersions[rule.EgressNodeId]
				if rule.Protocol != "tcp" && version < 16 {
					rule.Enabled = false
				}
				if !encryptedRuleSupported(rule, r.ProtocolVersion, int32(version)) {
					rule.Enabled = false
				}
				if rule.TunnelProtocol == "tls_tcp" && rule.Tls.GetPaddingEnabled() && (r.ProtocolVersion < 23 || version < 23) {
					rule.Enabled = false
				}
				if rule.TunnelProtocol == "tls_h3" && rule.Tls.GetQuicPadding().GetEnabled() && (r.ProtocolVersion < 29 || version < 29) {
					rule.Enabled = false
				}
				if rule.Tls != nil {
					rule.Tls.SequenceAuth = r.ProtocolVersion >= 14 && version >= 14
				}
				if len(settings.TargetDenyCIDRs) > 0 && version < 14 {
					rule.Enabled = false
				}
				if r.ProtocolVersion < int32(tunnel.MinimumVersion(rule.TunnelProtocol)) || version < tunnel.MinimumVersion(rule.TunnelProtocol) {
					rule.Enabled = false
				}
			}
		}
		finishGroupDrafts(out, groupDrafts, r.ProtocolVersion, originalRuleCount)
		if r.ProtocolVersion < pb.EncryptedTunnelVersion && encryptedWireRequired(out.Node.TunnelProtocol, out.Node.Tls.GetPaddingEnabled(), out.Node.Mux.GetEnabled()) {
			out.Node.TunnelExitEnabled = false
			out.TunnelLinks = nil
			out.EgressRules = nil
		}
		if out.Node.TunnelProtocol == "tls_tcp" && out.Node.Tls.GetPaddingEnabled() && r.ProtocolVersion < 23 {
			out.Node.TunnelExitEnabled = false
		}
		if out.Node.TunnelProtocol == "tls_h3" && out.Node.Tls.GetQuicPadding().GetEnabled() && r.ProtocolVersion < 29 {
			out.Node.TunnelExitEnabled = false
			out.TunnelLinks = nil
			out.EgressRules = nil
		}
		if out.Node.TunnelExitEnabled && (tunnel.UDP(out.Node.TunnelProtocol) || tunnel.Random(out.Node.TunnelProtocol) || tunnel.H3(out.Node.TunnelProtocol)) && r.ProtocolVersion < int32(tunnel.MinimumVersion(out.Node.TunnelProtocol)) {
			out.Node.TunnelExitEnabled = false
			out.TunnelLinks = nil
			out.EgressRules = nil
		}
		if out.Node.TunnelExitEnabled && (out.Node.TunnelProtocol == "tls_tcp" || out.Node.TunnelProtocol == "plain_h2") && r.ProtocolVersion < 13 {
			out.Node.TunnelExitEnabled = false
			out.TunnelLinks = nil
			out.EgressRules = nil
		}
		// Older agents cannot enforce target ACLs; retain probe/update control, fail forwarding closed.
		if len(settings.TargetDenyCIDRs) > 0 && r.ProtocolVersion < 14 {
			out.Node.Enabled = false
			out.Node.TunnelExitEnabled = false
			for _, rule := range out.Rules {
				rule.Enabled = false
			}
			out.EgressRules = nil
			out.TunnelLinks = nil
		}
		if cacheStable {
			cacheExpiry, e = staticConfigNextExpiry(ctx, tx)
			if e != nil {
				return nil, e
			}
			var after staticConfigVersion
			after, _, e = readStaticConfigVersion(ctx, tx)
			if e != nil {
				return nil, e
			}
			if after == cacheVersion && proto.Size(staticSnapshot(out)) <= maxStaticCacheEntryBytes {
				// Metering below mutates rules and peers. Serialize before that
				// mutation and keep only bounded wire bytes in the cache.
				cacheCandidate, e = proto.Marshal(staticSnapshot(out))
				if e != nil {
					return nil, e
				}
			}
		}
	}
	// Pause is a per-member overlay, never part of the shared static snapshot.
	if e = applyIngressPauses(ctx, tx, nodeID, r.Error == "", out); e != nil {
		return nil, e
	}
	if e = appendMeteringControl(ctx, tx, nodeID, r.ProtocolVersion, out); e != nil {
		return nil, e
	}
	if incremental {
		if e = appendBillingRoutes(ctx, tx, nodeID, out.Rules); e != nil {
			return nil, e
		}
	}
	if e = appendIPRecoveryControl(ctx, tx, nodeID, out); e != nil {
		return nil, e
	}
	if e = appendDDNSControl(ctx, tx, nodeID, out); e != nil {
		return nil, e
	}
	if incremental {
		if config := out.Node.IpRecovery; config != nil {
			out.Node.IpRecovery = &pb.IPRecoveryConfig{Enabled: config.Enabled, Generation: config.Generation, TargetIp: config.TargetIp}
		}
		if e = acceptRecoveryObservation(ctx, tx, nodeID, r.IpRecoveryStatus); e != nil {
			return nil, e
		}
		if r.ProtocolVersion >= pb.MultiDDNSVersion {
			for _, report := range r.DdnsReports {
				if report.GetTaskId() > 0 {
					if e = acceptDDNSObservation(ctx, tx, nodeID, report); e != nil {
						return nil, e
					}
				}
			}
		}
		if e = acceptDDNSObservation(ctx, tx, nodeID, r.DdnsStatus); e != nil {
			return nil, e
		}
		if out.Node.IpRecovery.GetEnabled() {
			if e = tx.QueryRow(ctx, `SELECT COALESCE((durable->>'last_changed_unix')::bigint,0)
 FROM node_ip_recovery WHERE node_id=$1`, nodeID).Scan(&out.Node.RefreshAddressesUnix); e != nil {
				return nil, e
			}
		}
	} else {
		if e = acceptIPRecoveryReport(ctx, tx, nodeID, r.IpRecoveryStatus); e != nil {
			return nil, e
		}
		if e = acceptDDNSReport(ctx, tx, nodeID, r.DdnsStatus); e != nil {
			return nil, e
		}
	}
	if e = acceptPublicIPReport(ctx, tx, nodeID, r.PublicIp, settings); e != nil {
		return nil, e
	}
	if e = updateControl(ctx, tx, nodeID, r, out); e != nil {
		return nil, e
	}
	if !incremental {
		if e = appendStateRestore(ctx, tx, nodeID, r, out); e != nil {
			return nil, e
		}
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, e
	}
	if cache != nil && r.SupportsConfigDelta {
		s.Server.staticCacheBudget.maybeCompact(s.Server.Pool, cacheVersion.count)
	}
	if cacheCandidate != nil {
		cache.put(cacheVersion, cacheBuiltAt, cacheExpiry, r.ProtocolVersion, cacheCandidate)
	}
	return out, nil
}
func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

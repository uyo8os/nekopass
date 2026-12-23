package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/nekopass/nekopass/internal/handshakereplay"
	pb "github.com/nekopass/nekopass/internal/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func Run(ctx context.Context, e *Engine, server, token string) error {
	if token == "" || server == "" {
		return errors.New("server and node token required")
	}
	target, transport, err := controlEndpoint(server)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(transport), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20), grpc.MaxCallSendMsgSize(16<<20)))
	if err != nil {
		return err
	}
	defer conn.Close()
	client := pb.NewControlClient(conn)
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token))
	defer cancel()
	e.mu.Lock()
	e.replay = &sharedHandshakeClaims{ctx: ctx, client: client, local: handshakereplay.NewMemory()}
	e.mu.Unlock()
	usageErrors := make(chan error, 1)
	go func() {
		if err := e.sendTraffic(ctx, client); err != nil {
			usageErrors <- err
			cancel()
		}
	}()
	go e.collectProbe(ctx)
	for ctx.Err() == nil {
		err = runSession(ctx, e, client, server)
		if status.Code(err) == codes.Unauthenticated {
			e.Close()
			return errors.New("node token rejected by the panel; forwarding stopped")
		}
		if ctx.Err() != nil {
			break
		}
		slog.Warn("control connection interrupted; keeping last received forwarding configuration", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	select {
	case err := <-usageErrors:
		e.Close()
		return err
	default:
	}
	return nil
}
func runSession(parent context.Context, e *Engine, client pb.ControlClient, server string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stream, err := client.Connect(ctx)
	if err != nil {
		return err
	}
	diagnostics := newDiagnosticSession(ctx, e)
	// A reconnect always negotiates a fresh static configuration.
	var configs streamConfigCache
	// Each stream exchange acknowledges the previous observations. On reconnect
	// the first report includes all current samples, including any missed reply.
	var sent map[int64]*pb.DDNSStatus
	previews := make(chan *pb.DDNSPreviewResult, 1)
	pingResults := make(chan *pb.RuleDiagnosticResult, 1)
	for {
		report, err := e.Report()
		if err != nil {
			return err
		}
		report.DiagnosticResults = diagnostics.results()
		report.SupportsConfigDelta = true
		// Apply reports listener and tunnel failures through Error rather than its
		// return value. Do not acknowledge a configuration until it is healthy;
		// requesting a full frame also preserves the existing retry behavior.
		report.AppliedConfigToken = configs.appliedToken(report.Error)
		select {
		case report.RuleDiagnostic = <-pingResults:
		default:
		}
		select {
		case report.DdnsPreview = <-previews:
		default:
		}
		if len(report.DdnsReports) > 0 || len(sent) > 0 {
			next := make(map[int64]*pb.DDNSStatus, len(report.DdnsReports))
			changed := report.DdnsReports[:0]
			for _, s := range report.DdnsReports {
				next[s.TaskId] = s
				if sent[s.TaskId] != s {
					changed = append(changed, s)
				}
			}
			report.DdnsReports = changed
			sent = next
		}
		// Cancel an unresponsive stream rather than trusting TCP keepalive indefinitely.
		watchdog := time.AfterFunc(8*time.Second, cancel)
		if err = stream.Send(report); err != nil {
			watchdog.Stop()
			return err
		}
		diagnostics.sent(report.DiagnosticResults)
		config, err := stream.Recv()
		watchdog.Stop()
		if err != nil {
			return err
		}
		config, token, static, err := configs.materialize(config)
		if err != nil {
			return err
		}
		tasks := config.DiagnosticTasks
		config.DiagnosticTasks = nil // Schedule ephemeral tasks separately from the forwarding configuration.
		if err = e.Apply(config); err != nil {
			return err
		}
		configs.token, configs.static = token, static
		diagnostics.schedule(config, tasks)
		if task := config.DdnsPreview; task != nil {
			e.previewDDNS(ctx, task, previews)
		}
		if task := config.RuleDiagnostic; task != nil {
			e.startRuleDiagnostic(ctx, task, server, pingResults)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// streamConfigCache only records a configuration once Apply has succeeded.
// The dynamic fields in every response (especially user quota, usage ACKs,
// restore, diagnostic tasks and update requests) always come from that response.
type streamConfigCache struct {
	token  string
	static *pb.ControlMessage
}

func (cache *streamConfigCache) appliedToken(syncError string) string {
	if syncError != "" {
		return ""
	}
	return cache.token
}

func (cache *streamConfigCache) materialize(in *pb.ControlMessage) (*pb.ControlMessage, string, *pb.ControlMessage, error) {
	if in == nil {
		return nil, "", nil, errors.New("empty control response")
	}
	token := in.ConfigToken
	var static *pb.ControlMessage
	if in.ConfigUnchanged {
		if token == "" || token != cache.token || cache.static == nil {
			return nil, "", nil, errors.New("configuration delta has no matching applied configuration")
		}
		if in.Node != nil || len(in.Rules) != 0 || len(in.TunnelLinks) != 0 || len(in.EgressRules) != 0 {
			return nil, "", nil, errors.New("configuration delta contains static fields")
		}
		static = cache.static
		copy := proto.Clone(static).(*pb.ControlMessage)
		in.Node, in.Rules, in.TunnelLinks, in.EgressRules = copy.Node, copy.Rules, copy.TunnelLinks, copy.EgressRules
	} else if token != "" {
		static = proto.Clone(&pb.ControlMessage{Node: in.Node, Rules: in.Rules, TunnelLinks: in.TunnelLinks, EgressRules: in.EgressRules}).(*pb.ControlMessage)
	}
	// Keep session-specific transport metadata out of the applied configuration.
	in.ConfigToken = ""
	in.ConfigUnchanged = false
	return in, token, static, nil
}

func (e *Engine) sendTraffic(ctx context.Context, client pb.ControlClient) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var lastWarning time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		for range e.usage.batchCount() {
			batch := e.usage.next()
			if batch == nil || ctx.Err() != nil {
				break
			}
			request, cancel := context.WithTimeout(ctx, 8*time.Second)
			receipt, err := client.ReportTraffic(request, batch)
			cancel()
			if status.Code(err) == codes.Unauthenticated {
				return errors.New("node token rejected by the panel; forwarding stopped")
			}
			if err != nil || !e.usage.acknowledge(receipt) {
				if ctx.Err() == nil && time.Since(lastWarning) >= 30*time.Second {
					slog.Warn("traffic batch not acknowledged; will retry", "error", err)
					lastWarning = time.Now()
				}
				break
			}
		}
	}
}

type sharedHandshakeClaims struct {
	ctx        context.Context
	client     pb.ControlClient
	local      *handshakereplay.Memory
	retryAfter atomic.Int64
}

func (s *sharedHandshakeClaims) Claim(digest [32]byte, expires int64) (bool, error) {
	if err := s.ctx.Err(); err != nil {
		return false, err
	}
	claimed, err := s.local.Claim(digest, expires)
	if err != nil || !claimed {
		return claimed, err
	}
	if time.Now().UnixNano() < s.retryAfter.Load() {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Second)
	defer cancel()
	reply, err := s.client.ClaimHandshake(ctx, &pb.HandshakeClaim{Digest: digest[:], ExpiresUnix: expires})
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unknown:
		// A running node continues using its replay window while the panel is unreachable.
		s.retryAfter.Store(time.Now().Add(time.Second).UnixNano())
		return true, nil
	}
	return reply.GetClaimed(), err
}

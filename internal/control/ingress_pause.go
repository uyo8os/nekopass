package control

import (
	"context"
	"errors"
	"math"
	"net/http"

	"github.com/jackc/pgx/v5"
	pb "github.com/nekopass/nekopass/internal/protocol"
)

type assistPauseConfig struct {
	Enabled       bool    `json:"enabled"`
	Mode          string  `json:"mode"`
	WindowMinutes int64   `json:"window_minutes"`
	BandwidthMbps float64 `json:"bandwidth_mbps"`
	HighPercent   float64 `json:"high_percent"`
	TrafficGB     float64 `json:"traffic_gb"`
	PauseSeconds  int64   `json:"pause_seconds"`
}

func (c assistPauseConfig) validate() error {
	if c.WindowMinutes < 1 || c.WindowMinutes > 1440 || c.PauseSeconds < 1 || c.PauseSeconds > 3600 {
		return errors.New("滑动窗口须为 1–1440 分钟，暂停时间须为 1–3600 秒")
	}
	valid := func(x, scale, limit float64) bool {
		return x >= 1/scale && x <= limit && math.Round(x*scale)/scale == x
	}
	switch c.Mode {
	case "bandwidth":
		if !valid(c.BandwidthMbps, 1000, 1000000) || !valid(c.HighPercent, 100, 100) {
			return errors.New("带宽须为 0.001–1000000 Mbps，最多三位小数。时间占比须为 0.01–100%，最多两位小数")
		}
	case "traffic":
		if !valid(c.TrafficGB, 1000, 1000000) {
			return errors.New("流量须为 0.001–1000000 GB，最多三位小数")
		}
	default:
		return errors.New("请选择辅助暂停触发方式")
	}
	return nil
}

// Both report paths supply deduplicated, unweighted application bytes. Multiple
// paths, machines and reports in a second share one member bucket.
const recordPauseSamplesSQL = `recorded AS (
 INSERT INTO ingress_pause_samples(node_id,group_id,second_at,bytes)
 SELECT $1::bigint,d.group_id,d.second_at,sum(d.bytes)::bigint
 FROM samples d JOIN ingress_pause_state s ON s.node_id=$1 AND s.group_id=d.group_id
 WHERE s.pause_until=0 AND s.started>0 AND d.second_at>=s.started
 AND d.second_at>=floor(extract(epoch FROM now()))::bigint-86400
 GROUP BY d.group_id,d.second_at ORDER BY d.group_id,d.second_at
 ON CONFLICT(node_id,group_id,second_at) DO UPDATE SET bytes=ingress_pause_samples.bytes+excluded.bytes
)`

type ingressPause struct {
	Group, Started, Sampled, WindowBytes, HighSeconds, Bandwidth, LastTrigger, Until int64
	Recovering                                                                       bool
	Policy                                                                           assistPauseConfig
}

func (s ingressPause) triggered() bool {
	c := s.Policy
	if c.Mode == "traffic" {
		// Convert milli-GB to bytes before the strict comparison.
		return s.WindowBytes > int64(math.Round(c.TrafficGB*1000))*1000000
	}
	// The denominator is always the configured window, including during warmup.
	seconds := c.WindowMinutes * 60
	return s.HighSeconds*10000 >= seconds*int64(math.Round(c.HighPercent*100))
}

// Read only expired and new/changed buckets, not a full day every heartbeat.
// A late report can take an already observed second over the threshold once.
const slidePauseWindowSQL = `WITH expired AS (
 DELETE FROM ingress_pause_samples WHERE node_id=$1 AND group_id=$2 AND second_at<$3
 RETURNING counted
), pending AS MATERIALIZED (
 SELECT second_at,bytes,counted FROM ingress_pause_samples
 WHERE node_id=$1 AND group_id=$2 AND second_at BETWEEN $3 AND $4 AND bytes<>counted FOR UPDATE
), applied AS (
 UPDATE ingress_pause_samples b SET counted=p.bytes FROM pending p
 WHERE b.node_id=$1 AND b.group_id=$2 AND b.second_at=p.second_at
 RETURNING p.bytes,p.counted
)
SELECT coalesce(sum(bytes-counted),0)::bigint-(SELECT coalesce(sum(counted),0)::bigint FROM expired),
 count(*) FILTER(WHERE counted<$5 AND bytes>=$5)-(SELECT count(*) FROM expired WHERE counted>=$5),
 coalesce((SELECT bytes FROM ingress_pause_samples WHERE node_id=$1 AND group_id=$2 AND second_at=$6),0)
 FROM applied`

func (s *ingressPause) advance(ctx context.Context, tx pgx.Tx, node, now int64, healthy bool) error {
	if s.Until > now {
		return nil
	}
	if s.Until != 0 || s.Started == 0 {
		if s.Until != 0 {
			if _, err := tx.Exec(ctx, "DELETE FROM ingress_pause_samples WHERE node_id=$1 AND group_id=$2", node, s.Group); err != nil {
				return err
			}
			s.Recovering = true
		}
		s.Started, s.Until, s.WindowBytes, s.HighSeconds, s.Bandwidth = now, 0, 0, 0, 0
	} else {
		if s.Recovering && healthy && now > s.Sampled {
			s.Recovering = false
		}
		// Bandwidth samples must represent complete seconds. A volume limit
		// also includes bytes already received in the current second.
		end := now - 1
		if s.Policy.Mode == "traffic" {
			end = now
		}
		first := max(s.Started, end-s.Policy.WindowMinutes*60+1)
		threshold := int64(math.Round(s.Policy.BandwidthMbps*1000)) * 125
		if s.Policy.Mode == "traffic" {
			threshold = math.MaxInt64
		}
		var delta, high int64
		if err := tx.QueryRow(ctx, slidePauseWindowSQL, node, s.Group, first, end, threshold, now-1).Scan(&delta, &high, &s.Bandwidth); err != nil {
			return err
		}
		s.WindowBytes += delta
		s.HighSeconds += high
		if s.triggered() {
			s.LastTrigger, s.Until, s.Recovering = now, now+s.Policy.PauseSeconds, false
		}
	}
	s.Sampled = now
	_, err := tx.Exec(ctx, `UPDATE ingress_pause_state SET started=$3,sampled=$4,window_bytes=$5,high_seconds=$6,
 bytes_per_second=$7,last_trigger=$8,pause_until=$9,recovering=$10 WHERE node_id=$1 AND group_id=$2`,
		node, s.Group, s.Started, s.Sampled, s.WindowBytes, s.HighSeconds, s.Bandwidth, s.LastTrigger, s.Until, s.Recovering)
	return err
}

func applyIngressPauses(ctx context.Context, tx pgx.Tx, node int64, healthy bool, out *pb.ControlMessage) error {
	rows, err := tx.Query(ctx, `SELECT s.group_id,s.started,s.sampled,s.window_bytes,s.high_seconds,s.bytes_per_second,
 s.last_trigger,s.pause_until,s.recovering,g.assist_pause,floor(extract(epoch FROM statement_timestamp()))::bigint
 FROM ingress_pause_state s JOIN node_groups g ON g.id=s.group_id
 JOIN nodes n ON n.id=s.node_id WHERE s.node_id=$1 AND n.enabled AND n.ingress_enabled
 ORDER BY s.group_id FOR NO KEY UPDATE OF s`, node)
	if err != nil {
		return err
	}
	var now int64
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ingressPause, error) {
		var s ingressPause
		err := row.Scan(&s.Group, &s.Started, &s.Sampled, &s.WindowBytes, &s.HighSeconds, &s.Bandwidth, &s.LastTrigger, &s.Until, &s.Recovering, &s.Policy, &now)
		return s, err
	})
	if err != nil {
		return err
	}
	var paused []int64
	for _, s := range states {
		if err = s.advance(ctx, tx, node, max(now, s.Sampled), healthy); err != nil {
			return err
		}
		if s.Until != 0 {
			paused = append(paused, s.Group)
		}
	}
	if len(paused) == 0 || len(out.Rules) == 0 {
		return nil
	}
	rows, err = tx.Query(ctx, "SELECT id FROM rules WHERE ingress_group_id=ANY($1::bigint[])", paused)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	blocked := make(map[int64]bool, len(ids))
	for _, id := range ids {
		blocked[id] = true
	}
	for _, r := range out.Rules {
		if blocked[r.Id] {
			r.Enabled = false
		}
	}
	return nil
}

func (s *Server) nodeGroupAssist(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	id, ok := resourceID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var name string
	var policy assistPauseConfig
	err := s.Pool.QueryRow(ctx, `SELECT name,assist_pause FROM node_groups WHERE id=$1 AND group_type='ingress'`, id).Scan(&name, &policy)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !policy.Enabled {
		fail(w, 404, "入口组不存在或未开启辅助暂停")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT n.id,n.name,n.enabled,n.ingress_enabled,g.enabled AS group_enabled,
 coalesce(n.last_seen>now()-interval '12 seconds',false) AS online,
 CASE WHEN s.pause_until>0 THEN 'applying' WHEN s.recovering THEN 'recovering' ELSE 'observing' END AS phase,
 least(coalesce(s.sampled-s.started,0),$2::bigint) AS observed_seconds,coalesce(s.window_bytes,0) AS window_bytes,
 coalesce(s.bytes_per_second,0) AS bytes_per_second,coalesce(s.high_seconds,0) AS high_seconds,
 nullif(s.last_trigger,0) AS last_trigger,greatest(0,s.pause_until-floor(extract(epoch FROM now()))::bigint) AS remaining_seconds
 FROM node_group_members m JOIN nodes n ON n.id=m.node_id JOIN node_groups g ON g.id=m.group_id
 LEFT JOIN ingress_pause_state s ON s.node_id=m.node_id AND s.group_id=m.group_id
 WHERE m.group_id=$1 ORDER BY n.sort_order NULLS LAST,n.id`, id, policy.WindowMinutes*60)
	if err != nil {
		s.dbError(w, err)
		return
	}
	members, err := pgx.CollectRows(rows, pgx.RowToMap)
	if err != nil {
		s.dbError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "name": name, "assist_pause": policy, "members": members})
}

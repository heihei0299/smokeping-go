package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

var (
	// ErrSeriesNotFound means a series key is not registered.
	ErrSeriesNotFound = errors.New("series not found")
)

// RegisterAssignments installs the active configuration's series. Previously
// active series that are absent are retired but kept for their history.
func (s *Store) RegisterAssignments(ctx context.Context, assignments []model.Assignment) error {
	if len(assignments) == 0 {
		return errors.New("storage: no assignments to register")
	}
	seen := make(map[string]model.Assignment, len(assignments))
	ordered := make([]model.Assignment, 0, len(assignments))
	for _, a := range assignments {
		if a.SeriesKey == "" || a.TargetID == "" || a.ProbeName == "" || a.Host == "" {
			return errors.New("storage: assignment has incomplete identity")
		}
		if _, ok := seen[a.SeriesKey]; ok {
			continue
		}
		seen[a.SeriesKey] = a
		ordered = append(ordered, a)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].SeriesKey < ordered[j].SeriesKey })

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin series registration: %w", err)
	}
	defer tx.Rollback()
	now := s.now().UTC().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE series SET retired_at=? WHERE retired_at=0`, now); err != nil {
		return fmt.Errorf("storage: retire series: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO series(series_key,target_id,target_title,group_name,probe_name,agent_id,host,
			probe_type,port,mode,family,created_at,retired_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0)
		ON CONFLICT(series_key) DO UPDATE SET
			target_title=excluded.target_title,
			group_name=excluded.group_name,
			retired_at=0
		RETURNING id`)
	if err != nil {
		return fmt.Errorf("storage: prepare series upsert: %w", err)
	}
	defer stmt.Close()
	newCache := make(map[string]seriesRef, len(s.cache)+len(ordered))
	for k, v := range s.cache {
		newCache[k] = v
	}
	for _, a := range ordered {
		mode := a.Probe.Mode
		if mode == "" {
			mode = ""
		}
		var id int64
		err := stmt.QueryRowContext(ctx,
			a.SeriesKey, a.TargetID, a.TargetTitle, a.Group, a.ProbeName, a.AgentID,
			a.Host, a.Probe.Type, a.Probe.Port, mode, a.Probe.Family, now,
		).Scan(&id)
		if err != nil {
			return fmt.Errorf("storage: register series %q: %w", a.TargetID+"/"+a.ProbeName, err)
		}
		newCache[a.SeriesKey] = seriesRef{id: id, agentID: a.AgentID}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit series registration: %w", err)
	}
	s.cache = newCache
	return nil
}

// LookupSeries returns the metadata of any registered series, including
// retired series retained for recent historical uploads.
func (s *Store) LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, series_key, target_id, probe_name, agent_id, host, probe_type,
			port, mode, family, target_title, group_name, created_at, retired_at
		FROM series WHERE series_key=?`, key)
	return scanSeries(row.Scan)
}

// LookupSeriesMany resolves several series keys with one query. Missing keys
// are absent from the returned map; callers that need per-key errors can
// check membership. The order of keys is otherwise preserved by the caller.
func (s *Store) LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	out := make(map[string]model.SeriesMeta, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(keys))
	unique := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	if len(unique) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
	for _, key := range unique {
		args = append(args, key)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, series_key, target_id, probe_name, agent_id, host, probe_type,
			port, mode, family, target_title, group_name, created_at, retired_at
		FROM series WHERE series_key IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: lookup series batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		meta, err := scanSeries(rows.Scan)
		if err != nil {
			return nil, err
		}
		out[meta.Key] = meta
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate series batch: %w", err)
	}
	return out, nil
}

type scanner func(dest ...any) error

func scanSeries(scan scanner) (model.SeriesMeta, error) {
	var m model.SeriesMeta
	var created, retired int64
	err := scan(&m.ID, &m.Key, &m.TargetID, &m.ProbeName, &m.AgentID, &m.Host,
		&m.ProbeType, &m.Port, &m.Mode, &m.Family, &m.TargetTitle, &m.Group,
		&created, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrSeriesNotFound
	}
	if err != nil {
		return m, fmt.Errorf("storage: scan series: %w", err)
	}
	m.CreatedAt = time.Unix(created, 0).UTC()
	if retired > 0 {
		m.RetiredAt = time.Unix(retired, 0).UTC()
	}
	return m, nil
}

// SeriesStatus is a series and its most recent stored observation.
type SeriesStatus = model.SeriesStatus

// ListSeriesStatuses returns active (or all) series with their latest
// observation. When raw rounds have expired but rollups remain, the newest
// rollup bucket is surfaced as an aggregate observation (LatestAggregate=true)
// so the UI keeps showing the last known status instead of no data.
func (s *Store) ListSeriesStatuses(ctx context.Context, includeRetired bool) ([]SeriesStatus, error) {
	return s.listSeriesStatuses(ctx, includeRetired, "")
}

// ListSeriesStatusesForTarget is the target-scoped version used by the
// detail page so it does not load every series in the deployment.
func (s *Store) ListSeriesStatusesForTarget(ctx context.Context, targetID string, includeRetired bool) ([]SeriesStatus, error) {
	return s.listSeriesStatuses(ctx, includeRetired, targetID)
}

func (s *Store) listSeriesStatuses(ctx context.Context, includeRetired bool, targetID string) ([]SeriesStatus, error) {
	query := `
		SELECT s.id, s.series_key, s.target_id, s.probe_name, s.agent_id, s.host,
			s.probe_type, s.port, s.mode, s.family, s.target_title, s.group_name,
			s.created_at, s.retired_at,
			r.scheduled_at, r.received_at, r.sent, r.recv, r.rtt_min_us,
			r.rtt_median_us, r.rtt_avg_us, r.rtt_max_us, r.rtt_stddev_us,
			r.error, r.duration_ms, r.resolved,
			r5.bucket, r5.sent_sum, r5.recv_sum, r5.min_us, r5.max_us,
			r5.weighted_avg_sum_us, r5.median_sum_us, r5.valid_rounds,
			r1.bucket, r1.sent_sum, r1.recv_sum, r1.min_us, r1.max_us,
			r1.weighted_avg_sum_us, r1.median_sum_us, r1.valid_rounds
		FROM series s
		LEFT JOIN rounds r ON r.series_id=s.id AND r.scheduled_at=(
			SELECT MAX(scheduled_at) FROM rounds WHERE series_id=s.id
		)
		LEFT JOIN rollup_5m r5 ON r5.series_id=s.id AND r5.bucket=(
			SELECT MAX(bucket) FROM rollup_5m WHERE series_id=s.id
		)
		LEFT JOIN rollup_1h r1 ON r1.series_id=s.id AND r1.bucket=(
			SELECT MAX(bucket) FROM rollup_1h WHERE series_id=s.id
		)`
	var conds []string
	var args []any
	if !includeRetired {
		conds = append(conds, `s.retired_at=0`)
	}
	if targetID != "" {
		conds = append(conds, `s.target_id=?`)
		args = append(args, targetID)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY s.group_name, s.target_id, s.probe_name, s.series_key`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list series: %w", err)
	}
	defer rows.Close()
	out := make([]SeriesStatus, 0)
	for rows.Next() {
		var st SeriesStatus
		var created, retired int64
		var scheduled, received sql.NullInt64
		var sent, recv sql.NullInt64
		var minUS, medianUS, avgUS, maxUS, stddevUS sql.NullFloat64
		var roundErr, resolved sql.NullString
		var duration sql.NullInt64
		var r5, r1 rollupRow
		err := rows.Scan(
			&st.Meta.ID, &st.Meta.Key, &st.Meta.TargetID, &st.Meta.ProbeName,
			&st.Meta.AgentID, &st.Meta.Host, &st.Meta.ProbeType, &st.Meta.Port,
			&st.Meta.Mode, &st.Meta.Family, &st.Meta.TargetTitle, &st.Meta.Group,
			&created, &retired, &scheduled, &received, &sent, &recv,
			&minUS, &medianUS, &avgUS, &maxUS, &stddevUS, &roundErr,
			&duration, &resolved,
			&r5.bucket, &r5.sent, &r5.recv, &r5.minUS, &r5.maxUS,
			&r5.wAvg, &r5.medSum, &r5.valid,
			&r1.bucket, &r1.sent, &r1.recv, &r1.minUS, &r1.maxUS,
			&r1.wAvg, &r1.medSum, &r1.valid,
		)
		if err != nil {
			return nil, fmt.Errorf("storage: scan series status: %w", err)
		}
		st.Meta.CreatedAt = time.Unix(created, 0).UTC()
		if retired > 0 {
			st.Meta.RetiredAt = time.Unix(retired, 0).UTC()
		}
		latestTS := int64(-1 << 62)
		if scheduled.Valid {
			st.Latest = &model.Round{
				SeriesKey:   st.Meta.Key,
				ScheduledAt: time.Unix(scheduled.Int64, 0).UTC(),
				ReceivedAt:  time.Unix(received.Int64, 0).UTC(),
				Sent:        int(sent.Int64),
				Received:    int(recv.Int64),
				RTTMinUS:    minUS.Float64,
				RTTMedianUS: medianUS.Float64,
				RTTAvgUS:    avgUS.Float64,
				RTTMaxUS:    maxUS.Float64,
				RTTStddevUS: stddevUS.Float64,
				Error:       roundErr.String,
				DurationMS:  duration.Int64,
				Resolved:    resolved.String,
			}
			st.LatestAggregate = false
			latestTS = scheduled.Int64
		}
		// Prefer exact raw rounds on equal timestamps, then the finer rollup.
		if r5.bucket.Valid && r5.bucket.Int64 > latestTS {
			st.Latest = rollupLatestObservation(st.Meta.Key, r5)
			st.LatestAggregate = true
			latestTS = r5.bucket.Int64
		}
		if r1.bucket.Valid && r1.bucket.Int64 > latestTS {
			st.Latest = rollupLatestObservation(st.Meta.Key, r1)
			st.LatestAggregate = true
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list series: %w", err)
	}
	return out, nil
}

type rollupRow struct {
	bucket sql.NullInt64
	sent   sql.NullInt64
	recv   sql.NullInt64
	minUS  sql.NullFloat64
	maxUS  sql.NullFloat64
	wAvg   sql.NullFloat64
	medSum sql.NullFloat64
	valid  sql.NullInt64
}

// rollupLatestObservation returns the aggregate observation of one rollup
// bucket as a *model.Round carrying bucket-level values only. It is not a
// measurement round: the bucket start is the only available timestamp, the
// sent/received values are sums over the bucket, and there is no per-round
// error or standard deviation. Callers must mark it with
// SeriesStatus.LatestAggregate.
func rollupLatestObservation(seriesKey string, r rollupRow) *model.Round {
	bucket := time.Unix(r.bucket.Int64, 0).UTC()
	round := &model.Round{
		SeriesKey:   seriesKey,
		ScheduledAt: bucket,
		ReceivedAt:  bucket,
		Sent:        int(r.sent.Int64),
		Received:    int(r.recv.Int64),
		RTTMinUS:    r.minUS.Float64,
		RTTMaxUS:    r.maxUS.Float64,
	}
	if r.recv.Int64 > 0 && r.wAvg.Valid {
		round.RTTAvgUS = r.wAvg.Float64 / float64(r.recv.Int64)
	}
	if r.valid.Int64 > 0 && r.medSum.Valid {
		round.RTTMedianUS = r.medSum.Float64 / float64(r.valid.Int64)
	}
	return round
}

// resolveTargets maps series keys to IDs and agent ownership.
func (s *Store) resolveSeries(keys []string) (map[string]seriesRef, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs := make(map[string]seriesRef, len(keys))
	var missing []string
	for _, k := range keys {
		ref, ok := s.cache[k]
		if !ok {
			missing = append(missing, k)
			continue
		}
		refs[k] = ref
	}
	return refs, missing
}

// AgentOwnsSeries reports whether the series belongs to the given agent.
func (s *Store) AgentOwnsSeries(key, agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.cache[key]
	return ok && ref.agentID == agentID && agentID != ""
}

func normalizeGroup(group string) string {
	parts := strings.Split(group, "/")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

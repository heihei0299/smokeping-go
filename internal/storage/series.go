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
	retiredAt := time.Unix(now, 0).UTC()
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
		if v.meta != nil && v.meta.RetiredAt.IsZero() {
			retired := *v.meta
			retired.RetiredAt = retiredAt
			v.meta = &retired
		}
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
		var meta *model.SeriesMeta
		if old, ok := s.cache[a.SeriesKey]; ok {
			// The upsert only refreshes title, group, and retirement state.
			// Identity and probe fields keep the values stored on first
			// registration, matching the row the database would return.
			updated := *old.meta
			updated.ID = id
			updated.TargetTitle = a.TargetTitle
			updated.Group = a.Group
			updated.RetiredAt = time.Time{}
			meta = &updated
		} else {
			meta = &model.SeriesMeta{
				ID: id, Key: a.SeriesKey, TargetID: a.TargetID, ProbeName: a.ProbeName,
				AgentID: a.AgentID, Host: a.Host, ProbeType: a.Probe.Type, Port: a.Probe.Port,
				Mode: mode, Family: a.Probe.Family, TargetTitle: a.TargetTitle, Group: a.Group,
				CreatedAt: retiredAt,
			}
		}
		newCache[a.SeriesKey] = seriesRef{id: id, agentID: a.AgentID, meta: meta}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit series registration: %w", err)
	}
	s.cache = newCache
	s.bumpReadRevision()
	return nil
}

// LookupSeries returns the metadata of any registered series, including
// retired series retained for recent historical uploads.
func (s *Store) LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error) {
	ref, ok := s.lookupSeriesRef(key)
	if !ok {
		return model.SeriesMeta{}, ErrSeriesNotFound
	}
	if ref.meta == nil {
		return model.SeriesMeta{}, ErrSeriesNotFound
	}
	return *ref.meta, nil
}

// lookupSeriesRef reads one entry from the complete in-memory series cache.
// All series writes and cache refreshes happen under s.mu.
func (s *Store) lookupSeriesRef(key string) (seriesRef, bool) {
	s.mu.RLock()
	ref, ok := s.cache[key]
	s.mu.RUnlock()
	return ref, ok
}

// LookupSeriesMany resolves several series keys from the resident series
// cache. Missing keys are absent from the returned map; callers that need
// per-key errors can check membership. The order of keys is otherwise
// preserved by the caller.
func (s *Store) LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	out := make(map[string]model.SeriesMeta, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	s.mu.RLock()
	for _, key := range keys {
		if ref, ok := s.cache[key]; ok {
			if ref.meta != nil {
				out[key] = *ref.meta
			}
		}
	}
	s.mu.RUnlock()
	return out, nil
}

// LookupSeriesOrdered resolves keys from the resident series cache in input
// order. Missing entries are nil. The returned metadata pointers are read-only
// cache snapshots; ingest and maintenance replace them instead of mutating
// them in place.
func (s *Store) LookupSeriesOrdered(ctx context.Context, keys []string) []*model.SeriesMeta {
	out := make([]*model.SeriesMeta, len(keys))
	if len(keys) == 0 {
		return out
	}
	s.mu.RLock()
	for i, key := range keys {
		if ref, ok := s.cache[key]; ok {
			out[i] = ref.meta
		}
	}
	s.mu.RUnlock()
	return out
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

// seriesLatest is the cached newest observation of one series: the newest raw
// round while one is retained, otherwise the newest rollup bucket aggregate
// (aggregate=true). The cached Round is only read or updated while latestMu is
// held, and status readers copy the Round value before returning it, so
// callers never share mutable state with the cache.
type seriesLatest struct {
	round     *model.Round
	aggregate bool
}

// listSeriesStatuses answers from the in-memory series and latest-observation
// caches. Ingest advances the cache on commit and maintenance rebuilds it
// after retention, so the result matches the database query (raw rounds win
// whenever one is retained; otherwise the newest rollup bucket is returned as
// an aggregate observation) without per-series subqueries.
func (s *Store) listSeriesStatuses(ctx context.Context, includeRetired bool, targetID string) ([]SeriesStatus, error) {
	if s.closed.Load() {
		return nil, errors.New("storage: store is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	refs := make([]seriesRef, 0, len(s.cache))
	for _, ref := range s.cache {
		meta := ref.meta
		if meta == nil {
			continue
		}
		if !includeRetired && !meta.RetiredAt.IsZero() {
			continue
		}
		if targetID != "" && meta.TargetID != targetID {
			continue
		}
		refs = append(refs, ref)
	}
	s.mu.RUnlock()

	// Sort the small refs (the metadata pointers are immutable snapshots)
	// instead of swapping the much wider SeriesStatus values.
	sort.Slice(refs, func(i, j int) bool {
		a, b := refs[i].meta, refs[j].meta
		if a.Group != b.Group {
			return a.Group < b.Group
		}
		if a.TargetID != b.TargetID {
			return a.TargetID < b.TargetID
		}
		if a.ProbeName != b.ProbeName {
			return a.ProbeName < b.ProbeName
		}
		return a.Key < b.Key
	})

	s.latestMu.RLock()
	out := make([]SeriesStatus, 0, len(refs))
	for _, ref := range refs {
		st := SeriesStatus{Meta: *ref.meta}
		if obs, ok := s.latest[ref.id]; ok && obs.round != nil {
			round := *obs.round
			st.Latest = &round
			st.LatestAggregate = obs.aggregate
		}
		out = append(out, st)
	}
	s.latestMu.RUnlock()
	return out, nil
}

// refreshLatestCache rebuilds the latest-observation cache from the database.
// It runs after Open and after every maintenance pass so the cache reflects
// existing history at startup and any retention deletion, including passes
// that were interrupted part way through.
func (s *Store) refreshLatestCache(ctx context.Context) error {
	statuses, err := s.querySeriesStatusesFromDB(ctx, true, "")
	if err != nil {
		return err
	}
	latest := make(map[int64]seriesLatest, len(statuses))
	for i := range statuses {
		st := &statuses[i]
		if st.Latest == nil {
			continue
		}
		latest[st.Meta.ID] = seriesLatest{round: st.Latest, aggregate: st.LatestAggregate}
	}
	s.latestMu.Lock()
	s.latest = latest
	s.latestMu.Unlock()
	return nil
}

// querySeriesStatusesFromDB is the source query for the status list and the
// latest-observation cache.
func (s *Store) querySeriesStatusesFromDB(ctx context.Context, includeRetired bool, targetID string) ([]SeriesStatus, error) {
	query := `
		SELECT s.id, s.series_key, s.target_id, s.probe_name, s.agent_id, s.host,
			s.probe_type, s.port, s.mode, s.family, s.target_title, s.group_name,
			s.created_at, s.retired_at,
			r.scheduled_at, r.received_at, r.sent, r.recv, r.rtt_min_us,
			r.rtt_median_us, r.rtt_avg_us, r.rtt_max_us, r.rtt_stddev_us,
			r.error, r.duration_ms, r.resolved
		FROM series s
		LEFT JOIN rounds r ON r.series_id=s.id AND r.scheduled_at=(
			SELECT MAX(scheduled_at) FROM rounds WHERE series_id=s.id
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
	// The unfiltered status read returns one row per cached series in the
	// common case. Sizing the result slice up front avoids repeated growth and
	// copies of the relatively wide SeriesStatus value.
	capacityHint := 0
	if targetID == "" {
		s.mu.RLock()
		// The cache also holds retired series, so cap the hint to avoid
		// over-allocating for a small active set.
		capacityHint = min(len(s.cache), 4096)
		s.mu.RUnlock()
	}
	out := make([]SeriesStatus, 0, capacityHint)
	var rollupNeeded []int
	for rows.Next() {
		out = append(out, SeriesStatus{})
		st := &out[len(out)-1]
		var created, retired int64
		var scheduled, received sql.NullInt64
		var sent, recv sql.NullInt64
		var minUS, medianUS, avgUS, maxUS, stddevUS sql.NullFloat64
		var roundErr, resolved sql.NullString
		var duration sql.NullInt64
		err := rows.Scan(
			&st.Meta.ID, &st.Meta.Key, &st.Meta.TargetID, &st.Meta.ProbeName,
			&st.Meta.AgentID, &st.Meta.Host, &st.Meta.ProbeType, &st.Meta.Port,
			&st.Meta.Mode, &st.Meta.Family, &st.Meta.TargetTitle, &st.Meta.Group,
			&created, &retired, &scheduled, &received, &sent, &recv,
			&minUS, &medianUS, &avgUS, &maxUS, &stddevUS, &roundErr,
			&duration, &resolved,
		)
		if err != nil {
			return nil, fmt.Errorf("storage: scan series status: %w", err)
		}
		st.Meta.CreatedAt = time.Unix(created, 0).UTC()
		if retired > 0 {
			st.Meta.RetiredAt = time.Unix(retired, 0).UTC()
		}
		index := len(out) - 1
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
		}
		if !scheduled.Valid {
			// Rollups are only needed when raw retention has expired. While a
			// raw round exists, its timestamp is at or after every rollup
			// bucket built from it, so querying the rollup tables would only
			// add two index lookups per series to every status read.
			rollupNeeded = append(rollupNeeded, index)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list series: %w", err)
	}
	if len(rollupNeeded) > 0 {
		if err := s.fillLatestRollups(ctx, out, rollupNeeded); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fillLatestRollups fills the latest aggregate observation for statuses whose
// raw rounds have expired. It runs only for those series instead of joining
// both rollup tables into the main all-series query.
func (s *Store) fillLatestRollups(ctx context.Context, out []SeriesStatus, indexes []int) error {
	const chunk = 500
	byID := make(map[int64]int, len(indexes))
	for _, idx := range indexes {
		byID[out[idx].Meta.ID] = idx
	}
	for start := 0; start < len(indexes); start += chunk {
		end := start + chunk
		if end > len(indexes) {
			end = len(indexes)
		}
		args := make([]any, 0, end-start)
		for _, idx := range indexes[start:end] {
			args = append(args, out[idx].Meta.ID)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		if err := func() error {
			rows, err := s.db.QueryContext(ctx, `
				SELECT s.id,
					r5.bucket, r5.sent_sum, r5.recv_sum, r5.min_us, r5.max_us,
					r5.weighted_avg_sum_us, r5.median_sum_us, r5.valid_rounds,
					r1.bucket, r1.sent_sum, r1.recv_sum, r1.min_us, r1.max_us,
					r1.weighted_avg_sum_us, r1.median_sum_us, r1.valid_rounds
				FROM series s
				LEFT JOIN rollup_5m r5 ON r5.series_id=s.id AND r5.bucket=(
					SELECT MAX(bucket) FROM rollup_5m WHERE series_id=s.id
				)
				LEFT JOIN rollup_1h r1 ON r1.series_id=s.id AND r1.bucket=(
					SELECT MAX(bucket) FROM rollup_1h WHERE series_id=s.id
				)
				WHERE s.id IN (`+placeholders+`)`, args...)
			if err != nil {
				return fmt.Errorf("storage: list series rollups: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				var r5, r1 rollupRow
				if err := rows.Scan(&id,
					&r5.bucket, &r5.sent, &r5.recv, &r5.minUS, &r5.maxUS,
					&r5.wAvg, &r5.medSum, &r5.valid,
					&r1.bucket, &r1.sent, &r1.recv, &r1.minUS, &r1.maxUS,
					&r1.wAvg, &r1.medSum, &r1.valid,
				); err != nil {
					return fmt.Errorf("storage: scan series rollup: %w", err)
				}
				idx, ok := byID[id]
				if !ok {
					continue
				}
				st := &out[idx]
				var latestTS int64 = -1 << 62
				// Prefer the finer rollup on equal timestamps.
				if r5.bucket.Valid && r5.bucket.Int64 > latestTS {
					st.Latest = rollupLatestObservation(st.Meta.Key, r5)
					st.LatestAggregate = true
					latestTS = r5.bucket.Int64
				}
				if r1.bucket.Valid && r1.bucket.Int64 > latestTS {
					st.Latest = rollupLatestObservation(st.Meta.Key, r1)
					st.LatestAggregate = true
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("storage: iterate series rollups: %w", err)
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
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

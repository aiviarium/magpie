package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/dyn"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/internal/signal"
	"github.com/aiviarium/rookery/platform/jobs"
)

// queue is the jobs.Queue on Postgres. Claims take the oldest ready job
// with FOR UPDATE SKIP LOCKED, so workers in several processes never take
// the same one.
type queue struct{ s *Store }

var _ jobs.Queue = queue{}

const jobCols = `id, kind, coalesce(subject, ''), params, state, attempt, max_attempts, run_after, cancel_requested,
	progress, result, failure, log_size, created_by, parent, created_at, started_at, finished_at`

type failureJSON struct {
	Code    uint64 `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
}

func failureBytes(f *api.Failure) []byte {
	if f == nil {
		return nil
	}
	b, _ := json.Marshal(failureJSON{f.Code, f.Message, f.Reason})
	return b
}

func parseFailure(b []byte) *api.Failure {
	if len(b) == 0 {
		return nil
	}
	var f failureJSON
	if json.Unmarshal(b, &f) != nil {
		return &api.Failure{Code: 13, Message: "an unreadable failure"}
	}
	return &api.Failure{Code: f.Code, Message: f.Message, Reason: f.Reason}
}

type progressJSON struct {
	Done  uint64 `json:"done"`
	Total uint64 `json:"total,omitempty"`
	Note  string `json:"note,omitempty"`
}

// jsonArg passes JSON text for a jsonb parameter, or NULL for nil.
func jsonArg(b []byte) any {
	if b == nil {
		return nil
	}
	return string(b)
}

func scanJob(row pgx.Row) (api.Job, error) {
	var j api.Job
	var params, progress, result, failure []byte
	var state string
	var runAfter time.Time
	var attempt, maxAttempts int32
	var logSize int64
	var parent *[16]byte
	if err := row.Scan(&j.ID, &j.Kind, &j.Subject, &params, &state, &attempt, &maxAttempts, &runAfter, &j.CancelRequested,
		&progress, &result, &failure, &logSize, &j.CreatedBy, &parent, &j.CreatedAt, &j.StartedAt, &j.FinishedAt); err != nil {
		return j, err
	}
	j.State, j.Attempt, j.MaxAttempts, j.LogSize, j.Parent = api.JobState(state), int(attempt), int(maxAttempts), uint64(logSize), parent
	var err error
	if j.Params, err = dyn.UnmarshalValues(params); err != nil {
		return j, err
	}
	if j.Params == nil {
		j.Params = api.Values{}
	}
	if len(result) > 0 {
		if j.Result, err = dyn.Unmarshal(result); err != nil {
			return j, err
		}
	}
	j.Failure = parseFailure(failure)
	if len(progress) > 0 {
		var p progressJSON
		if json.Unmarshal(progress, &p) == nil {
			j.Progress = &api.Progress{Done: p.Done, Total: p.Total, Note: p.Note}
		}
	}
	if j.State == api.JobQueued {
		j.RunAt = &runAfter
	}
	return j, nil
}

func (q queue) Insert(ctx context.Context, n api.NewJob) (api.Job, error) {
	params, err := dyn.MarshalValues(n.Params)
	if err != nil {
		return api.Job{}, err
	}
	var runAt *time.Time
	if !n.RunAt.IsZero() {
		runAt = &n.RunAt
	}
	var key *string
	if n.IdempotencyKey != "" {
		key = &n.IdempotencyKey
	}
	var subject *string
	if n.Subject != "" {
		subject = &n.Subject
	}
	id := ids.New()
	j, err := scanJob(dbtx.On(ctx, q.s.pool).QueryRow(ctx, `INSERT INTO rookery.jobs
		(id, kind, subject, params, state, max_attempts, run_after, idempotency_key, created_by, parent)
		VALUES ($1, $2, $3, $4::jsonb, 'queued', $5, coalesce($6, now()), $7, $8, $9)
		ON CONFLICT (kind, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING `+jobCols, id, n.Kind, subject, string(params), n.MaxAttempts, runAt, key, n.CreatedBy, n.Parent))
	if errors.Is(err, pgx.ErrNoRows) && key != nil {
		return scanJob(dbtx.On(ctx, q.s.pool).QueryRow(ctx, "SELECT "+jobCols+" FROM rookery.jobs WHERE kind = $1 AND idempotency_key = $2", n.Kind, *key))
	}
	if isCheck(err) {
		return j, fmt.Errorf("a job: %v: %w", err, api.ErrInvalid)
	}
	return j, err
}

func (q queue) Get(ctx context.Context, id [16]byte) (api.Job, error) {
	j, err := scanJob(dbtx.On(ctx, q.s.pool).QueryRow(ctx, "SELECT "+jobCols+" FROM rookery.jobs WHERE id = $1", id))
	return j, notFound(err, "job "+ids.Hex(id))
}

func (q queue) List(ctx context.Context, jq api.JobQuery) (api.JobPage, error) {
	var where []string
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if len(jq.Kinds) > 0 {
		where = append(where, "kind = ANY("+arg(jq.Kinds)+")")
	}
	if jq.Subject != "" {
		where = append(where, "subject = "+arg(jq.Subject))
	}
	if len(jq.States) > 0 {
		ss := make([]string, len(jq.States))
		for i, s := range jq.States {
			ss[i] = string(s)
		}
		where = append(where, "state = ANY("+arg(ss)+")")
	}
	if jq.CreatedBy != "" {
		where = append(where, "created_by = "+arg(jq.CreatedBy))
	}
	if jq.Parent != nil {
		where = append(where, "parent = "+arg(*jq.Parent))
	}
	if jq.After != "" {
		a, ok := ids.Parse(jq.After)
		if !ok {
			return api.JobPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where = append(where, "id < "+arg(a))
	}
	sql := "SELECT " + jobCols + " FROM rookery.jobs"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY id DESC LIMIT " + arg(jq.Limit+1)
	rows, err := dbtx.On(ctx, q.s.pool).Query(ctx, sql, args...)
	if err != nil {
		return api.JobPage{}, err
	}
	js, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Job, error) { return scanJob(r) })
	if err != nil {
		return api.JobPage{}, err
	}
	var p api.JobPage
	if len(js) > jq.Limit {
		js = js[:jq.Limit]
		p.Next = ids.Hex(js[jq.Limit-1].ID)
	}
	p.Jobs = js
	return p, nil
}

func (q queue) Cancel(ctx context.Context, id [16]byte) (api.Job, error) {
	j, err := scanJob(dbtx.On(ctx, q.s.pool).QueryRow(ctx, `UPDATE rookery.jobs SET
			cancel_requested = cancel_requested OR state IN ('queued', 'running'),
			state = CASE WHEN state = 'queued' THEN 'cancelled' ELSE state END,
			finished_at = CASE WHEN state = 'queued' THEN now() ELSE finished_at END
		WHERE id = $1 RETURNING `+jobCols, id))
	return j, notFound(err, "job "+ids.Hex(id))
}

func (q queue) Log(ctx context.Context, id [16]byte, after uint64, limit int) ([]api.LogItem, error) {
	if _, err := q.Get(ctx, id); err != nil {
		return nil, err
	}
	rows, err := dbtx.On(ctx, q.s.pool).Query(ctx, `SELECT seq, at, attempt, level, text, fields FROM rookery.job_log
		WHERE job_id = $1 AND seq > $2 ORDER BY seq LIMIT $3`, id, int64(after), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.LogItem, error) {
		var it api.LogItem
		var seq int64
		var attempt int32
		var fields []byte
		if err := r.Scan(&seq, &it.At, &attempt, &it.Level, &it.Text, &fields); err != nil {
			return it, err
		}
		it.Seq, it.Attempt = uint64(seq), int(attempt)
		var err error
		it.Fields, err = dyn.UnmarshalValues(fields)
		return it, err
	})
}

func secs(d time.Duration) float64 { return d.Seconds() }

func (q queue) Claim(ctx context.Context, kinds []string, worker string, lease time.Duration) (*api.Claimed, error) {
	var fence int64
	var until time.Time
	row := dbtx.On(ctx, q.s.pool).QueryRow(ctx, `UPDATE rookery.jobs SET state = 'running', attempt = attempt + 1, fence = fence + 1,
			claimed_by = $2, claimed_until = now() + make_interval(secs => $3), started_at = coalesce(started_at, now())
		WHERE id = (SELECT id FROM rookery.jobs WHERE state = 'queued' AND kind = ANY($1) AND run_after <= now()
		            ORDER BY run_after, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING fence, claimed_until, id`, kinds, worker, secs(lease))
	var id [16]byte
	err := row.Scan(&fence, &until, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Read it back whole, decoded the one way.
	full, err := q.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &api.Claimed{Job: full, Fence: uint64(fence), LeaseUntil: until}, nil
}

func lostClaim(id [16]byte, fence uint64) error {
	return fmt.Errorf("the claim of job %s at fence %d is gone: %w", ids.Hex(id), fence, api.ErrConflict)
}

func (q queue) Heartbeat(ctx context.Context, id [16]byte, fence uint64, lease time.Duration) (api.Reported, error) {
	var r api.Reported
	err := dbtx.On(ctx, q.s.pool).QueryRow(ctx, `UPDATE rookery.jobs SET claimed_until = now() + make_interval(secs => $3)
		WHERE id = $1 AND fence = $2 AND state = 'running' RETURNING claimed_until, cancel_requested`,
		id, int64(fence), secs(lease)).Scan(&r.LeaseUntil, &r.CancelRequested)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, lostClaim(id, fence)
	}
	return r, err
}

func (q queue) Append(ctx context.Context, id [16]byte, fence uint64, lines []api.LogLine) error {
	levels := make([]string, len(lines))
	texts := make([]string, len(lines))
	fields := make([]*string, len(lines))
	for i, l := range lines {
		levels[i], texts[i] = l.Level, l.Text
		if l.Fields != nil {
			b, err := dyn.Marshal(l.Fields)
			if err != nil {
				return err
			}
			s := string(b)
			fields[i] = &s
		}
	}
	// One statement: the UPDATE takes the next seqs of the job's log and
	// holds its row until the lines are in.
	t, err := dbtx.On(ctx, q.s.pool).Exec(ctx, `WITH job AS (
			UPDATE rookery.jobs SET log_size = log_size + $3 WHERE id = $1 AND fence = $2 AND state = 'running'
			RETURNING id, attempt, log_size - $3 AS base)
		INSERT INTO rookery.job_log (job_id, seq, attempt, level, text, fields)
		SELECT job.id, job.base + l.n, job.attempt, l.level, l.text, l.fields::jsonb
		FROM job, unnest($4::text[], $5::text[], $6::text[]) WITH ORDINALITY AS l(level, text, fields, n)`,
		id, int64(fence), len(lines), levels, texts, fields)
	if err != nil {
		if isCheck(err) {
			return fmt.Errorf("a log line: %v: %w", err, api.ErrInvalid)
		}
		return err
	}
	if t.RowsAffected() == 0 {
		return lostClaim(id, fence)
	}
	return nil
}

func (q queue) SetProgress(ctx context.Context, id [16]byte, fence uint64, p api.Progress) error {
	b, _ := json.Marshal(progressJSON{p.Done, p.Total, p.Note})
	t, err := dbtx.On(ctx, q.s.pool).Exec(ctx, `UPDATE rookery.jobs SET progress = $3::jsonb WHERE id = $1 AND fence = $2 AND state = 'running'`,
		id, int64(fence), string(b))
	if err == nil && t.RowsAffected() == 0 {
		return lostClaim(id, fence)
	}
	return err
}

func (q queue) Finish(ctx context.Context, id [16]byte, fence uint64, result api.Value, failure *api.Failure, retryIn time.Duration) (api.Job, error) {
	var res []byte
	if failure == nil {
		var err error
		if res, err = dyn.Marshal(result); err != nil {
			return api.Job{}, err
		}
	}
	var retry *float64
	if failure != nil && retryIn >= 0 {
		s := secs(retryIn)
		retry = &s
	}
	j, err := scanJob(dbtx.On(ctx, q.s.pool).QueryRow(ctx, `UPDATE rookery.jobs SET
			state = CASE WHEN cancel_requested THEN 'cancelled'
			             WHEN $4::jsonb IS NULL THEN 'succeeded'
			             WHEN $5::float8 IS NOT NULL AND attempt < max_attempts THEN 'queued'
			             ELSE 'failed' END,
			result = CASE WHEN NOT cancel_requested THEN $3::jsonb END,
			failure = CASE WHEN NOT cancel_requested THEN $4::jsonb END,
			run_after = CASE WHEN NOT cancel_requested AND $4::jsonb IS NOT NULL AND $5::float8 IS NOT NULL AND attempt < max_attempts
			                 THEN now() + make_interval(secs => $5) ELSE run_after END,
			finished_at = CASE WHEN NOT cancel_requested AND $4::jsonb IS NOT NULL AND $5::float8 IS NOT NULL AND attempt < max_attempts
			                   THEN NULL ELSE now() END,
			claimed_by = NULL, claimed_until = NULL
		WHERE id = $1 AND fence = $2 AND state = 'running' RETURNING `+jobCols,
		id, int64(fence), jsonArg(res), jsonArg(failureBytes(failure)), retry))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, lostClaim(id, fence)
	}
	return j, err
}

// endClaims is Recover and Reclaim: it ends running attempts that match
// cond, the SQL condition over $3 and $4.
func (q queue) endClaims(ctx context.Context, once []string, why api.Failure, cond string, a3, a4 any) ([]api.Job, error) {
	rows, err := dbtx.On(ctx, q.s.pool).Query(ctx, `UPDATE rookery.jobs SET
			state = CASE WHEN cancel_requested THEN 'cancelled'
			             WHEN kind = ANY($1) OR attempt >= max_attempts THEN 'failed' ELSE 'queued' END,
			failure = CASE WHEN cancel_requested THEN failure ELSE $2::jsonb END,
			finished_at = CASE WHEN cancel_requested OR kind = ANY($1) OR attempt >= max_attempts THEN now() END,
			run_after = least(run_after, now()),
			claimed_by = NULL, claimed_until = NULL
		WHERE state = 'running' AND `+cond+` RETURNING `+jobCols, once, string(failureBytes(&why)), a3, a4)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Job, error) { return scanJob(r) })
}

func (q queue) Recover(ctx context.Context, kinds, once []string, keep string, why api.Failure) ([]api.Job, error) {
	return q.endClaims(ctx, once, why, "kind = ANY($3) AND NOT starts_with(coalesce(claimed_by, ''), $4)", kinds, keep)
}

func (q queue) Reclaim(ctx context.Context, once []string, except [][16]byte, why api.Failure) ([]api.Job, error) {
	if except == nil {
		except = [][16]byte{}
	}
	return q.endClaims(ctx, once, why, "claimed_until < now() AND id <> ALL($3::uuid[]) AND $4::bool", except, true)
}

func (q queue) FailQueued(ctx context.Context, prefix string, why api.Failure) ([]api.Job, error) {
	rows, err := dbtx.On(ctx, q.s.pool).Query(ctx, `UPDATE rookery.jobs SET state = 'failed', failure = $2::jsonb, finished_at = now()
		WHERE state = 'queued' AND starts_with(kind, $1) RETURNING `+jobCols, prefix, string(failureBytes(&why)))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Job, error) { return scanJob(r) })
}

func (q queue) NextReady(ctx context.Context, kinds []string) (time.Time, bool, error) {
	var at *time.Time
	err := dbtx.On(ctx, q.s.pool).QueryRow(ctx, "SELECT min(run_after) FROM rookery.jobs WHERE state = 'queued' AND kind = ANY($1)", kinds).Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, false, err
	}
	return *at, true, nil
}

func (q queue) Changed(ctx context.Context, id [16]byte) <-chan struct{} {
	return q.s.sig.Subscribe(ctx, signal.Job(id))
}

func (q queue) Queued(ctx context.Context) <-chan struct{} {
	return q.s.sig.Subscribe(ctx, signal.Queued)
}

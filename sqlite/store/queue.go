package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/signal"
	"github.com/aiviarium/magpie/jobs"
)

// queue is the jobs.Queue on SQLite. One writer means a claim takes the
// oldest ready job without SKIP LOCKED: no other process can take it.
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

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (api.Job, error) {
	var j api.Job
	var id, parent []byte
	var params, progress, result, failure sql.NullString
	var state string
	var runAfter int64
	var createdAt int64
	var startedAt, finishedAt sql.NullInt64
	var attempt, maxAttempts int64
	var logSize int64
	if err := row.Scan(&id, &j.Kind, &j.Subject, &params, &state, &attempt, &maxAttempts, &runAfter, &j.CancelRequested,
		&progress, &result, &failure, &logSize, &j.CreatedBy, &parent, &createdAt, &startedAt, &finishedAt); err != nil {
		return j, err
	}
	j.ID = idOf(id)
	if parent != nil {
		p := idOf(parent)
		j.Parent = &p
	}
	j.State, j.Attempt, j.MaxAttempts, j.LogSize = api.JobState(state), int(attempt), int(maxAttempts), uint64(logSize)
	j.CreatedAt = at(createdAt)
	j.StartedAt, j.FinishedAt = atp(startedAt), atp(finishedAt)
	var err error
	if params.Valid {
		if j.Params, err = dyn.UnmarshalValues([]byte(params.String)); err != nil {
			return j, err
		}
	}
	if j.Params == nil {
		j.Params = api.Values{}
	}
	if result.Valid {
		if j.Result, err = dyn.Unmarshal([]byte(result.String)); err != nil {
			return j, err
		}
	}
	if failure.Valid {
		j.Failure = parseFailure([]byte(failure.String))
	}
	if progress.Valid {
		var p progressJSON
		if json.Unmarshal([]byte(progress.String), &p) == nil {
			j.Progress = &api.Progress{Done: p.Done, Total: p.Total, Note: p.Note}
		}
	}
	if j.State == api.JobQueued {
		r := at(runAfter)
		j.RunAt = &r
	}
	return j, nil
}

func (q queue) Insert(ctx context.Context, n api.NewJob) (api.Job, error) {
	params, err := dyn.MarshalValues(n.Params)
	if err != nil {
		return api.Job{}, err
	}
	nowm := now()
	runAt := nowm
	if !n.RunAt.IsZero() {
		runAt = micros(n.RunAt)
	}
	var key, subject any
	if n.IdempotencyKey != "" {
		key = n.IdempotencyKey
	}
	if n.Subject != "" {
		subject = n.Subject
	}
	id := ids.New()
	j, err := scanJob(q.s.w.QueryRowContext(ctx, `INSERT INTO jobs
		(id, kind, subject, params, state, max_attempts, run_after, idempotency_key, created_by, parent, created_at)
		VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?)
		RETURNING `+jobCols, idArg(id), n.Kind, subject, string(params), n.MaxAttempts, runAt, key, n.CreatedBy, parentArg(n.Parent), nowm))
	if errors.Is(err, sql.ErrNoRows) && key != nil {
		return scanJob(q.s.w.QueryRowContext(ctx, "SELECT "+jobCols+" FROM jobs WHERE kind = ? AND idempotency_key = ?", n.Kind, n.IdempotencyKey))
	}
	if IsUnique(err) {
		return scanJob(q.s.w.QueryRowContext(ctx, "SELECT "+jobCols+" FROM jobs WHERE kind = ? AND idempotency_key = ?", n.Kind, n.IdempotencyKey))
	}
	if isCheck(err) {
		return j, fmt.Errorf("a job: %v: %w", err, api.ErrInvalid)
	}
	return j, err
}

func parentArg(p *[16]byte) any {
	if p == nil {
		return nil
	}
	return idArg(*p)
}

func (q queue) Get(ctx context.Context, id [16]byte) (api.Job, error) {
	j, err := scanJob(q.s.w.QueryRowContext(ctx, "SELECT "+jobCols+" FROM jobs WHERE id = ?", idArg(id)))
	return j, notFound(err, "job "+ids.Hex(id))
}

func (q queue) List(ctx context.Context, jq api.JobQuery) (api.JobPage, error) {
	var where []string
	var args []any
	if len(jq.Kinds) > 0 {
		where = append(where, "kind IN ("+inClause(len(jq.Kinds))+")")
		for _, k := range jq.Kinds {
			args = append(args, k)
		}
	}
	if jq.Subject != "" {
		where = append(where, "subject = ?")
		args = append(args, jq.Subject)
	}
	if len(jq.States) > 0 {
		where = append(where, "state IN ("+inClause(len(jq.States))+")")
		for _, st := range jq.States {
			args = append(args, string(st))
		}
	}
	if jq.CreatedBy != "" {
		where = append(where, "created_by = ?")
		args = append(args, jq.CreatedBy)
	}
	if jq.Parent != nil {
		where = append(where, "parent = ?")
		args = append(args, idArg(*jq.Parent))
	}
	if jq.After != "" {
		a, ok := ids.Parse(jq.After)
		if !ok {
			return api.JobPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where = append(where, "id < ?")
		args = append(args, idArg(a))
	}
	limit := jq.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	sql := "SELECT " + jobCols + " FROM jobs"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := q.s.w.QueryContext(ctx, sql, args...)
	if err != nil {
		return api.JobPage{}, err
	}
	defer rows.Close()
	var js []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return api.JobPage{}, err
		}
		js = append(js, j)
	}
	if err := rows.Err(); err != nil {
		return api.JobPage{}, err
	}
	var p api.JobPage
	if len(js) > limit {
		js = js[:limit]
		p.Next = ids.Hex(js[limit-1].ID)
	}
	p.Jobs = js
	return p, nil
}

func (q queue) Cancel(ctx context.Context, id [16]byte) (api.Job, error) {
	var state string
	var cancel bool
	err := q.s.w.QueryRowContext(ctx, "SELECT state, cancel_requested FROM jobs WHERE id = ?", idArg(id)).Scan(&state, &cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return api.Job{}, fmt.Errorf("job %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	if err != nil {
		return api.Job{}, err
	}
	wasQueued := state == string(api.JobQueued)
	requested := cancel || state == string(api.JobQueued) || state == string(api.JobRunning)
	if wasQueued {
		state = string(api.JobCancelled)
	}
	if _, err := q.s.w.ExecContext(ctx, "UPDATE jobs SET cancel_requested = ?, state = ?, finished_at = CASE WHEN ? THEN ? ELSE finished_at END WHERE id = ?",
		boolValue(requested), state, boolValue(wasQueued), now(), idArg(id)); err != nil {
		return api.Job{}, err
	}
	if requested {
		q.s.sig.Notify(signal.Job(id))
	}
	return q.Get(ctx, id)
}

func (q queue) Log(ctx context.Context, id [16]byte, after uint64, limit int) ([]api.LogItem, error) {
	if _, err := q.Get(ctx, id); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := q.s.w.QueryContext(ctx, `SELECT seq, at, attempt, level, text, fields FROM job_log
		WHERE job_id = ? AND seq > ? ORDER BY seq LIMIT ?`, idArg(id), int64(after), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogItem
	for rows.Next() {
		var it api.LogItem
		var seq, atn int64
		var attempt int64
		var fields sql.NullString
		if err := rows.Scan(&seq, &atn, &attempt, &it.Level, &it.Text, &fields); err != nil {
			return nil, err
		}
		it.Seq, it.At, it.Attempt = uint64(seq), at(atn), int(attempt)
		if fields.Valid {
			if it.Fields, err = dyn.UnmarshalValues([]byte(fields.String)); err != nil {
				return nil, err
			}
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (q queue) Claim(ctx context.Context, kinds []string, worker string, lease time.Duration) (*api.Claimed, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	tx, err := q.s.w.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	args := make([]any, len(kinds)+1)
	for i, k := range kinds {
		args[i] = k
	}
	args[len(kinds)] = now()
	var idb []byte
	err = tx.QueryRowContext(ctx, `SELECT id FROM jobs WHERE state = 'queued' AND kind IN (`+inClause(len(kinds))+`)
		AND run_after <= ? ORDER BY run_after, id LIMIT 1`, args...).Scan(&idb)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id := idOf(idb)
	var fence, until int64
	if err := tx.QueryRowContext(ctx, `UPDATE jobs SET state = 'running', attempt = attempt + 1, fence = fence + 1,
			claimed_by = ?, claimed_until = ?, started_at = coalesce(started_at, ?)
		WHERE id = ? RETURNING fence, claimed_until`, worker, now()+int64(lease/time.Microsecond), now(), idArg(id)).
		Scan(&fence, &until); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	full, err := q.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	q.s.sig.Notify(signal.Job(id))
	return &api.Claimed{Job: full, Fence: uint64(fence), LeaseUntil: at(until)}, nil
}

func lostClaim(id [16]byte, fence uint64) error {
	return fmt.Errorf("the claim of job %s at fence %d is gone: %w", ids.Hex(id), fence, api.ErrConflict)
}

func (q queue) Heartbeat(ctx context.Context, id [16]byte, fence uint64, lease time.Duration) (api.Reported, error) {
	var r api.Reported
	var until int64
	err := q.s.w.QueryRowContext(ctx, `UPDATE jobs SET claimed_until = ?
		WHERE id = ? AND fence = ? AND state = 'running' RETURNING claimed_until, cancel_requested`,
		now()+int64(lease/time.Microsecond), idArg(id), int64(fence)).Scan(&until, &r.CancelRequested)
	if errors.Is(err, sql.ErrNoRows) {
		return r, lostClaim(id, fence)
	}
	r.LeaseUntil = at(until)
	return r, err
}

func (q queue) Append(ctx context.Context, id [16]byte, fence uint64, lines []api.LogLine) error {
	if len(lines) == 0 {
		return nil
	}
	tx, err := q.s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var attempt, base int64
	err = tx.QueryRowContext(ctx, `UPDATE jobs SET log_size = log_size + ? WHERE id = ? AND fence = ? AND state = 'running'
		RETURNING attempt, log_size - ?`, len(lines), idArg(id), int64(fence), len(lines)).Scan(&attempt, &base)
	if errors.Is(err, sql.ErrNoRows) {
		return lostClaim(id, fence)
	}
	if err != nil {
		return err
	}
	atn := now()
	for i, l := range lines {
		var fields any
		if l.Fields != nil {
			b, err := dyn.Marshal(l.Fields)
			if err != nil {
				return err
			}
			fields = string(b)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_log (job_id, seq, at, attempt, level, text, fields) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			idArg(id), base+int64(i)+1, atn, attempt, l.Level, l.Text, fields); err != nil {
			if isCheck(err) {
				return fmt.Errorf("a log line: %v: %w", err, api.ErrInvalid)
			}
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	q.s.sig.Notify(signal.Job(id))
	return nil
}

func (q queue) SetProgress(ctx context.Context, id [16]byte, fence uint64, p api.Progress) error {
	b, _ := json.Marshal(progressJSON{p.Done, p.Total, p.Note})
	t, err := q.s.w.ExecContext(ctx, `UPDATE jobs SET progress = ? WHERE id = ? AND fence = ? AND state = 'running'`,
		string(b), idArg(id), int64(fence))
	if err != nil {
		return err
	}
	if n, _ := t.RowsAffected(); n == 0 {
		return lostClaim(id, fence)
	}
	q.s.sig.Notify(signal.Job(id))
	return nil
}

func (q queue) Finish(ctx context.Context, id [16]byte, fence uint64, result api.Value, failure *api.Failure, retryIn time.Duration) (api.Job, error) {
	var res []byte
	if failure == nil {
		var err error
		if res, err = dyn.Marshal(result); err != nil {
			return api.Job{}, err
		}
	}
	tx, err := q.s.w.BeginTx(ctx, nil)
	if err != nil {
		return api.Job{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var state string
	var attempt, maxAttempts int64
	var cancel bool
	err = tx.QueryRowContext(ctx, "SELECT state, attempt, max_attempts, cancel_requested FROM jobs WHERE id = ? AND fence = ?",
		idArg(id), int64(fence)).Scan(&state, &attempt, &maxAttempts, &cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return api.Job{}, lostClaim(id, fence)
	}
	if err != nil {
		return api.Job{}, err
	}
	if state != string(api.JobRunning) {
		return api.Job{}, lostClaim(id, fence)
	}
	next := string(api.JobSucceeded)
	switch {
	case cancel:
		next = string(api.JobCancelled)
	case failure != nil && retryIn >= 0 && attempt < maxAttempts:
		next = string(api.JobQueued)
	case failure != nil:
		next = string(api.JobFailed)
	}
	nowm := now()
	var runAfter any
	var finished any
	if next == string(api.JobQueued) {
		runAfter = nowm + int64(retryIn/time.Microsecond)
	} else {
		finished = nowm
	}
	var resultArg, failureArg any
	if !cancel {
		resultArg, failureArg = jsonValue(res), jsonValue(failureBytes(failure))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, result = ?, failure = ?,
			run_after = coalesce(?, run_after), finished_at = ?, claimed_by = NULL, claimed_until = NULL WHERE id = ?`,
		next, resultArg, failureArg, runAfter, finished, idArg(id)); err != nil {
		return api.Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Job{}, err
	}
	q.s.sig.Notify(signal.Job(id))
	if next == string(api.JobQueued) {
		q.s.sig.Notify(signal.Queued)
	}
	return q.Get(ctx, id)
}

func (q queue) endClaims(ctx context.Context, once []string, why api.Failure, where string, args []any) ([]api.Job, error) {
	tx, err := q.s.w.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT "+jobCols+" FROM jobs WHERE state = 'running' AND "+where, args...)
	if err != nil {
		return nil, err
	}
	var list []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	nowm := now()
	for _, j := range list {
		next := string(api.JobQueued)
		var failure any
		var finished any
		switch {
		case j.CancelRequested:
			next = string(api.JobCancelled)
			finished = nowm
		case contains(once, j.Kind) || j.Attempt >= j.MaxAttempts:
			next = string(api.JobFailed)
			failure = string(failureBytes(&why))
			finished = nowm
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, failure = ?, finished_at = ?,
				run_after = min(run_after, ?), claimed_by = NULL, claimed_until = NULL WHERE id = ?`,
			next, failure, finished, nowm, idArg(j.ID)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return list, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (q queue) Recover(ctx context.Context, kinds, once []string, keep string, why api.Failure) ([]api.Job, error) {
	args := make([]any, 0, len(kinds)+1)
	for _, k := range kinds {
		args = append(args, k)
	}
	args = append(args, keep, keep)
	sql := "kind IN (" + inClause(len(kinds)) + ") AND substr(coalesce(claimed_by, ''), 1, length(?)) <> ?"
	return q.endClaims(ctx, once, why, sql, args)
}

func (q queue) Reclaim(ctx context.Context, once []string, except [][16]byte, why api.Failure) ([]api.Job, error) {
	where := "claimed_until < ?"
	args := []any{now()}
	if len(except) > 0 {
		where += " AND id NOT IN (" + inClause(len(except)) + ")"
		for _, id := range except {
			args = append(args, idArg(id))
		}
	}
	return q.endClaims(ctx, once, why, where, args)
}

func (q queue) FailQueued(ctx context.Context, prefix string, why api.Failure) ([]api.Job, error) {
	tx, err := q.s.w.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT "+jobCols+` FROM jobs WHERE state = 'queued' AND substr(kind, 1, length(?)) = ?`,
		prefix, prefix)
	if err != nil {
		return nil, err
	}
	var list []api.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	nowm := now()
	for _, j := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'failed', failure = ?, finished_at = ? WHERE id = ?`,
			string(failureBytes(&why)), nowm, idArg(j.ID)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return list, nil
}

func (q queue) NextReady(ctx context.Context, kinds []string) (time.Time, bool, error) {
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	var n sql.NullInt64
	if err := q.s.w.QueryRowContext(ctx, "SELECT min(run_after) FROM jobs WHERE state = 'queued' AND kind IN ("+inClause(len(kinds))+")", args...).Scan(&n); err != nil {
		return time.Time{}, false, err
	}
	if !n.Valid {
		return time.Time{}, false, nil
	}
	return at(n.Int64), true, nil
}

func (q queue) Changed(ctx context.Context, id [16]byte) <-chan struct{} {
	return q.s.sig.Subscribe(ctx, signal.Job(id))
}

func (q queue) Queued(ctx context.Context) <-chan struct{} {
	return q.s.sig.Subscribe(ctx, signal.Queued)
}

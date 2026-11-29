package rawsql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
)

// Rows are the rows of a statement.
type Rows struct {
	Columns   []string
	Rows      [][]api.Value
	Truncated bool // there were more than MaxRows
}

// pool is the plugin's pool, whose connections log in as its role.
func (s *SQL) pool(ctx context.Context, plugin string) (*pgxpool.Pool, error) {
	s.mu.Lock()
	p := s.pools[plugin]
	s.mu.Unlock()
	if p != nil {
		return p, nil
	}
	// A database whose advisory locks a plugin's role could take serves
	// no plugin statements; the check is made before each new pool.
	if err := s.SealAdvisoryLocks(ctx); err != nil {
		return nil, err
	}
	pw, _, err := s.credential(ctx, plugin)
	if err != nil {
		return nil, err
	}
	n, err := s.Names(plugin)
	if err != nil {
		return nil, err
	}
	base := s.o.Pool.Config().ConnConfig
	cfg, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	cc := base.Copy()
	cc.User, cc.Password = n.Role, pw
	cc.RuntimeParams = map[string]string{"application_name": "rookery-sql"}
	cc.ConnectTimeout = 10 * time.Second
	// No statement cache: DISCARD ALL drops prepared statements when a
	// connection comes back.
	cc.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	cfg.ConnConfig = cc
	cfg.MaxConns = poolSize
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = time.Minute
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.AfterRelease = func(c *pgx.Conn) bool {
		// Whatever the plugin's SQL changed in the session goes before
		// another statement uses it; a connection that cannot be reset is
		// closed.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := c.Exec(ctx, "DISCARD ALL")
		return err == nil
	}
	np, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pools[plugin]; p != nil {
		np.Close()
		return p, nil
	}
	s.pools[plugin] = np
	return np, nil
}

func (s *SQL) conn(ctx context.Context, plugin string) (*pgxpool.Conn, error) {
	p, err := s.pool(ctx, plugin)
	if err != nil {
		return nil, err
	}
	c, err := p.Acquire(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return c, nil
}

// statementCtx bounds a statement by the platform's own clock: the role
// may SET statement_timeout = 0.
func (s *SQL) statementCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.o.Limits.Statement+time.Second)
}

// Query runs a statement and answers its rows, at most MaxRows.
func (s *SQL) Query(ctx context.Context, plugin, sql string, params []api.Value) (Rows, error) {
	c, err := s.conn(ctx, plugin)
	if err != nil {
		return Rows{}, err
	}
	defer c.Release()
	ctx, cancel := s.statementCtx(ctx)
	defer cancel()
	return query(ctx, c.Conn(), sql, params)
}

// Execute runs a statement and answers how many rows it touched.
func (s *SQL) Execute(ctx context.Context, plugin, sql string, params []api.Value) (uint64, error) {
	c, err := s.conn(ctx, plugin)
	if err != nil {
		return 0, err
	}
	defer c.Release()
	ctx, cancel := s.statementCtx(ctx)
	defer cancel()
	return execute(ctx, c.Conn(), sql, params)
}

// Stream runs a statement and hands its columns, then each row, as they
// come, with no cap. The statement has the role's time limit; the
// reader sets the pace.
func (s *SQL) Stream(ctx context.Context, plugin, sql string, params []api.Value, columns func([]string) error, row func([]api.Value) error) error {
	c, err := s.conn(ctx, plugin)
	if err != nil {
		return err
	}
	defer c.Release()
	args, err := paramsIn(params)
	if err != nil {
		return err
	}
	rows, err := c.Conn().Query(ctx, sql, args...)
	if err != nil {
		return mapError(err)
	}
	defer rows.Close()
	if err := columns(columnNames(rows)); err != nil {
		return err
	}
	for rows.Next() {
		vals, err := rowValues(rows)
		if err != nil {
			return err
		}
		if err := row(vals); err != nil {
			return err
		}
	}
	return mapError(rows.Err())
}

func query(ctx context.Context, c *pgx.Conn, sql string, params []api.Value) (Rows, error) {
	args, err := paramsIn(params)
	if err != nil {
		return Rows{}, err
	}
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		return Rows{}, mapError(err)
	}
	defer rows.Close()
	out := Rows{Columns: columnNames(rows), Rows: [][]api.Value{}}
	for rows.Next() {
		if len(out.Rows) == MaxRows {
			out.Truncated = true
			break
		}
		vals, err := rowValues(rows)
		if err != nil {
			return Rows{}, err
		}
		out.Rows = append(out.Rows, vals)
	}
	if out.Truncated {
		rows.Close()
		return out, nil
	}
	return out, mapError(rows.Err())
}

func execute(ctx context.Context, c *pgx.Conn, sql string, params []api.Value) (uint64, error) {
	args, err := paramsIn(params)
	if err != nil {
		return 0, err
	}
	tag, err := c.Exec(ctx, sql, args...)
	if err != nil {
		return 0, mapError(err)
	}
	return uint64(tag.RowsAffected()), nil
}

func columnNames(rows pgx.Rows) []string {
	fs := rows.FieldDescriptions()
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Name
	}
	return out
}

// ---- values

// paramsIn turns parameters into what pgx binds to the types Postgres
// inferred for the statement.
func paramsIn(params []api.Value) ([]any, error) {
	out := make([]any, len(params))
	for i, p := range params {
		v, err := paramIn(p)
		if err != nil {
			return nil, fmt.Errorf("%w: parameter $%d: %v", api.ErrInvalid, i+1, err)
		}
		out[i] = v
	}
	return out, nil
}

func paramIn(p api.Value) (any, error) {
	switch x := p.(type) {
	case api.UUID:
		return [16]byte(x), nil
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			v, err := paramIn(e)
			if err != nil {
				return nil, err
			}
			l[i] = v
		}
		return l, nil
	case map[string]any:
		// A map goes to a json or jsonb parameter as JSON.
		b, err := json.Marshal(jsonOf(x))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	return p, nil
}

// jsonOf is a value as plain JSON.
func jsonOf(v any) any {
	switch x := v.(type) {
	case api.UUID:
		return uuidString(x)
	case [16]byte:
		return uuidString(x)
	case []byte:
		return x
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = jsonOf(e)
		}
		return l
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = jsonOf(e)
		}
		return m
	}
	return v
}

func uuidString(u [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func rowValues(rows pgx.Rows) ([]api.Value, error) {
	vals, err := rows.Values()
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]api.Value, len(vals))
	for i, v := range vals {
		out[i] = valueOut(v)
	}
	return out, nil
}

// valueOut turns what pgx decoded into a value of the interfaces' Value:
// nil, bool, int64, float64, string, []byte, time.Time, UUID, lists and
// maps. Numbers that do not fit and types without a counterpart (an
// interval, an address) come as their text.
func valueOut(v any) api.Value {
	switch x := v.(type) {
	case nil, bool, int64, float64, string, []byte, time.Time:
		return x
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int8:
		return int64(x)
	case uint32:
		return int64(x)
	case float32:
		return float64(x)
	case [16]byte:
		return api.UUID(x)
	case pgtype.Numeric:
		if !x.Valid {
			return nil
		}
		if x.NaN || x.InfinityModifier != pgtype.Finite {
			f, _ := x.Float64Value()
			return f.Float64
		}
		if x.Exp >= 0 && x.Int != nil {
			n := new(big.Int).Mul(x.Int, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(x.Exp)), nil))
			if n.IsInt64() {
				return n.Int64()
			}
		}
		f, err := x.Float64Value()
		if err == nil && !math.IsInf(f.Float64, 0) {
			return f.Float64
		}
		b, _ := x.MarshalJSON()
		return string(b)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = jsonValue(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = valueOut(e)
		}
		return l
	case netip.Prefix:
		return x.String()
	case netip.Addr:
		return x.String()
	case pgtype.Interval, pgtype.Time:
		if t, ok := x.(interface{ Value() (any, error) }); ok {
			if s, err := t.Value(); err == nil {
				return fmt.Sprint(s)
			}
		}
	case fmt.Stringer:
		return x.String()
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

// jsonValue is a decoded JSON value: whole numbers become integers.
func jsonValue(v any) api.Value {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = jsonValue(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = jsonValue(e)
		}
		return l
	}
	return v
}

// ---- errors

// mapError is the error a plugin sees for a database error: a platform
// error from the SQLSTATE, with Postgres's own first line but none of its
// detail, and a bare "permission denied" where the message would name an
// object the plugin cannot see.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var se *api.FailureError
	if errors.As(err, &se) || errors.Is(err, api.ErrInvalid) || errors.Is(err, api.ErrNotFound) {
		return err
	}
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.timeout", "the statement did not finish in time")
		case errors.Is(err, context.Canceled):
			return err
		}
		return api.Fail(uint64(status.Unavailable), "rookery.sql.unavailable", "database error: "+short(err.Error()))
	}
	msg := short(pe.Message)
	switch c := pe.Code; {
	case c == "42501" || c == "3F000" || c == "28000":
		return fmt.Errorf("%w: permission denied", api.ErrDenied)
	case c == "57014":
		return api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.timeout", "the statement was cancelled: it ran past its time limit")
	case c == "25P03":
		return api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.idle", "the transaction was idle for too long")
	case c == "55P03":
		return api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.lock", "a lock was not available in time")
	case c == "40001" || c == "40P01" || c == "23505" || c == "23503" || c == "23P01":
		return fmt.Errorf("%w: %s", api.ErrConflict, msg)
	case c == "28P01":
		return api.Fail(uint64(status.Unavailable), "rookery.sql.credential", "the plugin's database credential was refused")
	case strings.HasPrefix(c, "57P") || strings.HasPrefix(c, "08") || strings.HasPrefix(c, "53"):
		return api.Fail(uint64(status.Unavailable), "rookery.sql.unavailable", msg)
	}
	return fmt.Errorf("%w: %s", api.ErrInvalid, msg)
}

func short(m string) string {
	m, _, _ = strings.Cut(m, "\n")
	if len(m) > 300 {
		m = m[:300]
	}
	return m
}

// Package hooks serves the webhooks plugins declare, under
// contributes.webhooks: POST /hooks/<plugin>/<name> on a listener of its
// own, off unless an address is given. It is the one port Rookery opens
// to anyone, so bodies are bounded, every read and write has a timeout,
// and answers say no more than the status needs.
//
// A delivery is verified the way the webhook declares (verify.go), with
// the secret set for it (sealed); a replay of an accepted delivery, known
// by a hash of what its signature covers, is answered 200 and not
// delivered again. An accepted delivery goes to Deliver, which the
// extension host wires; without one, the webhook's job is enqueued as the
// plugin. The last deliveries of each webhook are kept for List.
package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/seal"
)

// Limits.
const (
	DefaultMaxBytes = 1 << 20
	MaxBytes        = 16 << 20
	// MaxPerPlugin is how many webhooks a plugin declares.
	MaxPerPlugin = 50
	// UnsignedPerMinute is how many deliveries a minute a webhook of
	// scheme none takes.
	UnsignedPerMinute = 120
	// ReplayKept is how long accepted deliveries are remembered, so a
	// body a signature without a timestamp covers is refused again.
	ReplayKept = 7 * 24 * time.Hour
	// Kept is how many of the other deliveries of a webhook are kept.
	Kept = 50
	// Shown is how many deliveries List gives a webhook.
	Shown = 10
)

// hidden are headers never handed on.
var hidden = map[string]bool{"Authorization": true, "Cookie": true, "Proxy-Authorization": true}

// Delivery is an accepted delivery.
type Delivery struct {
	ID         [16]byte
	Plugin     string
	Name       string
	Job        string // the webhook's kind of job, <plugin>.<job>
	DeliveryID string // the provider's, when it sends one
	ReceivedAt time.Time
	Headers    map[string]string // lower case, without credentials
	Body       []byte
}

// Response is what Deliver did; Status 0 is 202 Accepted.
type Response struct {
	Status int
	Job    *[16]byte
}

// DeliverFunc hands a delivery to its plugin.
type DeliverFunc func(ctx context.Context, plugin, name string, d Delivery) (Response, error)

// Options configure Open.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	Key      *seal.Key
	Log      *slog.Logger
	// Addr is the listener's address, such as ":8443"; "" leaves it off.
	Addr string
	// Deliver hands accepted deliveries on; nil enqueues the webhook's
	// job.
	Deliver DeliverFunc
	// Now is the clock; time.Now by default.
	Now func() time.Time
}

// Hooks are the webhooks.
type Hooks struct {
	o Options

	mu       sync.Mutex
	unsigned map[string]*window // per webhook, scheme none
	refused  map[string]*window // per webhook, refusals written
	ln       net.Listener
}

type window struct {
	start time.Time
	n     int
}

// Open makes the webhooks.
func Open(o Options) (*Hooks, error) {
	if o.Pool == nil || o.Platform == nil || o.Key == nil {
		return nil, errors.New("hooks: a pool, the platform and a key are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Hooks{o: o, unsigned: map[string]*window{}, refused: map[string]*window{}}, nil
}

// Declared is a webhook in a plugin's manifest.
type Declared struct {
	ID       string `json:"id"`
	Job      string `json:"job"`
	Verify   Verify `json:"verify"`
	MaxBytes int    `json:"maxBytes"`
}

// DeclaredOf reads the webhooks of a manifest.
func DeclaredOf(manifest []byte) ([]Declared, error) {
	var m struct {
		Contributes struct {
			Webhooks []Declared `json:"webhooks"`
		} `json:"contributes"`
	}
	if len(manifest) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: the manifest: %v", api.ErrInvalid, err)
	}
	return m.Contributes.Webhooks, nil
}

func checkName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
		if !ok {
			return false
		}
	}
	return true
}

func kindOf(plugin, job string) string {
	if strings.HasPrefix(job, plugin+".") {
		return job
	}
	return plugin + "." + strings.TrimPrefix(job, plugin+"/")
}

// Declare sets the webhooks a plugin declares, keeping the secrets of
// those it declared before and dropping those it no longer declares.
func (h *Hooks) Declare(ctx context.Context, plugin string, manifest []byte) error {
	ds, err := DeclaredOf(manifest)
	if err != nil {
		return err
	}
	if len(ds) > MaxPerPlugin {
		return fmt.Errorf("%w: a plugin declares at most %d webhooks", api.ErrInvalid, MaxPerPlugin)
	}
	names := []string{}
	for _, d := range ds {
		if !checkName(d.ID) {
			return fmt.Errorf("%w: the webhook id %q is not 1 to 64 lower case letters, digits, -, _ or dots", api.ErrInvalid, d.ID)
		}
		if d.Job == "" {
			return fmt.Errorf("%w: the webhook %s names no job", api.ErrInvalid, d.ID)
		}
		if err := d.Verify.Check(); err != nil {
			return fmt.Errorf("%w: the webhook %s: %v", api.ErrInvalid, d.ID, err)
		}
		if d.MaxBytes < 0 || d.MaxBytes > MaxBytes {
			return fmt.Errorf("%w: the webhook %s takes at most %d bytes", api.ErrInvalid, d.ID, MaxBytes)
		}
		names = append(names, d.ID)
	}
	return dbtx.Begin(ctx, h.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.webhooks WHERE plugin = $1 AND NOT (name = ANY ($2))", plugin, names); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.webhook_deliveries WHERE plugin = $1 AND NOT (name = ANY ($2))", plugin, names); err != nil {
			return err
		}
		for _, d := range ds {
			v, _ := json.Marshal(d.Verify)
			max := d.MaxBytes
			if max == 0 {
				max = DefaultMaxBytes
			}
			if _, err := tx.Exec(ctx, `INSERT INTO rookery.webhooks (plugin, name, job, verify, max_bytes) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (plugin, name) DO UPDATE SET job = EXCLUDED.job, verify = EXCLUDED.verify, max_bytes = EXCLUDED.max_bytes, updated_at = now()`,
				plugin, d.ID, kindOf(plugin, d.Job), v, max); err != nil {
				return err
			}
		}
		return nil
	})
}

// Forget removes a plugin's webhooks, their secrets and deliveries.
func (h *Hooks) Forget(ctx context.Context, plugin string) error {
	return dbtx.Begin(ctx, h.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.webhooks WHERE plugin = $1", plugin); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM rookery.webhook_deliveries WHERE plugin = $1", plugin)
		return err
	})
}

func sealContext(plugin, name string) string { return "rookery.webhook:" + plugin + "/" + name }

// SetSecret sets the secret a webhook checks its deliveries with (nil or
// empty clears it); ErrNotFound for a webhook that is not declared. It is
// the Webhooks.setSecret method of rookery.plugins.
func (h *Hooks) SetSecret(ctx context.Context, plugin, name string, secret []byte) error {
	var sealed []byte
	if len(secret) > 0 {
		if len(secret) > 4096 {
			return fmt.Errorf("%w: a webhook's secret is at most 4096 bytes", api.ErrInvalid)
		}
		sealed = h.o.Key.Seal(secret, sealContext(plugin, name))
	}
	t, err := dbtx.On(ctx, h.o.Pool).Exec(ctx, "UPDATE rookery.webhooks SET secret = $3, updated_at = now() WHERE plugin = $1 AND name = $2", plugin, name, sealed)
	if err != nil {
		return err
	}
	if t.RowsAffected() == 0 {
		return fmt.Errorf("%w: plugin %s declares no webhook %s", api.ErrNotFound, plugin, name)
	}
	return nil
}

// DeliveryInfo is one delivery as List shows it.
type DeliveryInfo struct {
	At      time.Time
	Status  int
	Outcome string // accepted, duplicate or refused
	Reason  string
	Bytes   int
}

// Webhook is a webhook as List shows it.
type Webhook struct {
	Plugin    string
	Name      string
	Path      string
	Job       string
	Scheme    string
	MaxBytes  int
	Ready     bool // the listener is on and, unless the scheme is none, the secret is set
	HasSecret bool
	// Deliveries are the last ones, newest first.
	Deliveries []DeliveryInfo
}

// Listening reports whether the listener is on.
func (h *Hooks) Listening() bool { return h.o.Addr != "" }

// Path is a webhook's path.
func Path(plugin, name string) string { return "/hooks/" + plugin + "/" + name }

// List is the webhooks of every plugin (or of one), by plugin and name,
// with their last deliveries. It is the Webhooks.list method of
// rookery.plugins.
func (h *Hooks) List(ctx context.Context, plugin string) ([]Webhook, error) {
	rows, err := dbtx.On(ctx, h.o.Pool).Query(ctx, `SELECT plugin, name, job, verify->>'scheme', max_bytes, secret IS NOT NULL FROM rookery.webhooks
		WHERE $1 = '' OR plugin = $1 ORDER BY plugin, name`, plugin)
	if err != nil {
		return nil, err
	}
	out := []Webhook{}
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(&w.Plugin, &w.Name, &w.Job, &w.Scheme, &w.MaxBytes, &w.HasSecret); err != nil {
			rows.Close()
			return nil, err
		}
		w.Path = Path(w.Plugin, w.Name)
		w.Ready = h.Listening() && (w.HasSecret || w.Scheme == SchemeNone)
		w.Deliveries = []DeliveryInfo{}
		out = append(out, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		rows, err := dbtx.On(ctx, h.o.Pool).Query(ctx, `SELECT received_at, status, outcome, coalesce(reason, ''), bytes FROM rookery.webhook_deliveries
			WHERE plugin = $1 AND name = $2 ORDER BY received_at DESC LIMIT $3`, out[i].Plugin, out[i].Name, Shown)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d DeliveryInfo
			if err := rows.Scan(&d.At, &d.Status, &d.Outcome, &d.Reason, &d.Bytes); err != nil {
				rows.Close()
				return nil, err
			}
			out[i].Deliveries = append(out[i].Deliveries, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- the listener

// Handler is the /hooks handler.
func (h *Hooks) Handler() http.Handler { return http.HandlerFunc(h.serve) }

// Run serves the listener, when it has an address, and prunes old
// deliveries, until ctx ends. Only the leader runs it.
func (h *Hooks) Run(ctx context.Context) error {
	errc := make(chan error, 1)
	var srv *http.Server
	if h.o.Addr != "" {
		ln, err := net.Listen("tcp", h.o.Addr)
		if err != nil {
			return fmt.Errorf("hooks: the listener: %w", err)
		}
		h.mu.Lock()
		h.ln = ln
		h.mu.Unlock()
		srv = &http.Server{
			Handler:           h.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    32 << 10,
			ErrorLog:          slog.NewLogLogger(h.o.Log.Handler(), slog.LevelDebug),
		}
		go func() { errc <- srv.Serve(ln) }()
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	h.prune(ctx)
	for {
		select {
		case <-ctx.Done():
			if srv != nil {
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(sctx)
			}
			return nil
		case err := <-errc:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return fmt.Errorf("hooks: the listener: %w", err)
		case <-t.C:
			h.prune(ctx)
		}
	}
}

// Addr is the listener's address once Run listens, or nil.
func (h *Hooks) Addr() net.Addr {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln == nil {
		return nil
	}
	return h.ln.Addr()
}

// prune forgets accepted deliveries past ReplayKept and the others past
// the newest Kept of each webhook.
func (h *Hooks) prune(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := dbtx.On(ctx, h.o.Pool).Exec(ctx, "DELETE FROM rookery.webhook_deliveries WHERE received_at < $1", h.o.Now().Add(-ReplayKept)); err != nil {
		h.o.Log.Warn("cannot prune webhook deliveries", "err", err)
	}
	if _, err := dbtx.On(ctx, h.o.Pool).Exec(ctx, `DELETE FROM rookery.webhook_deliveries d USING (
		SELECT id, row_number() OVER (PARTITION BY plugin, name ORDER BY received_at DESC) AS n
		FROM rookery.webhook_deliveries WHERE outcome <> 'accepted') o WHERE d.id = o.id AND o.n > $1`, Kept); err != nil {
		h.o.Log.Warn("cannot prune webhook deliveries", "err", err)
	}
}

// answer writes a status with a short JSON body that says nothing more.
func answer(w http.ResponseWriter, status int, body map[string]any) {
	if body == nil {
		body = map[string]any{"error": strings.ToLower(http.StatusText(status))}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// allow counts one in a minute's window and reports whether it is within
// n.
func (h *Hooks) allow(m map[string]*window, key string, n int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.o.Now()
	w := m[key]
	if w == nil || now.Sub(w.start) >= time.Minute {
		if len(m) > 10000 {
			clear(m)
		}
		w = &window{start: now}
		m[key] = w
	}
	w.n++
	return w.n <= n
}

type hook struct {
	plugin, name, job string
	verify            Verify
	maxBytes          int
	secret            []byte
}

func (h *Hooks) find(ctx context.Context, plugin, name string) (*hook, error) {
	x := &hook{plugin: plugin, name: name}
	var v, sealed []byte
	err := dbtx.On(ctx, h.o.Pool).QueryRow(ctx, "SELECT job, verify, max_bytes, secret FROM rookery.webhooks WHERE plugin = $1 AND name = $2", plugin, name).
		Scan(&x.job, &v, &x.maxBytes, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(v, &x.verify); err != nil {
		return nil, err
	}
	if sealed != nil {
		if x.secret, err = h.o.Key.Open(sealed, sealContext(plugin, name)); err != nil {
			return nil, err
		}
	}
	return x, nil
}

// record keeps a delivery's outcome. Refusals are written at most a few
// a minute per webhook, as anyone may send them.
func (h *Hooks) record(ctx context.Context, x *hook, status int, outcome, reason, key string, n int) {
	if outcome != "accepted" && !h.allow(h.refused, x.plugin+"/"+x.name, 30) {
		return
	}
	if _, err := dbtx.On(ctx, h.o.Pool).Exec(ctx, `INSERT INTO rookery.webhook_deliveries (id, plugin, name, status, outcome, reason, replay_key, bytes, received_at)
		VALUES ($1, $2, $3, $4, $5, nullif($6, ''), nullif($7, ''), $8, $9)`, ids.New(), x.plugin, x.name, status, outcome, reason, key, n, h.o.Now()); err != nil {
		h.o.Log.Warn("cannot record a webhook delivery", "plugin", x.plugin, "webhook", x.name, "err", err)
	}
}

func (h *Hooks) serve(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/hooks/")
	plugin, name, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || !checkName(plugin) || !checkName(name) || strings.Contains(name, "/") {
		answer(w, http.StatusNotFound, nil)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		answer(w, http.StatusMethodNotAllowed, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	x, err := h.find(ctx, plugin, name)
	if err != nil {
		h.o.Log.Error("cannot read a webhook", "plugin", plugin, "webhook", name, "err", err)
		answer(w, http.StatusServiceUnavailable, nil)
		return
	}
	if x == nil {
		answer(w, http.StatusNotFound, nil)
		return
	}
	unsigned := x.verify.Scheme == SchemeNone
	if unsigned && !h.allow(h.unsigned, plugin+"/"+name, UnsignedPerMinute) {
		h.record(ctx, x, http.StatusTooManyRequests, "refused", "too many deliveries this minute", "", 0)
		w.Header().Set("Retry-After", "60")
		answer(w, http.StatusTooManyRequests, nil)
		return
	}
	if r.ContentLength > int64(x.maxBytes) {
		h.record(ctx, x, http.StatusRequestEntityTooLarge, "refused", fmt.Sprintf("the body is larger than %d bytes", x.maxBytes), "", int(min(r.ContentLength, 1<<31-1)))
		answer(w, http.StatusRequestEntityTooLarge, nil)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(x.maxBytes)))
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			h.record(ctx, x, http.StatusRequestEntityTooLarge, "refused", fmt.Sprintf("the body is larger than %d bytes", x.maxBytes), "", x.maxBytes+1)
			answer(w, http.StatusRequestEntityTooLarge, nil)
			return
		}
		answer(w, http.StatusBadRequest, nil)
		return
	}
	if !unsigned && x.secret == nil {
		h.record(ctx, x, http.StatusServiceUnavailable, "refused", "the webhook's secret is not set", "", len(body))
		answer(w, http.StatusServiceUnavailable, nil)
		return
	}
	v, err := x.verify.Verify(x.secret, r.Header, body, h.o.Now())
	if err != nil {
		h.record(ctx, x, http.StatusUnauthorized, "refused", err.Error(), "", len(body))
		answer(w, http.StatusUnauthorized, nil)
		return
	}
	// Claim the replay key: a second delivery of the same is a duplicate.
	id := ids.New()
	now := h.o.Now()
	_, err = dbtx.On(ctx, h.o.Pool).Exec(ctx, `INSERT INTO rookery.webhook_deliveries (id, plugin, name, status, outcome, replay_key, bytes, received_at)
		VALUES ($1, $2, $3, 202, 'accepted', nullif($4, ''), $5, $6)`, id, plugin, name, v.ReplayKey, len(body), now)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		h.record(ctx, x, http.StatusOK, "duplicate", "a replay of an accepted delivery", "", len(body))
		answer(w, http.StatusOK, map[string]any{"duplicate": true})
		return
	}
	if err != nil {
		h.o.Log.Error("cannot record a webhook delivery", "plugin", plugin, "webhook", name, "err", err)
		answer(w, http.StatusServiceUnavailable, nil)
		return
	}
	hdrs := map[string]string{}
	for k, vs := range r.Header {
		if !hidden[k] && len(vs) > 0 {
			hdrs[strings.ToLower(k)] = strings.Join(vs, ", ")
		}
	}
	d := Delivery{ID: id, Plugin: plugin, Name: name, Job: x.job, DeliveryID: v.DeliveryID, ReceivedAt: now, Headers: hdrs, Body: body}
	resp, err := h.deliver(ctx, plugin, name, d)
	if err != nil {
		// Not delivered: forget the claim, so the sender's retry is taken.
		_, _ = dbtx.On(ctx, h.o.Pool).Exec(context.WithoutCancel(ctx), "DELETE FROM rookery.webhook_deliveries WHERE id = $1", id)
		h.record(ctx, x, http.StatusServiceUnavailable, "refused", "it could not be delivered", "", len(body))
		h.o.Log.Warn("cannot deliver a webhook delivery", "plugin", plugin, "webhook", name, "err", err)
		answer(w, http.StatusServiceUnavailable, nil)
		return
	}
	status := resp.Status
	if status == 0 {
		status = http.StatusAccepted
	}
	if status != http.StatusAccepted {
		_, _ = dbtx.On(ctx, h.o.Pool).Exec(ctx, "UPDATE rookery.webhook_deliveries SET status = $2 WHERE id = $1", id, status)
	}
	out := map[string]any{"accepted": true}
	if resp.Job != nil {
		out["job"] = ids.Hex(*resp.Job)
	}
	answer(w, status, out)
}

func (h *Hooks) deliver(ctx context.Context, plugin, name string, d Delivery) (Response, error) {
	if h.o.Deliver != nil {
		return h.o.Deliver(ctx, plugin, name, d)
	}
	// The job gets the body, read as JSON when it says it is.
	var body any = string(d.Body)
	var text any = string(d.Body)
	if strings.Contains(d.Headers["content-type"], "json") {
		var parsed any
		if json.Unmarshal(d.Body, &parsed) == nil {
			body, text = parsed, nil
		}
	}
	headers := map[string]any{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	j, err := h.o.Platform.Jobs().Enqueue(ctx, api.NewJob{Kind: d.Job, MaxAttempts: 1, CreatedBy: "plugin:" + plugin,
		IdempotencyKey: "webhook:" + ids.Hex(d.ID),
		Params: api.Values{"webhook": plugin + "." + name, "deliveryId": d.DeliveryID, "receivedAt": d.ReceivedAt,
			"headers": headers, "body": body, "text": text}})
	if err != nil {
		return Response{}, err
	}
	return Response{Job: &j.ID}, nil
}

package hooks_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/hooks"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

var now = time.Unix(1_800_000_000, 0)

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestVerify(t *testing.T) {
	key := []byte("It's a Secret to Everybody")
	body := []byte("Hello, World!")
	gh := hooks.Verify{Scheme: "github"}
	// GitHub's documented example.
	sig := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	v, err := gh.Verify(key, hdr("X-Hub-Signature-256", sig, "X-GitHub-Delivery", "d-1"), body, now)
	if err != nil || v.DeliveryID != "d-1" || v.ReplayKey == "" {
		t.Fatalf("github: %+v %v", v, err)
	}
	// The delivery id is not signed: another one is the same delivery.
	v2, _ := gh.Verify(key, hdr("X-Hub-Signature-256", sig, "X-GitHub-Delivery", "d-2"), body, now)
	if v2.ReplayKey != v.ReplayKey {
		t.Fatal("a new delivery id made a new replay key")
	}
	if _, err := gh.Verify(key, hdr("X-Hub-Signature-256", sig), []byte("Hello, World?"), now); err == nil {
		t.Fatal("a changed body verified")
	}
	if _, err := gh.Verify(nil, hdr("X-Hub-Signature-256", sig), body, now); err == nil {
		t.Fatal("no secret verified")
	}

	ts := strconv.FormatInt(now.Unix(), 10)
	old := strconv.FormatInt(now.Unix()-301, 10)
	stripe := hooks.Verify{Scheme: "stripe"}
	s := hex.EncodeToString(hooks.Sign("sha256", key, []byte(ts), []byte("."), body))
	if _, err := stripe.Verify(key, hdr("Stripe-Signature", "t="+ts+",v1=00,v1="+s), body, now); err != nil {
		t.Fatalf("stripe: %v", err)
	}
	so := hex.EncodeToString(hooks.Sign("sha256", key, []byte(old), []byte("."), body))
	if _, err := stripe.Verify(key, hdr("Stripe-Signature", "t="+old+",v1="+so), body, now); err == nil {
		t.Fatal("stripe: an old timestamp verified")
	}

	slack := hooks.Verify{Scheme: "slack"}
	s = "v0=" + hex.EncodeToString(hooks.Sign("sha256", key, []byte("v0:"), []byte(ts), []byte(":"), body))
	if _, err := slack.Verify(key, hdr("X-Slack-Request-Timestamp", ts, "X-Slack-Signature", s), body, now); err != nil {
		t.Fatalf("slack: %v", err)
	}

	std := hooks.Verify{Scheme: "standard"}
	raw := []byte("0123456789abcdef0123456789abcdef")
	secret := []byte("whsec_" + base64.StdEncoding.EncodeToString(raw))
	s = base64.StdEncoding.EncodeToString(hooks.Sign("sha256", raw, []byte("msg_1."+ts+"."), body))
	v, err = std.Verify(secret, hdr("Webhook-Id", "msg_1", "Webhook-Timestamp", ts, "Webhook-Signature", "v1,AAAA v1,"+s), body, now)
	if err != nil || v.DeliveryID != "msg_1" {
		t.Fatalf("standard: %+v %v", v, err)
	}

	hm := hooks.Verify{Scheme: "hmac", Algorithm: "sha512", Header: "X-Sig", Prefix: "sha512=", Encoding: "base64", TimestampHeader: "X-Ts", DeliveryHeader: "X-Id"}
	s = "sha512=" + base64.StdEncoding.EncodeToString(hooks.Sign("sha512", key, []byte(ts+"."), body))
	v, err = hm.Verify(key, hdr("X-Sig", s, "X-Ts", ts, "X-Id", "7"), body, now)
	if err != nil || v.DeliveryID != "7" {
		t.Fatalf("hmac: %+v %v", v, err)
	}
	if _, err := hm.Verify(key, hdr("X-Sig", s, "X-Ts", old), body, now); err == nil {
		t.Fatal("hmac: an old timestamp verified")
	}
	if v, err := (hooks.Verify{Scheme: "none"}).Verify(nil, http.Header{}, body, now); err != nil || v.ReplayKey != "" {
		t.Fatalf("none: %+v %v", v, err)
	}
	for _, bad := range []hooks.Verify{{Scheme: "nope"}, {Scheme: "hmac", Algorithm: "md5"}, {Scheme: "hmac", Encoding: "base32"}} {
		if bad.Check() == nil {
			t.Fatalf("%+v checked", bad)
		}
	}
}

type deliveries struct {
	mu   sync.Mutex
	got  []hooks.Delivery
	fail bool
}

func (d *deliveries) deliver(_ context.Context, _, _ string, x hooks.Delivery) (hooks.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return hooks.Response{}, errors.New("the host is away")
	}
	d.got = append(d.got, x)
	return hooks.Response{}, nil
}

func (d *deliveries) n() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.got) }

const manifest = `[
	{"id": "push", "job": "sync", "verify": {"scheme": "github"}, "maxBytes": 64},
	{"id": "ping", "job": "ping", "verify": {"scheme": "none"}}]`

func declared(s string) []hooks.Declared {
	var ds []hooks.Declared
	if err := json.Unmarshal([]byte(s), &ds); err != nil {
		panic(err)
	}
	return ds
}

func open(t *testing.T, o hooks.Options) (context.Context, *store.Store, *hooks.Hooks) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	o.Pool, o.Platform, o.Key = st.Pool(), st, key
	h, err := hooks.Open(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Declare(ctx, "gitsync", declared(manifest)); err != nil {
		t.Fatal(err)
	}
	return ctx, st, h
}

func post(t *testing.T, url string, h http.Header, body []byte) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestListener(t *testing.T) {
	d := &deliveries{}
	ctx, _, h := open(t, hooks.Options{Deliver: d.deliver, Addr: "127.0.0.1:0"})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	key := []byte("s3cret")
	body := []byte(`{"ref":"main"}`)
	signed := hdr("X-Hub-Signature-256", "sha256="+hex.EncodeToString(hooks.Sign("sha256", key, body)),
		"Content-Type", "application/json", "Authorization", "Bearer x")

	if code, _ := post(t, srv.URL+"/hooks/gitsync/nope", signed, body); code != 404 {
		t.Fatalf("an unknown webhook: %d", code)
	}
	if code, _ := post(t, srv.URL+"/hooks/gitsync/push", signed, body); code != 503 {
		t.Fatalf("no secret: %d", code)
	}
	if err := h.SetSecret(ctx, "gitsync", "nope", key); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a secret for nothing: %v", err)
	}
	if err := h.SetSecret(ctx, "gitsync", "push", key); err != nil {
		t.Fatal(err)
	}
	code, out := post(t, srv.URL+"/hooks/gitsync/push", signed, body)
	if code != 202 || d.n() != 1 {
		t.Fatalf("accepted: %d %s", code, out)
	}
	got := d.got[0]
	if got.Job != "gitsync.sync" || string(got.Body) != string(body) || got.Headers["authorization"] != "" || got.Headers["content-type"] == "" {
		t.Fatalf("delivered %+v", got)
	}
	// A replay is answered and not delivered again.
	if code, out := post(t, srv.URL+"/hooks/gitsync/push", signed, body); code != 200 || !strings.Contains(out, "duplicate") || d.n() != 1 {
		t.Fatalf("a replay: %d %s", code, out)
	}
	bad := hdr("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	if code, out := post(t, srv.URL+"/hooks/gitsync/push", bad, []byte("{}")); code != 401 || strings.Contains(out, "signature") {
		t.Fatalf("a bad signature: %d %s", code, out)
	}
	if code, _ := post(t, srv.URL+"/hooks/gitsync/push", signed, bytes.Repeat([]byte("x"), 65)); code != 413 {
		t.Fatalf("too large: %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/hooks/gitsync/push", nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 405 {
		t.Fatalf("a GET: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	// A delivery that cannot be handed on is not remembered: a retry is
	// taken.
	other := []byte(`{"ref":"dev"}`)
	sh := hdr("X-Hub-Signature-256", "sha256="+hex.EncodeToString(hooks.Sign("sha256", key, other)))
	d.mu.Lock()
	d.fail = true
	d.mu.Unlock()
	if code, _ := post(t, srv.URL+"/hooks/gitsync/push", sh, other); code != 503 {
		t.Fatalf("not delivered: %d", code)
	}
	d.mu.Lock()
	d.fail = false
	d.mu.Unlock()
	if code, _ := post(t, srv.URL+"/hooks/gitsync/push", sh, other); code != 202 || d.n() != 2 {
		t.Fatalf("retried: %d", code)
	}
	// Unsigned: anyone may send, a few a minute.
	for i := range hooks.UnsignedPerMinute {
		if code, _ := post(t, srv.URL+"/hooks/gitsync/ping", nil, []byte(fmt.Sprint(i))); code != 202 {
			t.Fatalf("ping %d: %d", i, code)
		}
	}
	if code, _ := post(t, srv.URL+"/hooks/gitsync/ping", nil, nil); code != 429 {
		t.Fatalf("too many: %d", code)
	}

	ws, err := h.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[1].Name != "push" || !ws[1].HasSecret || !ws[1].Ready || ws[0].HasSecret || !ws[0].Ready || len(ws[1].Deliveries) != 7 ||
		ws[1].Deliveries[0].Status != 202 || ws[1].Path != "/hooks/gitsync/push" || len(ws[0].Deliveries) != hooks.Shown {
		t.Fatalf("list %+v", ws)
	}
	// Declared again without ping: ping goes, push keeps its secret.
	if err := h.Declare(ctx, "gitsync", declared(`[{"id": "push", "job": "sync", "verify": {"scheme": "github"}}]`)); err != nil {
		t.Fatal(err)
	}
	ws, _ = h.List(ctx, "gitsync")
	if len(ws) != 1 || !ws[0].HasSecret || ws[0].MaxBytes != hooks.DefaultMaxBytes {
		t.Fatalf("declared again %+v", ws)
	}
	if err := h.Declare(ctx, "gitsync", declared(`[{"id": "x", "job": "sync", "verify": {"scheme": "md5"}}]`)); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad scheme: %v", err)
	}
	if err := h.Forget(ctx, "gitsync"); err != nil {
		t.Fatal(err)
	}
	if ws, _ := h.List(ctx, ""); len(ws) != 0 {
		t.Fatalf("forgotten %+v", ws)
	}
}

func TestRunEnqueues(t *testing.T) {
	ctx, st, h := open(t, hooks.Options{Addr: "127.0.0.1:0"})
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- h.Run(run) }()
	deadline := time.Now().Add(5 * time.Second)
	for h.Addr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("no listener")
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, out := post(t, "http://"+h.Addr().String()+"/hooks/gitsync/ping", hdr("Content-Type", "application/json"), []byte(`{"n": 1}`))
	if code != 202 || !strings.Contains(out, "job") {
		t.Fatalf("ping: %d %s", code, out)
	}
	p, err := st.Jobs().List(ctx, api.JobQuery{Kinds: []string{"gitsync.ping"}})
	if err != nil || len(p.Jobs) != 1 || p.Jobs[0].CreatedBy != "plugin:gitsync" || p.Jobs[0].Params["webhook"] != "gitsync.ping" {
		t.Fatalf("jobs %+v %v", p.Jobs, err)
	}
	if b, ok := p.Jobs[0].Params["body"].(map[string]any); !ok || fmt.Sprint(b["n"]) != "1" {
		t.Fatalf("body %#v", p.Jobs[0].Params["body"])
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

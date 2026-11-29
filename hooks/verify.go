package hooks

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Schemes a webhook verifies its deliveries by.
const (
	SchemeNone     = "none"
	SchemeGitHub   = "github"
	SchemeStripe   = "stripe"
	SchemeSlack    = "slack"
	SchemeStandard = "standard" // Standard Webhooks (Svix)
	SchemeHMAC     = "hmac"
)

// DefaultTolerance is how far a signed timestamp may be from now.
const DefaultTolerance = 300 * time.Second

// Verify is how a webhook verifies deliveries, as its manifest declares.
type Verify struct {
	Scheme string `json:"scheme"`
	// hmac: sha256 (the default), sha1 or sha512.
	Algorithm string `json:"algorithm,omitempty"`
	// hmac: the header with the signature; X-Signature by default.
	Header string `json:"header,omitempty"`
	// hmac: text before the signature, such as sha256=.
	Prefix string `json:"prefix,omitempty"`
	// hmac: hex (the default) or base64.
	Encoding string `json:"encoding,omitempty"`
	// hmac: a header with a unix timestamp; the signature is then over
	// <timestamp>.<body>.
	TimestampHeader string `json:"timestampHeader,omitempty"`
	// hmac: a header with the delivery's id, told to the job.
	DeliveryHeader string `json:"deliveryHeader,omitempty"`
	// How old a timestamp may be, in seconds; 300 by default.
	ToleranceSecs uint32 `json:"toleranceSecs,omitempty"`
}

// Check refuses a declaration that cannot work.
func (v Verify) Check() error {
	switch v.Scheme {
	case SchemeNone, SchemeGitHub, SchemeStripe, SchemeSlack, SchemeStandard:
	case SchemeHMAC:
		if _, err := algorithm(v.Algorithm); err != nil {
			return err
		}
		if v.Encoding != "" && v.Encoding != "hex" && v.Encoding != "base64" {
			return fmt.Errorf("the encoding %q is not hex or base64", v.Encoding)
		}
	default:
		return fmt.Errorf("the scheme %q is not none, github, stripe, slack, standard or hmac", v.Scheme)
	}
	return nil
}

// Verified is what a verified delivery tells.
type Verified struct {
	// ReplayKey is what a replay of the delivery shares with it: a hash
	// of the scheme and of what the signature covers, never of anything
	// a sender may change without the secret. "" for scheme none.
	ReplayKey string
	// DeliveryID is the provider's id of the delivery, when it sends one.
	// Unless the signature covers it, anyone may change it.
	DeliveryID string
}

var errBad = errors.New("the signature does not match")

// replayKey hashes the scheme and the parts, each with its length so two
// splits of the same bytes differ.
func replayKey(scheme string, parts ...[]byte) string {
	h := sha256.New()
	h.Write([]byte(scheme))
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func algorithm(name string) (func() hash.Hash, error) {
	switch name {
	case "", "sha256":
		return sha256.New, nil
	case "sha1":
		return sha1.New, nil
	case "sha512":
		return sha512.New, nil
	}
	return nil, fmt.Errorf("the algorithm %q is not sha1, sha256 or sha512", name)
}

// Sign is the HMAC of the parts under key, as a sender makes it.
func Sign(alg string, key []byte, parts ...[]byte) []byte {
	h, err := algorithm(alg)
	if err != nil {
		h = sha256.New
	}
	m := hmac.New(h, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

// matches reports in constant time whether sig is the HMAC of the parts.
func matches(alg string, key []byte, sig []byte, parts ...[]byte) bool {
	return hmac.Equal(Sign(alg, key, parts...), sig)
}

func header(h http.Header, name string) string { return strings.TrimSpace(h.Get(name)) }

func need(h http.Header, name string) (string, error) {
	if v := header(h, name); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("the %s header is missing", strings.ToLower(name))
}

func fresh(ts string, now time.Time, tolerance time.Duration) error {
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("the timestamp %q is not a number", ts)
	}
	d := now.Unix() - t
	if d < 0 {
		d = -d
	}
	if d > int64(tolerance/time.Second) {
		return fmt.Errorf("the timestamp is more than %d s away from now; a replay or a wrong clock", int64(tolerance/time.Second))
	}
	return nil
}

// Verify verifies a delivery with the webhook's secret (nil only for
// scheme none) at now. The error says why it is refused.
func (v Verify) Verify(secret []byte, h http.Header, body []byte, now time.Time) (Verified, error) {
	tolerance := DefaultTolerance
	if v.ToleranceSecs > 0 {
		tolerance = time.Duration(v.ToleranceSecs) * time.Second
	}
	if v.Scheme != SchemeNone && secret == nil {
		return Verified{}, errors.New("the webhook's secret is not set")
	}
	switch v.Scheme {
	case SchemeNone:
		return Verified{}, nil
	case SchemeGitHub:
		sig, err := need(h, "X-Hub-Signature-256")
		if err != nil {
			return Verified{}, err
		}
		x, ok := strings.CutPrefix(sig, "sha256=")
		if !ok {
			return Verified{}, errors.New("the signature is not sha256=<hex>")
		}
		b, err := hex.DecodeString(x)
		if err != nil {
			return Verified{}, errors.New("the signature is not hex")
		}
		if !matches("sha256", secret, b, body) {
			return Verified{}, errBad
		}
		return Verified{ReplayKey: replayKey("github", body), DeliveryID: header(h, "X-GitHub-Delivery")}, nil
	case SchemeStripe:
		sh, err := need(h, "Stripe-Signature")
		if err != nil {
			return Verified{}, err
		}
		var ts string
		var sigs []string
		for _, part := range strings.Split(sh, ",") {
			k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch k {
			case "t":
				ts = val
			case "v1":
				sigs = append(sigs, val)
			}
		}
		if ts == "" {
			return Verified{}, errors.New("the signature has no timestamp")
		}
		if err := fresh(ts, now, tolerance); err != nil {
			return Verified{}, err
		}
		for _, s := range sigs {
			if b, err := hex.DecodeString(s); err == nil && matches("sha256", secret, b, []byte(ts), []byte("."), body) {
				return Verified{ReplayKey: replayKey("stripe", []byte(ts), body)}, nil
			}
		}
		return Verified{}, errBad
	case SchemeSlack:
		ts, err := need(h, "X-Slack-Request-Timestamp")
		if err != nil {
			return Verified{}, err
		}
		if err := fresh(ts, now, tolerance); err != nil {
			return Verified{}, err
		}
		sig, err := need(h, "X-Slack-Signature")
		if err != nil {
			return Verified{}, err
		}
		x, ok := strings.CutPrefix(sig, "v0=")
		if !ok {
			return Verified{}, errors.New("the signature is not v0=<hex>")
		}
		b, err := hex.DecodeString(x)
		if err != nil {
			return Verified{}, errors.New("the signature is not hex")
		}
		if !matches("sha256", secret, b, []byte("v0:"), []byte(ts), []byte(":"), body) {
			return Verified{}, errBad
		}
		return Verified{ReplayKey: replayKey("slack", []byte(ts), body)}, nil
	case SchemeStandard:
		id, err := need(h, "Webhook-Id")
		if err != nil {
			return Verified{}, err
		}
		ts, err := need(h, "Webhook-Timestamp")
		if err != nil {
			return Verified{}, err
		}
		if err := fresh(ts, now, tolerance); err != nil {
			return Verified{}, err
		}
		sigs, err := need(h, "Webhook-Signature")
		if err != nil {
			return Verified{}, err
		}
		key := secret
		// whsec_<base64> secrets are the base64 of the key.
		if s, ok := strings.CutPrefix(string(secret), "whsec_"); ok {
			if k, err := base64.StdEncoding.DecodeString(s); err == nil {
				key = k
			}
		}
		for _, s := range strings.Split(sigs, " ") {
			x, ok := strings.CutPrefix(s, "v1,")
			if !ok {
				continue
			}
			if b, err := base64.StdEncoding.DecodeString(x); err == nil &&
				matches("sha256", key, b, []byte(id), []byte("."), []byte(ts), []byte("."), body) {
				// The id is signed: a provider's retry, with a new
				// timestamp, is the same delivery.
				return Verified{ReplayKey: replayKey("standard", []byte(id)), DeliveryID: id}, nil
			}
		}
		return Verified{}, errBad
	case SchemeHMAC:
		name := v.Header
		if name == "" {
			name = "X-Signature"
		}
		sig, err := need(h, name)
		if err != nil {
			return Verified{}, err
		}
		if v.Prefix != "" {
			var ok bool
			if sig, ok = strings.CutPrefix(sig, v.Prefix); !ok {
				return Verified{}, fmt.Errorf("the signature does not start with %s", v.Prefix)
			}
		}
		var b []byte
		if v.Encoding == "base64" {
			b, err = base64.StdEncoding.DecodeString(sig)
		} else {
			b, err = hex.DecodeString(sig)
		}
		if err != nil {
			return Verified{}, errors.New("the signature is not encoded as declared")
		}
		var ts string
		if v.TimestampHeader != "" {
			if ts, err = need(h, v.TimestampHeader); err != nil {
				return Verified{}, err
			}
			if err := fresh(ts, now, tolerance); err != nil {
				return Verified{}, err
			}
		}
		var ok bool
		if ts != "" {
			ok = matches(v.Algorithm, secret, b, []byte(ts), []byte("."), body)
		} else {
			ok = matches(v.Algorithm, secret, b, body)
		}
		if !ok {
			return Verified{}, errBad
		}
		out := Verified{ReplayKey: replayKey("hmac", body)}
		if ts != "" {
			out.ReplayKey = replayKey("hmac", []byte(ts), body)
		}
		if v.DeliveryHeader != "" {
			out.DeliveryID = header(h, v.DeliveryHeader)
		}
		return out, nil
	}
	return Verified{}, fmt.Errorf("the scheme %q is unknown", v.Scheme)
}

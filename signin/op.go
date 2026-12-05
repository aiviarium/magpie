package signin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/aiviarium/magpie/internal/ids"
)

// ClientID is the issuer's one client: a native public client, PKCE
// required, loopback redirects on any port.
const ClientID = "magpie-client"

// The issuer's lifetimes.
const (
	TokenLifetime   = 15 * time.Minute
	RefreshLifetime = 30 * 24 * time.Hour
	SessionIdle     = 12 * time.Hour
	SessionMax      = 7 * 24 * time.Hour
	requestLifetime = 10 * time.Minute
	devicePoll      = 5 * time.Second
)

// authParams are what a client asked for in an authorization request.
type authParams struct {
	ClientID      string   `json:"clientId"`
	RedirectURI   string   `json:"redirectUri"`
	State         string   `json:"state,omitempty"`
	Nonce         string   `json:"nonce,omitempty"`
	Scopes        []string `json:"scopes"`
	ResponseType  string   `json:"responseType"`
	ResponseMode  string   `json:"responseMode,omitempty"`
	CodeChallenge string   `json:"codeChallenge"`
	CodeMethod    string   `json:"codeMethod"`
	Prompt        []string `json:"prompt,omitempty"`
}

// authRequest is an authorization request as kept, an op.AuthRequest.
type authRequest struct {
	ID       [16]byte
	Request  authParams
	Account  [16]byte
	IsDone   bool
	AuthTime time.Time
	AMR      []string
}

func (r *authRequest) GetID() string          { return hex.EncodeToString(r.ID[:]) }
func (r *authRequest) GetACR() string         { return "" }
func (r *authRequest) GetAMR() []string       { return r.AMR }
func (r *authRequest) GetAudience() []string  { return []string{r.Request.ClientID} }
func (r *authRequest) GetAuthTime() time.Time { return r.AuthTime }
func (r *authRequest) GetClientID() string    { return r.Request.ClientID }
func (r *authRequest) GetNonce() string       { return r.Request.Nonce }
func (r *authRequest) GetRedirectURI() string { return r.Request.RedirectURI }
func (r *authRequest) GetScopes() []string    { return r.Request.Scopes }
func (r *authRequest) GetState() string       { return r.Request.State }
func (r *authRequest) Done() bool             { return r.IsDone }
func (r *authRequest) GetSubject() string     { return subject(r.Account, r.IsDone) }
func (r *authRequest) GetResponseType() oidc.ResponseType {
	return oidc.ResponseType(r.Request.ResponseType)
}
func (r *authRequest) GetResponseMode() oidc.ResponseMode {
	return oidc.ResponseMode(r.Request.ResponseMode)
}
func (r *authRequest) GetCodeChallenge() *oidc.CodeChallenge {
	return &oidc.CodeChallenge{Challenge: r.Request.CodeChallenge, Method: oidc.CodeChallengeMethod(r.Request.CodeMethod)}
}

// authTime is when a token request's person signed in.
func authTime(req op.TokenRequest) time.Time {
	if t, ok := req.(interface{ GetAuthTime() time.Time }); ok {
		return t.GetAuthTime()
	}
	return time.Time{}
}

func subject(id [16]byte, ok bool) string {
	if !ok {
		return ""
	}
	return hex.EncodeToString(id[:])
}

// refreshRequest is a refresh token's grant, an op.RefreshTokenRequest.
type refreshRequest struct {
	t      RefreshToken
	token  string
	scopes []string
}

func (r *refreshRequest) GetAMR() []string            { return r.t.AMR }
func (r *refreshRequest) GetAudience() []string       { return []string{r.t.ClientID} }
func (r *refreshRequest) GetAuthTime() time.Time      { return r.t.AuthTime }
func (r *refreshRequest) GetClientID() string         { return r.t.ClientID }
func (r *refreshRequest) GetScopes() []string         { return r.scopes }
func (r *refreshRequest) GetSubject() string          { return subject(r.t.Account, true) }
func (r *refreshRequest) SetCurrentScopes(s []string) { r.scopes = s }

// client is magpie-client.
type client struct{ redirects []string }

func (c *client) GetID() string                       { return ClientID }
func (c *client) RedirectURIs() []string              { return c.redirects }
func (c *client) PostLogoutRedirectURIs() []string    { return c.redirects }
func (c *client) ApplicationType() op.ApplicationType { return op.ApplicationTypeNative }
func (c *client) AuthMethod() oidc.AuthMethod         { return oidc.AuthMethodNone }
func (c *client) ResponseTypes() []oidc.ResponseType {
	return []oidc.ResponseType{oidc.ResponseTypeCode}
}
func (c *client) LoginURL(id string) string            { return "/login?id=" + id }
func (c *client) AccessTokenType() op.AccessTokenType  { return op.AccessTokenTypeJWT }
func (c *client) IDTokenLifetime() time.Duration       { return TokenLifetime }
func (c *client) DevMode() bool                        { return false }
func (c *client) IsScopeAllowed(string) bool           { return false }
func (c *client) IDTokenUserinfoClaimsAssertion() bool { return false }
func (c *client) ClockSkew() time.Duration             { return 0 }
func (c *client) RestrictAdditionalIdTokenScopes() func([]string) []string {
	return func(s []string) []string { return s }
}
func (c *client) RestrictAdditionalAccessTokenScopes() func([]string) []string {
	return func(s []string) []string { return s }
}
func (c *client) GrantTypes() []oidc.GrantType {
	return []oidc.GrantType{oidc.GrantTypeCode, oidc.GrantTypeRefreshToken, oidc.GrantTypeDeviceCode}
}

// storage is the issuer's op.Storage.
type storage struct{ i *Issuer }

var (
	_ op.Storage                        = storage{}
	_ op.DeviceAuthorizationStorage     = storage{}
	_ op.CanGetPrivateClaimsFromRequest = storage{}
)

func parseID(s string) ([16]byte, error) {
	var id [16]byte
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return id, ErrNotFound
	}
	copy(id[:], b)
	return id, nil
}

func (s storage) CreateAuthRequest(ctx context.Context, r *oidc.AuthRequest, _ string) (op.AuthRequest, error) {
	if r.CodeChallenge == "" || r.CodeChallengeMethod != oidc.CodeChallengeMethodS256 {
		return nil, oidc.ErrInvalidRequest().WithDescription("PKCE with S256 is required")
	}
	if r.ResponseType != oidc.ResponseTypeCode {
		return nil, oidc.ErrInvalidRequest().WithDescription("only the code flow is supported")
	}
	a := &authRequest{ID: ids.New(), Request: authParams{
		ClientID: r.ClientID, RedirectURI: r.RedirectURI, State: r.State, Nonce: r.Nonce, Scopes: r.Scopes,
		ResponseType: string(r.ResponseType), ResponseMode: string(r.ResponseMode),
		CodeChallenge: r.CodeChallenge, CodeMethod: string(r.CodeChallengeMethod), Prompt: r.Prompt,
	}}
	b, err := json.Marshal(a.Request)
	if err != nil {
		return nil, err
	}
	return a, s.i.store.SaveAuthRequest(ctx, a.ID, b, s.i.now().Add(requestLifetime))
}

func (s storage) AuthRequestByID(ctx context.Context, id string) (op.AuthRequest, error) {
	rid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	return authRequestOf(s.i.store.AuthRequest(ctx, rid, s.i.now()))
}

func (s storage) AuthRequestByCode(ctx context.Context, code string) (op.AuthRequest, error) {
	return authRequestOf(s.i.store.AuthRequestByCode(ctx, hash(code), s.i.now()))
}

func (s storage) SaveAuthCode(ctx context.Context, id, code string) error {
	rid, err := parseID(id)
	if err != nil {
		return err
	}
	return s.i.store.SetAuthCode(ctx, rid, hash(code))
}

func (s storage) DeleteAuthRequest(ctx context.Context, id string) error {
	rid, err := parseID(id)
	if err != nil {
		return err
	}
	return s.i.store.DeleteAuthRequest(ctx, rid)
}

// Access tokens are JWTs the store never sees: they work while it is down.
func (s storage) CreateAccessToken(context.Context, op.TokenRequest) (string, time.Time, error) {
	return ids.Hex(ids.New()), s.i.now().Add(TokenLifetime), nil
}

func (s storage) CreateAccessAndRefreshTokens(ctx context.Context, req op.TokenRequest, current string) (string, string, time.Time, error) {
	now := s.i.now()
	t := RefreshToken{Family: ids.New(), ClientID: ClientID, Scopes: req.GetScopes(), AuthTime: authTime(req), CreatedAt: now,
		Expires: now.Add(RefreshLifetime)}
	var err error
	if t.Account, err = parseID(req.GetSubject()); err != nil {
		return "", "", time.Time{}, err
	}
	if a, ok := req.(interface{ GetAMR() []string }); ok {
		t.AMR = a.GetAMR()
	}
	var old []byte
	if rr, ok := req.(*refreshRequest); ok {
		t.Family, old = rr.t.Family, rr.t.Hash
	}
	token := randomToken()
	t.Hash = hash(token)
	if err := s.i.store.CreateRefresh(ctx, t, old); err != nil {
		if errors.Is(err, ErrReused) {
			return "", "", time.Time{}, oidc.ErrInvalidGrant().WithDescription("the refresh token was used already")
		}
		return "", "", time.Time{}, err
	}
	id, exp, _ := s.CreateAccessToken(ctx, req)
	return id, token, exp, nil
}

func (s storage) TokenRequestByRefreshToken(ctx context.Context, token string) (op.RefreshTokenRequest, error) {
	t, err := s.i.store.Refresh(ctx, hash(token), s.i.now())
	if errors.Is(err, ErrReused) {
		s.i.log.Warn("a refresh token was used again; its sign-in is revoked", "account", subject(t.Account, true))
		s.i.audit(ctx, "", "signin.refreshReused", "user://"+subject(t.Account, true), nil, true)
		return nil, oidc.ErrInvalidGrant().WithDescription("the refresh token was used already")
	}
	if err != nil {
		return nil, op.ErrInvalidRefreshToken
	}
	return &refreshRequest{t: t, token: token, scopes: t.Scopes}, nil
}

func (s storage) TerminateSession(ctx context.Context, userID, clientID string) error {
	id, err := parseID(userID)
	if err != nil {
		return nil
	}
	return s.i.store.RevokeAccount(ctx, id, clientID)
}

func (s storage) GetRefreshTokenInfo(ctx context.Context, clientID, token string) (string, string, error) {
	t, err := s.i.store.Refresh(ctx, hash(token), s.i.now())
	if err != nil || t.ClientID != clientID {
		return "", "", op.ErrInvalidRefreshToken
	}
	return subject(t.Account, true), hex.EncodeToString(t.Hash), nil
}

// RevokeToken revokes a refresh token's whole sign-in. Access tokens are
// JWTs that live 15 minutes; there is nothing to revoke.
func (s storage) RevokeToken(ctx context.Context, tokenID, _, clientID string) *oidc.Error {
	h, err := hex.DecodeString(tokenID)
	if err != nil || len(h) != sha256.Size {
		return nil
	}
	if err := s.i.store.RevokeRefresh(ctx, h, clientID); err != nil {
		return oidc.ErrServerError().WithParent(err)
	}
	return nil
}

func (s storage) SigningKey(context.Context) (op.SigningKey, error) { return s.i.keys.current() }

func (s storage) SignatureAlgorithms(context.Context) ([]jose.SignatureAlgorithm, error) {
	return []jose.SignatureAlgorithm{jose.ES256}, nil
}

func (s storage) KeySet(context.Context) ([]op.Key, error) { return s.i.keys.public(), nil }

func (s storage) GetClientByClientID(_ context.Context, id string) (op.Client, error) {
	if id != ClientID {
		return nil, fmt.Errorf("no client %q", id)
	}
	return s.i.client, nil
}

func (s storage) AuthorizeClientIDSecret(context.Context, string, string) error {
	return errors.New("magpie-client has no secret")
}

func (s storage) SetUserinfoFromScopes(ctx context.Context, ui *oidc.UserInfo, userID, _ string, scopes []string) error {
	return s.userinfo(ctx, ui, userID, scopes)
}

func (s storage) SetUserinfoFromToken(ctx context.Context, ui *oidc.UserInfo, _, userID, _ string) error {
	return s.userinfo(ctx, ui, userID, []string{oidc.ScopeOpenID, oidc.ScopeProfile, oidc.ScopeEmail})
}

func (s storage) userinfo(ctx context.Context, ui *oidc.UserInfo, userID string, scopes []string) error {
	id, err := parseID(userID)
	if err != nil {
		return err
	}
	a, err := s.i.store.Account(ctx, id)
	if err != nil {
		return err
	}
	ui.Subject = a.Subject()
	if slices.Contains(scopes, oidc.ScopeProfile) {
		ui.Name, ui.PreferredUsername = a.Name, a.Login
	}
	if slices.Contains(scopes, oidc.ScopeEmail) && a.Email != "" {
		ui.Email = a.Email
	}
	ui.AppendClaims("groups", a.Role.Groups())
	return nil
}

func (s storage) SetIntrospectionFromToken(context.Context, *oidc.IntrospectionResponse, string, string, string) error {
	return errors.New("introspection needs a confidential client, and magpie-client is public")
}

func (s storage) GetPrivateClaimsFromScopes(context.Context, string, string, []string) (map[string]any, error) {
	return nil, nil
}

// GetPrivateClaimsFromRequest puts the groups and the sign-in's id into
// access tokens. The id ("sid") stays the same across refreshes, so the
// hub keeps a session whose token is renewed.
func (s storage) GetPrivateClaimsFromRequest(ctx context.Context, req op.TokenRequest, _ []string) (map[string]any, error) {
	id, err := parseID(req.GetSubject())
	if err != nil {
		return nil, err
	}
	a, err := s.i.store.Account(ctx, id)
	if err != nil {
		return nil, err
	}
	sid := sha256.Sum256(fmt.Appendf(nil, "%s %d", req.GetSubject(), authTime(req).Unix()))
	return map[string]any{"groups": a.Role.Groups(), "sid": hex.EncodeToString(sid[:16])}, nil
}

func (s storage) GetKeyByIDAndClientID(context.Context, string, string) (*jose.JSONWebKey, error) {
	return nil, errors.New("no JWT profile clients")
}

func (s storage) ValidateJWTProfileScopes(context.Context, string, []string) ([]string, error) {
	return nil, errors.New("no JWT profile clients")
}

func (s storage) Health(ctx context.Context) error { return s.i.store.Ping(ctx) }

func (s storage) StoreDeviceAuthorization(ctx context.Context, clientID, deviceCode, userCode string, expires time.Time, scopes []string) error {
	if clientID != ClientID {
		return fmt.Errorf("no client %q", clientID)
	}
	err := s.i.store.SaveDevice(ctx, clientID, hash(deviceCode), userCode, expires, scopes)
	if errors.Is(err, ErrTaken) {
		return op.ErrDuplicateUserCode
	}
	return err
}

// GetDeviceAuthorizatonState answers a device's poll; one within the
// interval of the last makes op answer slow_down (RFC 8628 3.5).
func (s storage) GetDeviceAuthorizatonState(ctx context.Context, clientID, deviceCode string) (*op.DeviceAuthorizationState, error) {
	d, err := s.i.store.PollDevice(ctx, clientID, hash(deviceCode), s.i.now(), devicePoll)
	if err != nil {
		return nil, err
	}
	if d.TooSoon {
		return nil, fmt.Errorf("polled too soon: %w", context.DeadlineExceeded)
	}
	st := &op.DeviceAuthorizationState{ClientID: d.ClientID, Scopes: d.Scopes, Expires: d.Expires, Denied: d.Denied}
	if d.Account != nil {
		st.Done, st.Subject, st.AMR = true, subject(*d.Account, true), []string{"pwd"}
		if d.AuthTime != nil {
			st.AuthTime = *d.AuthTime
		}
	}
	return st, nil
}

// authRequestOf reads a kept authorization request.
func authRequestOf(rec AuthRecord, err error) (*authRequest, error) {
	if err != nil {
		return nil, err
	}
	r := &authRequest{ID: rec.ID, AMR: rec.AMR}
	if rec.Account != nil {
		r.Account, r.IsDone = *rec.Account, true
	}
	if rec.AuthTime != nil {
		r.AuthTime = *rec.AuthTime
	}
	return r, json.Unmarshal(rec.Request, &r.Request)
}

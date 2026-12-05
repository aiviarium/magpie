package signin

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/aiviarium/magpie/api"
)

// Passkey is a passkey an account signs in with.
type Passkey struct {
	ID         []byte
	Name       string
	Credential webauthn.Credential
	CreatedAt  time.Time
	LastUsed   *time.Time
}

// Credential is a way an account signs in, as its holder sees it.
type Credential struct {
	// ID is a passkey's credential id in base64url, or "password".
	ID        string
	Kind      string // "passkey" or "password"
	Name      string
	CreatedAt time.Time
	LastUsed  *time.Time
}

// PasswordID is the password's Credential.ID.
const PasswordID = "password"

// AccountQuery is which accounts Accounts lists.
type AccountQuery struct {
	Text            string
	IncludeInactive bool
	// After is the next of the previous page.
	After string
	Limit int
}

// CredentialLifetime is how long a link that adds a credential lasts.
const CredentialLifetime = 10 * time.Minute

// apiErr turns the store's not found into api.ErrNotFound.
func apiErr(err error) error {
	if errors.Is(err, ErrNotFound) {
		return api.ErrNotFound
	}
	return err
}

// AccountOf is the account a principal of this issuer names.
func (i *Issuer) AccountOf(principal string) ([16]byte, bool) {
	sub, ok := strings.CutPrefix(principal, "user:")
	sub, ok2 := strings.CutSuffix(sub, "@"+i.o.IssuerID)
	b, err := hex.DecodeString(sub)
	if !ok || !ok2 || err != nil || len(b) != 16 {
		return [16]byte{}, false
	}
	return [16]byte(b), true
}

// Account returns an account.
func (i *Issuer) Account(ctx context.Context, id [16]byte) (Account, error) {
	a, err := i.store.Account(ctx, id)
	return a, apiErr(err)
}

// Accounts lists accounts.
func (i *Issuer) Accounts(ctx context.Context, q AccountQuery) ([]Account, string, error) {
	return i.store.Accounts(ctx, q)
}

// SetRole changes an account's role.
func (i *Issuer) SetRole(ctx context.Context, id [16]byte, role Role) (Account, error) {
	if role != Admin && role != Member {
		return Account{}, fmt.Errorf("the role %q is not admin or member: %w", role, api.ErrInvalid)
	}
	a, err := i.store.SetRole(ctx, id, role)
	return a, apiErr(err)
}

// SetActive lets an account sign in, or stops it.
func (i *Issuer) SetActive(ctx context.Context, id [16]byte, active bool) (Account, error) {
	a, err := i.store.SetActive(ctx, id, active)
	return a, apiErr(err)
}

// Unlock ends a pause of an account's password.
func (i *Issuer) Unlock(ctx context.Context, id [16]byte) (Account, error) {
	a, err := i.store.Unlock(ctx, id)
	return a, apiErr(err)
}

// Remove deletes an account; its user record stays, disabled.
func (i *Issuer) Remove(ctx context.Context, id [16]byte) error {
	return apiErr(i.store.Remove(ctx, id))
}

// Credentials returns an account's ways to sign in.
func (i *Issuer) Credentials(ctx context.Context, id [16]byte) ([]Credential, error) {
	return i.store.Credentials(ctx, id)
}

// RemoveCredential removes one of an account's ways to sign in.
func (i *Issuer) RemoveCredential(ctx context.Context, account [16]byte, id string) error {
	return apiErr(i.store.RemoveCredential(ctx, account, id))
}

// CredentialLink makes a link, lasting CredentialLifetime, that adds a
// credential to an account.
func (i *Issuer) CredentialLink(ctx context.Context, account [16]byte, by string) (Invited, error) {
	return i.invite(ctx, NewInvite{Kind: KindCredential, Account: account, By: by}, CredentialLifetime)
}

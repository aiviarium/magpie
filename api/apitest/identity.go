package apitest

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/aiviarium/rookery/platform/api"
)

// FakeIdentity is an identity provider in memory, for tests of what
// manages people through api.IdentityProvider.
type FakeIdentity struct {
	mu       sync.Mutex
	accounts map[string]*api.Account
	next     int
	// Mailed counts invites and resets it was asked to mail.
	Mailed int
	// Fail, if set, is returned by every method.
	Fail error
}

var _ api.IdentityProvider = (*FakeIdentity)(nil)

// NewFakeIdentity holds the accounts given.
func NewFakeIdentity(accounts ...api.Account) *FakeIdentity {
	f := &FakeIdentity{accounts: map[string]*api.Account{}}
	for _, a := range accounts {
		f.accounts[a.Subject] = &a
	}
	return f
}

// Name implements api.IdentityProvider.
func (*FakeIdentity) Name() string { return "Fake" }

func (f *FakeIdentity) find(subject string) (*api.Account, error) {
	if f.Fail != nil {
		return nil, f.Fail
	}
	a := f.accounts[subject]
	if a == nil {
		return nil, fmt.Errorf("account %s: %w", subject, api.ErrNotFound)
	}
	return a, nil
}

// Accounts implements api.IdentityProvider, by subject.
func (f *FakeIdentity) Accounts(_ context.Context, limit int, after string) ([]api.Account, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Fail != nil {
		return nil, "", f.Fail
	}
	if limit <= 0 {
		limit = 100
	}
	subs := make([]string, 0, len(f.accounts))
	for s := range f.accounts {
		if s > after {
			subs = append(subs, s)
		}
	}
	sort.Strings(subs)
	next := ""
	if len(subs) > limit {
		subs, next = subs[:limit], subs[limit-1]
	}
	out := make([]api.Account, len(subs))
	for i, s := range subs {
		out[i] = *f.accounts[s]
	}
	return out, next, nil
}

// Account implements api.IdentityProvider.
func (f *FakeIdentity) Account(_ context.Context, subject string) (api.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.find(subject)
	if err != nil {
		return api.Account{}, err
	}
	return *a, nil
}

// Invite implements api.IdentityProvider.
func (f *FakeIdentity) Invite(_ context.Context, in api.Invite) (api.Invited, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Fail != nil {
		return api.Invited{}, f.Fail
	}
	for _, a := range f.accounts {
		if strings.EqualFold(a.Login, in.Email) {
			return api.Invited{}, fmt.Errorf("%s: %w", in.Email, api.ErrExists)
		}
	}
	f.next++
	a := &api.Account{Subject: "invited" + strconv.Itoa(f.next), Name: in.Name, Login: in.Email, Email: in.Email, State: api.AccountInitial}
	f.accounts[a.Subject] = a
	out := api.Invited{Account: *a}
	if in.Mail {
		f.Mailed++
	} else {
		out.Link = "https://id.example/verify?userId=" + a.Subject + "&code=x"
	}
	return out, nil
}

// SetActive implements api.IdentityProvider.
func (f *FakeIdentity) SetActive(_ context.Context, subject string, active bool) (api.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.find(subject)
	if err != nil {
		return api.Account{}, err
	}
	if active {
		a.State = api.AccountActive
	} else {
		a.State = api.AccountInactive
	}
	return *a, nil
}

// Remove implements api.IdentityProvider.
func (f *FakeIdentity) Remove(_ context.Context, subject string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.find(subject); err != nil {
		return err
	}
	delete(f.accounts, subject)
	return nil
}

// ResetPassword implements api.IdentityProvider.
func (f *FakeIdentity) ResetPassword(_ context.Context, subject string, mail bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.find(subject)
	if err != nil {
		return "", err
	}
	if a.Machine {
		return "", fmt.Errorf("a service account has no password: %w", api.ErrPrecondition)
	}
	if mail {
		f.Mailed++
		return "", nil
	}
	return "https://id.example/password/set?userId=" + subject + "&code=y", nil
}

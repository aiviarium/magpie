package api

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

// ErrFull means a range has no free address left.
var ErrFull = errors.New("no free address")

// MeshOwnerKind says what an overlay address or a certificate belongs to.
type MeshOwnerKind string

// Owners of overlay addresses and certificates.
const (
	// MeshOwnerInfra is infrastructure by role name, such as "control": the
	// hub, Rookery and the lighthouse.
	MeshOwnerInfra MeshOwnerKind = "infra"
	// MeshOwnerHost is a host, by the 32 hex digits of its id.
	MeshOwnerHost MeshOwnerKind = "host"
	// MeshOwnerMachine is a person's machine, by an id Rookery made when it
	// joined. One person may have several.
	MeshOwnerMachine MeshOwnerKind = "machine"
	// MeshOwnerInvite is an invite's bootstrap certificate, by the invite's id
	// in hex: it reaches only the hub, for joining.
	MeshOwnerInvite MeshOwnerKind = "invite"
)

// MeshOwner is who an address or a certificate is for.
type MeshOwner struct {
	Kind MeshOwnerKind
	ID   string
}

// MeshRange is the addresses First to Last, both included.
type MeshRange struct{ First, Last netip.Addr }

// MeshAddress is an allocated overlay address.
type MeshAddress struct {
	Address   netip.Addr
	Owner     MeshOwner
	CreatedAt time.Time
}

// MeshCertificate is a Nebula certificate Rookery signed, as recorded.
type MeshCertificate struct {
	// Fingerprint is the certificate's, in lower-case hex, as Nebula's
	// blocklist takes it.
	Fingerprint string
	Owner       MeshOwner
	// Principal is who renews it: node:host.<id> for a host, user:<sub>
	// for a person's machine once its first renewal claimed it, "" until
	// then.
	Principal string
	Name      string
	Address   netip.Addr
	Groups    []string
	// CA is the issuing CA's fingerprint.
	CA        string
	NotBefore time.Time
	NotAfter  time.Time
	RevokedAt *time.Time
	RevokedBy string
	Reason    string
}

// MeshCertQuery selects certificates, newest first. Zero fields select
// everything that has not expired.
type MeshCertQuery struct {
	Owner     *MeshOwner
	Principal string
	// Since keeps those signed at or after it (NotBefore).
	Since time.Time
	// Expired keeps those that expired too.
	Expired bool
	// Now is the time expiry is judged at; zero is the current time.
	Now   time.Time
	Limit int    // at most this many; 0 is the implementation's default
	After string // from MeshCertPage.Next
}

// MeshCertPage is a page of certificates.
type MeshCertPage struct {
	Certificates []MeshCertificate
	Next         string // "" on the last page
}

// MeshInvite is a one-time invite to join the mesh. Only a hash of its
// token is kept.
type MeshInvite struct {
	ID        [16]byte
	TokenHash []byte
	Kind      string // "person" or "host"
	Label     string
	Host      *[16]byte
	CreatedAt time.Time
	CreatedBy string
	ExpiresAt time.Time
	// Uses is how many times it can still be used.
	Uses int
	// Fingerprint is the invite's bootstrap certificate.
	Fingerprint string
}

// Mesh is what Rookery keeps of the Nebula mesh: the overlay addresses it
// allocated, the certificates it signed and revoked, and the invites. The
// CAs themselves are settings and secrets.
type Mesh interface {
	// Allocate returns the owner's address if it has one, else gives it
	// the lowest free address in r. ErrFull when r has none left.
	Allocate(ctx context.Context, owner MeshOwner, r MeshRange) (MeshAddress, error)
	Address(ctx context.Context, owner MeshOwner) (MeshAddress, error)
	// Release frees the owner's address.
	Release(ctx context.Context, owner MeshOwner) error
	Addresses(ctx context.Context) ([]MeshAddress, error)

	// PutCertificate records a certificate; a fingerprint is recorded
	// once (ErrExists).
	PutCertificate(ctx context.Context, c MeshCertificate) error
	Certificate(ctx context.Context, fingerprint string) (MeshCertificate, error)
	Certificates(ctx context.Context, q MeshCertQuery) (MeshCertPage, error)
	// Claim sets the principal of a certificate that has none. A
	// certificate already another principal's is ErrExists.
	Claim(ctx context.Context, fingerprint, principal string) (MeshCertificate, error)
	// Revoke puts certificates on the blocklist and returns those it
	// newly revoked; unknown fingerprints are ignored.
	Revoke(ctx context.Context, fingerprints []string, at time.Time, by, reason string) ([]MeshCertificate, error)
	// Blocklist is every revoked certificate that has not expired at now.
	Blocklist(ctx context.Context, now time.Time) ([]MeshCertificate, error)
	// PruneCertificates forgets the certificates that expired before before, revoked or not: no machine can use
	// them and the blocklist no longer needs them. It returns how many it forgot.
	PruneCertificates(ctx context.Context, before time.Time) (int, error)

	PutInvite(ctx context.Context, inv MeshInvite) error
	Invite(ctx context.Context, id [16]byte) (MeshInvite, error)
	InviteByToken(ctx context.Context, tokenHash []byte) (MeshInvite, error)
	// UseInvite takes one use of an invite, at once for every caller:
	// ErrNotFound when it does not exist, expired at now or is used up.
	UseInvite(ctx context.Context, id [16]byte, now time.Time) (MeshInvite, error)
	// Invites are those that still work at now, newest first.
	Invites(ctx context.Context, now time.Time) ([]MeshInvite, error)
	RemoveInvite(ctx context.Context, id [16]byte) error
}

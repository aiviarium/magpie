package facets

import (
	"context"
	"encoding/hex"
	"strings"
	"sync"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
)

// PeopleURI is the resource every person's user:// entity sits under:
// everyone on the server may view it, so people show up in search and
// resolve as mentions.
const PeopleURI = "magpie://people"

// UserURI is a person's entity: by their record's id, so a mention keeps
// working when they change their name or handle.
func UserURI(id [16]byte) string { return "user://" + hex.EncodeToString(id[:]) }

// people keeps the user:// entities in step with the records: it writes
// one when a person is first seen in this process or their name or
// handle changes, not on every call.
type people struct {
	mu   sync.Mutex
	seen map[[16]byte]string
	root sync.Once
}

func (b base) indexPerson(ctx context.Context, u api.User) {
	ix := b.d.people
	if ix == nil || b.d.Entities == nil || u.Disabled {
		return
	}
	sum := u.Name + "\x00" + u.Handle + "\x00" + u.Pronouns
	ix.mu.Lock()
	same := ix.seen[u.ID] == sum
	ix.mu.Unlock()
	if same {
		return
	}
	ix.root.Do(func() {
		if _, err := b.d.Platform.Access().Grant(ctx, api.ResourceGrant{Resource: PeopleURI, Principal: "*", Level: api.LevelView, CreatedBy: "node:magpie"}); err != nil {
			b.d.Log.Warn("cannot let everyone see people", "err", err)
		}
	})
	sub := ""
	if u.Handle != "" {
		sub = "@" + u.Handle
	}
	if u.Pronouns != "" {
		sub = strings.TrimPrefix(sub+" · "+u.Pronouns, " · ")
	}
	title := u.Name
	if title == "" {
		title = subjectOf(u.Principal)
	}
	_, err := b.d.Entities.Register(ctx, "", entities.Record{URI: UserURI(u.ID), Title: title, Subtitle: sub, Icon: "user",
		Parent: PeopleURI, SearchText: strings.Join([]string{u.Handle, u.Login, u.Principal}, " ")})
	if err != nil {
		b.d.Log.Warn("cannot index a person", "principal", u.Principal, "err", err)
		return
	}
	ix.mu.Lock()
	ix.seen[u.ID] = sum
	ix.mu.Unlock()
}

// subjectOf is a person's subject, what their principal names them by.
func subjectOf(principal string) string {
	sub, _ := api.PersonSubject(principal)
	return sub
}

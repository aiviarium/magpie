// Package pg is Magpie's Postgres backend: the facilities (pg/store) and
// each part's storage (pg/<part>). Nothing outside pg/ reaches Postgres.
package pg

import (
	"context"
	"log/slog"

	pgdata "github.com/aiviarium/magpie/pg/data"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/documents"
	"github.com/aiviarium/magpie/issues"
	"github.com/aiviarium/magpie/messages"
	"github.com/aiviarium/magpie/parts"
	"github.com/aiviarium/magpie/pg/apps"
	"github.com/aiviarium/magpie/pg/blobs"
	"github.com/aiviarium/magpie/pg/entities"
	"github.com/aiviarium/magpie/pg/messagesmove"
	"github.com/aiviarium/magpie/pg/settings"
	pgsources "github.com/aiviarium/magpie/pg/sources"
	"github.com/aiviarium/magpie/sources"
)

// Storages are the parts' storage in pool. The data layer checks access
// with the platform's facilities and wakes on its signals.
func Storages(pool *pgxpool.Pool, platform api.Facilities, signals data.Signals, log *slog.Logger) (parts.Storages, error) {
	d, err := pgdata.New(pgdata.Options{Pool: pool, Platform: platform, Signals: signals, Log: log})
	if err != nil {
		return parts.Storages{}, err
	}
	return parts.Storages{Data: d, Apps: apps.Storage{Pool: pool}, Blobs: blobs.Storage{Pool: pool}, Entities: entities.Storage{Pool: pool}, Settings: settings.Storage{Pool: pool},
		Sources: func(d sources.Deps) (sources.Storage, error) {
			return pgsources.New(pgsources.Options{Pool: pool, Platform: d.Platform, Entities: d.Entities, Signals: d.Signals, Log: d.Log})
		},
		Documents: func(o documents.Options) (*documents.Documents, error) { o.Pool = pool; return documents.New(o) },
		Issues:    func(o issues.Options) (*issues.Issues, error) { o.Pool = pool; return issues.New(o) },
		Messages: func(o messages.Options) (*messages.Messages, error) {
			o.Data = d
			ms, err := messages.New(o)
			if err != nil {
				return nil, err
			}
			// The rows of the tables the app had move over on the first
			// start that finds them.
			if err := messagesmove.Move(context.Background(), pool, d); err != nil {
				return nil, err
			}
			return ms, nil
		}}, nil
}

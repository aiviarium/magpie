// Package pg is Magpie's Postgres backend: the facilities (pg/store) and
// each part's storage (pg/<part>). Nothing outside pg/ reaches Postgres.
package pg

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/parts"
	"github.com/aiviarium/magpie/pg/apps"
	"github.com/aiviarium/magpie/pg/blobs"
	"github.com/aiviarium/magpie/pg/entities"
	"github.com/aiviarium/magpie/pg/settings"
)

// Storages are the parts' storage in pool.
func Storages(pool *pgxpool.Pool) parts.Storages {
	return parts.Storages{Apps: apps.Storage{Pool: pool}, Blobs: blobs.Storage{Pool: pool}, Entities: entities.Storage{Pool: pool}, Settings: settings.Storage{Pool: pool}}
}

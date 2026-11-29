package facets

import (
	"log/slog"

	"github.com/aiviarium/sparrow/go/node"

	"github.com/aiviarium/rookery/interfaces"
)

// SqlFacet is rookery.data with only its Sql service, for the tests of
// the SQL handlers while rookery.data is built elsewhere.
func SqlFacet(d Deps) (*node.Facet, error) {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	b := newBase(d, interfaces.Data, "rookery.data")
	return b.bind(interfaces.Data, "rookery.data", b.sqlHandlers())
}

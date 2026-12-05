package facets_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/facets"
)

func TestDocumentsImplementsInterface(t *testing.T) {
	docs, err := documents.New(documents.Options{Platform: apitest.NewFake().Open(), Pool: &pgxpool.Pool{}})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Documents: docs,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Def.Name == "rookery.documents" {
			conform.AssertImplements(t, f, interfaces.Documents)
			return
		}
	}
	t.Fatal("no rookery.documents")
}

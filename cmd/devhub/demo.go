package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/magpie/interfaces/conform/sval"

	"github.com/aiviarium/magpie/sources"
)

// The demo plugin is a stand-in for a plugin's server half, so a client has
// an action on change requests to run and a run to watch. Only the dev host starts
// it; it is not part of Rookery.
const (
	demoNamespace = "demo"
	demoAction    = "check"
)

// demoCheck is the action the demo offers on a change request: it asks
// whether the run should pass, so both outcomes can be tried.
var demoCheck = sources.Action{
	Namespace: demoNamespace,
	ID:        demoAction,
	Label:     "Run the demo check",
	Help:      "Answers at once, passing or failing as asked.",
	AppliesTo: []string{sources.TargetChange},
	Group:     "Demo",
	Form: []sources.Field{
		{Name: "outcome", Label: "Outcome", Kind: "choice", Choices: []string{"pass", "fail"}, Default: "pass"},
		{Name: "note", Label: "Note", Kind: "text"},
	},
}

// startDemo declares the demo's action and answers the runs of it until ctx
// ends. Without sources it does nothing.
func startDemo(ctx context.Context, src *sources.Sources, log *slog.Logger) error {
	if src == nil {
		return nil
	}
	if _, err := src.DeclareAction(ctx, demoCheck); err != nil {
		return err
	}
	go func() {
		err := src.Invocations(ctx, demoNamespace, func(run sources.Invocation) error {
			passed, message := demoAnswer(run)
			_, err := src.Resolve(ctx, demoNamespace, run.ID, passed, message, demoNamespace)
			return err
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Warn("the demo plugin stopped answering", "err", err)
		}
	}()
	return nil
}

// demoAnswer is how the demo answers a run: the outcome it was asked for,
// with the note it was given as its output.
func demoAnswer(run sources.Invocation) (passed bool, message string) {
	outcome, _ := run.Input["outcome"].(string)
	note, _ := run.Input["note"].(string)
	passed = outcome != "fail"
	message = "The demo check passed"
	if !passed {
		message = "The demo check failed"
	}
	if note != "" {
		message += ": " + note
	}
	return passed, message
}

// The demo app, declared as an administrator would through magpie.apps: one
// collection and one setting, for a client to find in its namespace.
const (
	demoCollections = `[{"name": "notes", "fields": [{"name": "text", "type": "text", "required": true}]}]`
	demoSettings    = `[{"key": "demo.greeting", "title": "Greeting", "type": "string", "default": "Hello"}]`
)

// declareDemoApp declares the app demo as the owner, signed in with a Web Profile ticket.
func declareDemoApp(ctx context.Context, connect func(context.Context, *node.Node, bool) error, tickets *web.Tickets) error {
	ticket, _, err := tickets.Issue(&web.Login{Principal: ownerPrincipal, Groups: []string{adminGroup}, Session: "devhub", Expires: time.Now().Add(time.Hour)})
	if err != nil {
		return err
	}
	n := node.New(node.Options{Auth: &wire.Auth{Scheme: "bearer", Credentials: cbor.AppendText(nil, ticket)}})
	if err := connect(ctx, n, false); err != nil {
		return err
	}
	defer n.Close()
	f := n.Session().PeerFacet("magpie.apps")
	if f == nil {
		return errors.New("the hub has no magpie.apps")
	}
	in, err := sval.New(f).Struct("AppDeclaration", map[string]any{"namespace": demoNamespace, "version": "1.0.0",
		"collections": []byte(demoCollections), "settings": []byte(demoSettings)})
	if err != nil {
		return err
	}
	if _, err := n.Call(ctx, "magpie.apps", "Apps.declare", in); err != nil {
		return fmt.Errorf("declaring the demo app: %w", err)
	}
	return nil
}

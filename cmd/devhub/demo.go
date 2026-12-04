package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiviarium/rookery/platform/sources"
)

// The demo plugin is a stand-in for a plugin's server half, so a client has
// an action on change requests to run and a run to watch. Only webdev starts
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
// ends. Sources run on Postgres, so without them (the in-memory platform) it
// does nothing.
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

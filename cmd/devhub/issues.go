package main

import (
	"context"
	"fmt"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/issues"
	"github.com/aiviarium/rookery/platform/runtime"
)

// Webdev's people are the two it prints tokens for. They are not stored
// until they sign in, so the seed only names them.
const (
	ownerPrincipal  = "user:ada"
	memberPrincipal = "user:mo"
)

// seedProject is the project the console's Issues page and board start
// with.
const (
	seedProjectName = "Launch Pad"
	seedProjectKey  = "LP"
)

// seedIssues makes the project Launch Pad, owned by the owner, with a few
// issues in each kind of state. Issues live on Postgres, so without parts
// (the in-memory platform) it does nothing.
//
// Descriptions are left out: they need the extension host's replica, which
// starts beside this and may not be linked yet.
func seedIssues(ctx context.Context, parts *runtime.Parts) error {
	if parts == nil || parts.Data == nil || parts.Issues == nil {
		return nil
	}
	return seedProject(ctx, parts.Data, parts.Issues)
}

func seedProject(ctx context.Context, d *data.Data, is *issues.Issues) error {
	owner := api.Actor{Principal: ownerPrincipal}
	space, err := d.CreateSpace(ctx, owner, data.NewSpace{Name: seedProjectName, Kind: "project", Key: seedProjectKey,
		Description: "A sample project, to try the console's issues and board."})
	if err != nil {
		return fmt.Errorf("seeding the project %s: %w", seedProjectName, err)
	}
	add := func(n issues.NewIssue) (issues.Issue, error) {
		n.Space, n.By = space.ID, ownerPrincipal
		i, err := is.Create(ctx, n)
		if err != nil {
			return i, fmt.Errorf("seeding the issue %q: %w", n.Title, err)
		}
		return i, nil
	}
	priority := func(name string) int {
		for n, p := range issues.Priorities {
			if p == name {
				return n
			}
		}
		panic("webdev: no priority " + name)
	}
	estimate := func(f float64) *float64 { return &f }

	// Each issue lands above the one made before it in the lists.
	pad, err := add(issues.NewIssue{Title: "Build the launch pad", State: "in-progress", Priority: priority("high"),
		Estimate: estimate(8), Assignees: []string{ownerPrincipal}})
	if err != nil {
		return err
	}
	if _, err := add(issues.NewIssue{Title: "Pour the concrete", State: "done", Priority: priority("medium"),
		Estimate: estimate(3), Parent: &pad.ID, Assignees: []string{ownerPrincipal}}); err != nil {
		return err
	}
	crew, err := add(issues.NewIssue{Title: "Hire a ground crew", State: "todo", Priority: priority("urgent"),
		Due: "2027-03-01", Assignees: []string{memberPrincipal}})
	if err != nil {
		return err
	}
	fuel, err := add(issues.NewIssue{Title: "Order rocket fuel", State: "todo", Priority: priority("medium")})
	if err != nil {
		return err
	}
	if _, err := add(issues.NewIssue{Title: "Paint the rocket", State: "backlog", Priority: priority("low")}); err != nil {
		return err
	}
	// Two issues that touch on the same work.
	if _, err := is.Relate(ctx, crew.ID, fuel.ID, issues.Related, ownerPrincipal); err != nil {
		return fmt.Errorf("seeding a relation: %w", err)
	}
	return nil
}

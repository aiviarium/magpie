package api_test

import (
	"testing"

	"github.com/aiviarium/magpie/api"
)

func TestPersonSubject(t *testing.T) {
	for _, c := range []struct {
		principal, want string
		ok              bool
	}{
		{"user:1234@login.example.test", "1234", true},
		{"user:auth0%7C5f3c@login.example.test", "auth0|5f3c", true},
		{"user:ada", "ada", true},
		{"group:ops@login.example.test", "", false},
		{"user:", "", false},
	} {
		got, ok := api.PersonSubject(c.principal)
		if got != c.want || ok != c.ok {
			t.Errorf("PersonSubject(%q) = %q, %v; want %q, %v", c.principal, got, ok, c.want, c.ok)
		}
	}
}

func TestInAdminGroup(t *testing.T) {
	const ada = "user:ada@login.example.test"
	for _, c := range []struct {
		principal string
		groups    []string
		want      bool
	}{
		{ada, []string{api.AdminGroup("login.example.test")}, true},
		{ada, []string{api.AdminGroup("other.example.test")}, false},
		{ada, []string{"group:ops@login.example.test"}, false},
		{"user:ada", []string{api.AdminGroup("login.example.test")}, false},
		{"node:magpie", []string{api.AdminGroup("login.example.test")}, false},
	} {
		if got := api.InAdminGroup(c.principal, c.groups); got != c.want {
			t.Errorf("InAdminGroup(%q, %v) = %v", c.principal, c.groups, got)
		}
	}
}

func TestUserNamespace(t *testing.T) {
	if got := api.UserNamespace("user:ada@login.example.test"); got != "user.ada-at-login.example.test" {
		t.Errorf("namespace %q", got)
	}
}

func TestNodeApp(t *testing.T) {
	for _, c := range []struct {
		principal, want string
		ok              bool
	}{
		{"node:host.0a1b", "host-0a1b", true},
		{"node:docs", "docs", true},
		{"user:ada", "", false},
		{"node:", "", false},
		{"group:ops", "", false},
	} {
		got, ok := api.NodeApp(c.principal)
		if got != c.want || ok != c.ok {
			t.Errorf("NodeApp(%q) = %q, %v; want %q, %v", c.principal, got, ok, c.want, c.ok)
		}
	}
	if !api.IsNodeOf("node:host.0a1b", "host-0a1b") {
		t.Error("host-0a1b is not node:host.0a1b's")
	}
	if api.IsNodeOf("node:host.0a1b", "host.0a1b") {
		t.Error("the app name keeps its dots")
	}
	if api.IsNodeOf("node:docs", "host-0a1b") {
		t.Error("another node owns host-0a1b")
	}
}

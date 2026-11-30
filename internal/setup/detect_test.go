package setup

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
)

func TestApprovalsHaveStableKeysTextAndAddresses(t *testing.T) {
	items := []nearhostrc.Item{
		{Port: 8080, Host: "App.Example.com", Why: nearhostrc.WhyRealDomain},
		{Port: 8081, Host: "*.example.com", Why: "a wildcard"},
		{Option: nearhostrc.OptionLoopback, Port: 5432, Why: "binds localhost:5432 on this machine"},
		{Option: nearhostrc.OptionDockerClients, Why: "lets local Docker containers reach this project"},
	}
	lookup := func(_ context.Context, host string) (string, bool) {
		if host == "App.Example.com" {
			return "203.0.113.7", true
		}
		return "", false
	}
	got := Approvals(context.Background(), items, lookup)
	want := []control.ApprovalItem{
		{Key: "host/8080/app.example.com", Kind: control.ApprovalHost, Host: "App.Example.com", Port: 8080, Text: "App.Example.com on port 8080 (a real domain)", PublicAddress: "203.0.113.7"},
		{Key: "host/8081/*.example.com", Kind: control.ApprovalHost, Host: "*.example.com", Port: 8081, Text: "*.example.com on port 8081 (a wildcard)"},
		{Key: "loopback/5432", Kind: control.ApprovalLoopback, Port: 5432, Text: "localhost:5432 (binds localhost:5432 on this machine)"},
		{Key: "docker_clients", Kind: control.ApprovalDockerClients, Text: "docker_clients (lets local Docker containers reach this project)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Approvals =\n%+v\nwant\n%+v", got, want)
	}
	for i, it := range items {
		if k := ApprovalKey(it); k != want[i].Key {
			t.Errorf("ApprovalKey(%+v) = %q, want %q", it, k, want[i].Key)
		}
	}
	if got := Approvals(context.Background(), nil, lookup); got == nil {
		t.Error("no approvals is nil, which encodes as null, not []")
	}
}

// The lookups end with the request: a lookup that never answers on its own
// returns once the context ends, and the item is listed without an address.
func TestApprovalsLookupEndsWithTheContext(t *testing.T) {
	items := []nearhostrc.Item{{Port: 80, Host: "example.com", Why: nearhostrc.WhyRealDomain}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	stuck := func(ctx context.Context, _ string) (string, bool) {
		<-ctx.Done()
		return "", false
	}
	start := time.Now()
	got := Approvals(ctx, items, stuck)
	if time.Since(start) > 5*time.Second || len(got) != 1 || got[0].PublicAddress != "" {
		t.Errorf("Approvals = %+v after %v", got, time.Since(start))
	}
	if got := Approvals(context.Background(), items, nil); len(got) != 1 {
		t.Errorf("with no lookup: %+v", got)
	}
}

func TestNearhostrcState(t *testing.T) {
	if got := NearhostrcState(false, nil); got.Found || got.Problem != nil {
		t.Errorf("none: %+v", got)
	}
	if got := NearhostrcState(true, nil); !got.Found || got.Problem != nil {
		t.Errorf("a good one: %+v", got)
	}
	got := NearhostrcState(true, errors.New("routes[0]: port is missing"))
	if !got.Found || got.Problem == nil || got.Problem.Code != report.NearhostrcInvalid || got.Problem.Title != "routes[0]: port is missing" {
		t.Errorf("a bad one: %+v", got)
	}
	coded := report.Errorf(report.NearhostrcVersion, "update Nearhost")
	if got := NearhostrcState(true, coded); got.Problem == nil || got.Problem.Code != report.NearhostrcVersion {
		t.Errorf("one with a code: %+v", got)
	}
	// One that could not be read is there, though Read did not find it.
	if got := NearhostrcState(false, errors.New("permission denied")); !got.Found || got.Problem == nil {
		t.Errorf("an unreadable one: %+v", got)
	}
}

func TestRegistryQuestion(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		cfg  *config.Config
		want bool
	}{
		"none trusted": {&config.Config{}, true},
		"one trusted":  {&config.Config{Registries: []config.Registry{{Alias: "nearhost", Repo: "nearhost/presets"}}}, false},
		"prompt off":   {&config.Config{RegistryPrompt: &off}, false},
	} {
		if got := RegistryQuestion(tc.cfg); got != tc.want {
			t.Errorf("%s: RegistryQuestion = %v, want %v", name, got, tc.want)
		}
	}
}

func TestSetupRoutes(t *testing.T) {
	got := SetupRoutes([]config.Route{{Port: 80, Role: config.RoleWeb, Label: "app", Hosts: []string{"a.test"}}, {Port: 5432, Role: config.RoleLoopback}})
	want := []control.SetupRoute{{Port: 80, Role: config.RoleWeb, Label: "app", Hosts: []string{"a.test"}}, {Port: 5432, Role: config.RoleLoopback, Hosts: []string{}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SetupRoutes = %+v", got)
	}
	if got := SetupRoutes(nil); got == nil {
		t.Error("no routes is nil")
	}
}

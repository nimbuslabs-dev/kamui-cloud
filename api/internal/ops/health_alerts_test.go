package ops

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

func TestServiceAlertPersistsAndRearmsAfterCooldown(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "core.sqlite")
	repo, err := core.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { repo.Close() }()
	spec := core.Submission{Service: "run", Kind: "service", Image: "busybox:1.37"}
	workload, _, err := repo.Submit(ctx, spec, "health-alert")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(repo.DB(), repo)
	rule, err := store.CreateAlertRule(ctx, "default", serviceHealthAlertKind, workload.ID, 0, "", "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateAlertRule(ctx, "other-project", serviceHealthAlertKind, workload.ID, 0, "", "local-admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project service rule: %v", err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	setHealth := func(state core.State) {
		t.Helper()
		current, err := repo.Get(ctx, workload.ID)
		if err != nil {
			t.Fatal(err)
		}
		current.State = state
		if err := repo.Save(ctx, current, false); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func(now time.Time, want int) []AlertEvent {
		t.Helper()
		if err := store.reconcileHealthAlerts(ctx, now); err != nil {
			t.Fatal(err)
		}
		events := expectHealthEvents(t, ctx, store, rule.ID, want)
		return events
	}
	setHealth(core.Running)
	reconcile(at, 0)
	setHealth(core.Unhealthy)
	fired := reconcile(at.Add(time.Second), 1)[0]
	if fired.State != "firing" || fired.Target != workload.ID || !fired.At.Equal(at.Add(time.Second)) {
		t.Fatalf("firing event %+v", fired)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = core.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	store = NewStore(repo.DB(), repo)
	if duplicate := reconcile(at.Add(2*time.Second), 1)[0]; duplicate.ID != fired.ID || !duplicate.At.Equal(fired.At) {
		t.Fatalf("deduplication changed stored event: %+v", duplicate)
	}
	setHealth(core.Running)
	resolved := reconcile(at.Add(3*time.Second), 1)[0]
	if resolved.State != "resolved" || resolved.ResolvedAt == nil || !resolved.ResolvedAt.Equal(at.Add(3*time.Second)) {
		t.Fatalf("resolved event %+v", resolved)
	}
	setHealth(core.Unhealthy)
	reconcile(at.Add(4*time.Second), 1)
	reconcile(at.Add(3*time.Second+serviceAlertCooldown), 2)
	if err := store.DeleteAlertRule(ctx, rule.ID); err != nil {
		t.Fatal(err)
	}
	events := reconcile(at.Add(time.Minute), 2)
	if events[0].State != "resolved" {
		t.Fatalf("rule deletion left a firing event: %+v", events[0])
	}
}

func expectHealthEvents(t *testing.T, ctx context.Context, store *Store, rule string, want int) []AlertEvent {
	t.Helper()
	events, err := store.ListAlertEvents(ctx, rule, 20)
	if err != nil || len(events) != want {
		t.Fatalf("events = %+v, %v; want %d", events, err, want)
	}
	return events
}

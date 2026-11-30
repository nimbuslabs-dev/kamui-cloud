package ml

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

func TestUnsupportedInferenceRuntimeDoesNotScheduleWorkload(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	infer := NewInferStore(store.DB(), store, nil)
	if _, err := infer.CreateInferService(ctx, "default", "reject-fixture", "", "proxy", "", "busybox:1.37", "", core.Resources{}, "local-admin"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("unsupported runtime returned %v", err)
	}
	workloads, err := store.List(ctx, false)
	if err != nil || len(workloads) != 0 {
		t.Fatalf("unsupported runtime left %d workload(s): %v", len(workloads), err)
	}
}

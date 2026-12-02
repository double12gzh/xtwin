package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakePostgresDoctorStore struct {
	store.KnowledgeStore
	gate store.GateState
}

func (f *fakePostgresDoctorStore) BackendName() string { return "postgres" }
func (f *fakePostgresDoctorStore) BackendInfo() string {
	return "PostgreSQL ready at pg://primary:5432/xtwin"
}
func (f *fakePostgresDoctorStore) GetGateState(context.Context) (store.GateState, error) {
	return f.gate, nil
}
func (f *fakePostgresDoctorStore) AdvanceCursor(context.Context, string, string, string) (bool, error) {
	return true, nil
}
func (f *fakePostgresDoctorStore) ListCursors(context.Context) ([]store.SyncCursor, error) {
	return nil, nil
}
func (f *fakePostgresDoctorStore) MonthlyUsageSummary(context.Context, string, float64, float64) (store.UsageSummary, error) {
	return store.UsageSummary{RiskLevel: store.BudgetRiskSafe}, nil
}
func (f *fakePostgresDoctorStore) ListEffects(context.Context, string, int) ([]store.Effect, error) {
	return nil, nil
}
func (f *fakePostgresDoctorStore) ListPendingDeferredEvents(context.Context, int) ([]store.DeferredEvent, error) {
	return nil, nil
}
func (f *fakePostgresDoctorStore) ListDeadLetterDeferredEvents(context.Context, int) ([]store.DeferredEvent, error) {
	return nil, nil
}

func TestDoctorSupportsNonSQLiteBackendViaStoreInterface(t *testing.T) {
	cfg := &config.Config{
		Preset:     "team",
		ConfigPath: "/tmp/fake-config.yaml",
		Gate:       config.GateConfig{Mode: "AUTO"},
	}
	fake := &fakePostgresDoctorStore{
		gate: store.GateState{
			Mode:         "MANUAL",
			Paused:       false,
			ExecutorType: "openai",
		},
	}

	summary := Run(context.Background(), cfg, fake, nil)
	if summary.GateMode != "MANUAL" {
		t.Fatalf("expected GateMode MANUAL from fake backend, got %q", summary.GateMode)
	}

	var found *sdk.HealthReport
	for i := range summary.Checks {
		if summary.Checks[i].Name == "postgres_store" {
			found = &summary.Checks[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected postgres_store health check, got %+v", summary.Checks)
	}
	if found.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy postgres_store, got %+v", *found)
	}
	if !strings.Contains(found.Detail, "PostgreSQL ready at pg://primary:5432/xtwin") {
		t.Fatalf("unexpected postgres_store detail: %q", found.Detail)
	}

	// Typed-nil *store.Store must be safely treated as nil without panicking.
	var typedNil *store.Store
	nilSummary := Run(context.Background(), cfg, typedNil, nil)
	for _, chk := range nilSummary.Checks {
		if chk.Kind == "store" {
			t.Fatalf("expected no store check for typed-nil store, got %+v", chk)
		}
	}
}

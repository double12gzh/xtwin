package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/storetest"
)

func TestStoreRepositoryContractAndIsNil(t *testing.T) {
	ctx := context.Background()

	var typedNil *store.Store
	var repo store.Repository = typedNil
	if !store.IsNil(nil) {
		t.Fatal("expected IsNil(nil) == true")
	}
	if !store.IsNil(typedNil) {
		t.Fatal("expected IsNil(typedNil) == true")
	}
	if !store.IsNil(repo) {
		t.Fatal("expected IsNil(Repository(typedNil)) == true")
	}

	st, err := store.Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	repo = st
	if store.IsNil(repo) {
		t.Fatal("expected IsNil(opened store) == false")
	}
	if got := repo.BackendName(); got != "sqlite" {
		t.Fatalf("expected BackendName %q, got %q", "sqlite", got)
	}
	if info := repo.BackendInfo(); !strings.Contains(info, st.DBPath()) {
		t.Fatalf("expected BackendInfo %q to include DBPath %q", info, st.DBPath())
	}

	storetest.RunRepositoryConformance(t, repo)
}

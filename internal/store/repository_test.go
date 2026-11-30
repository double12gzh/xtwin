package store

import (
	"context"
	"strings"
	"testing"
)

func TestStoreRepositoryContractAndIsNil(t *testing.T) {
	ctx := context.Background()

	var typedNil *Store
	var repo Repository = typedNil
	if !IsNil(nil) {
		t.Fatal("expected IsNil(nil) == true")
	}
	if !IsNil(typedNil) {
		t.Fatal("expected IsNil(typedNil) == true")
	}
	if !IsNil(repo) {
		t.Fatal("expected IsNil(Repository(typedNil)) == true")
	}

	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	repo = st
	if IsNil(repo) {
		t.Fatal("expected IsNil(opened store) == false")
	}
	if got := repo.BackendName(); got != "sqlite" {
		t.Fatalf("expected BackendName %q, got %q", "sqlite", got)
	}
	if info := repo.BackendInfo(); !strings.Contains(info, st.DBPath()) {
		t.Fatalf("expected BackendInfo %q to include DBPath %q", info, st.DBPath())
	}
}

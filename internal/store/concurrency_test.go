package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestCreateTaskConcurrentAllocatesUniqueIDs(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const n = 16
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids []string
	)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			task, createErr := st.CreateTask(ctx, fmt.Sprintf("task-%d", i), "assistant", "", "cli", "", "")
			if createErr != nil {
				t.Errorf("concurrent CreateTask %d failed: %v", i, createErr)
				return
			}
			mu.Lock()
			ids = append(ids, task.ID)
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if len(ids) != n {
		t.Fatalf("expected %d created tasks, got %d", n, len(ids))
	}
	sort.Strings(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatalf("duplicate task ID allocated: %q", ids[i])
		}
	}
}

func TestAcquireSlotConcurrentLosersGetSlotLocked(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		wins    int
		badErrs []error
	)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			slotErr := st.AcquireSlot(ctx, "repo:demo", fmt.Sprintf("holder-%d", i), "assistant", "work")
			switch {
			case slotErr == nil:
				mu.Lock()
				wins++
				mu.Unlock()
			case errors.Is(slotErr, errcode.ErrSlotLocked):
			default:
				mu.Lock()
				badErrs = append(badErrs, slotErr)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if len(badErrs) > 0 {
		t.Fatalf("expected only ErrSlotLocked losers, got %v", badErrs)
	}
	if wins != 1 {
		t.Fatalf("expected exactly one slot winner, got %d", wins)
	}
}

func TestAdvanceCursorConcurrentStaysMonotonic(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const n = 12
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ts := fmt.Sprintf("2026-01-01T00:00:%02dZ", i)
			if _, advErr := st.AdvanceCursor(ctx, "job:demo", ts, fmt.Sprintf("c%02d", i)); advErr != nil {
				t.Errorf("AdvanceCursor %d failed: %v", i, advErr)
			}
		}(i)
	}
	wg.Wait()

	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got SyncCursor
	found := false
	for _, c := range cursors {
		if c.Key == "job:demo" {
			got, found = c, true
		}
	}
	if !found {
		t.Fatal("expected job:demo cursor to exist")
	}
	if want := fmt.Sprintf("2026-01-01T00:00:%02dZ", n-1); got.CursorTime != want {
		t.Fatalf("cursor regressed: got time %q want %q", got.CursorTime, want)
	}
	if want := fmt.Sprintf("c%02d", n-1); got.CursorID != want {
		t.Fatalf("cursor regressed: got id %q want %q", got.CursorID, want)
	}
}

func TestRestoreConcurrentWithReadsAndWritesIsRaceClean(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "R", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bak, err := st.Backup(ctx, t.TempDir(), 2)
	if err != nil {
		t.Fatalf("Backup failed: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = st.GetGateState(ctx)
				_, _ = st.CreateTask(ctx, fmt.Sprintf("w-%d-%d", id, j), "assistant", "", "cli", "", "")
			}
		}(i)
	}

	if err := st.Restore(ctx, bak.BackupPath); err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("Restore failed: %v", err)
	}
	close(stop)
	wg.Wait()

	if _, err := st.GetGateState(ctx); err != nil {
		t.Fatalf("GetGateState after Restore failed: %v", err)
	}
	if _, err := st.CreateTask(ctx, "post-restore", "assistant", "", "cli", "", ""); err != nil {
		t.Fatalf("CreateTask after Restore failed: %v", err)
	}
}

func TestWALReadPoolDoesNotBlockBehindActiveWriteTx(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "W", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tsk, err := st.CreateTask(ctx, "Seed task", "assistant", TaskStatusOpen, "cli", "", "req-wal-seed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateApproval(ctx, Approval{
		Kind:        ApprovalKindTaskDispatch,
		TargetAgent: "assistant",
		Subject:     "Seed approval",
		PayloadJSON: `{"task_id":"` + tsk.ID + `"}`,
		RequestID:   "req-wal-seed",
	}); err != nil {
		t.Fatal(err)
	}

	// Hold an active IMMEDIATE write transaction on the single writer connection for 250ms.
	tx, err := st.beginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin write tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE gate_state SET updated_by = 'writer-hold' WHERE id = 1`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("hold write lock: %v", err)
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		time.Sleep(250 * time.Millisecond)
		_ = tx.Commit()
	}()

	// Concurrent read-only queries on the WAL read pool must complete well before the 250ms writer commits.
	readStart := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if _, rErr := st.GetGateState(ctx); rErr != nil {
				errCh <- fmt.Errorf("GetGateState[%d]: %w", idx, rErr)
				return
			}
			if _, rErr := st.ListApprovals(ctx, "", 20); rErr != nil {
				errCh <- fmt.Errorf("ListApprovals[%d]: %w", idx, rErr)
				return
			}
			if _, rErr := st.ListTasks(ctx, 20); rErr != nil {
				errCh <- fmt.Errorf("ListTasks[%d]: %w", idx, rErr)
				return
			}
			if _, rErr := st.ReadWebMetrics(ctx); rErr != nil {
				errCh <- fmt.Errorf("ReadWebMetrics[%d]: %w", idx, rErr)
				return
			}
			if _, rErr := st.TraceWhy(ctx, tsk.ID); rErr != nil {
				errCh <- fmt.Errorf("TraceWhy[%d]: %w", idx, rErr)
				return
			}
		}(i)
	}
	wg.Wait()
	readElapsed := time.Since(readStart)
	<-writerDone

	close(errCh)
	for rErr := range errCh {
		t.Fatal(rErr)
	}
	if readElapsed >= 150*time.Millisecond {
		t.Fatalf("expected concurrent WAL reads to finish without waiting for 250ms writer, took %v", readElapsed)
	}
}

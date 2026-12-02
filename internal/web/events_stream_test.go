package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

type notifyingServerStore struct {
	ServerStore
	listenCalls atomic.Int32
	events      chan store.ChangeNotification
	started     chan struct{}
	startOnce   sync.Once
}

func (n *notifyingServerStore) NotifyChange(context.Context, string, string, string) error {
	return nil
}

func (n *notifyingServerStore) ListenChanges(ctx context.Context, handler func(store.ChangeNotification)) error {
	n.listenCalls.Add(1)
	n.startOnce.Do(func() { close(n.started) })
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-n.events:
			if !ok {
				return nil
			}
			handler(ev)
		}
	}
}

func TestEventsStreamSQLiteReturns501AndFanOutSharesSingleListener(t *testing.T) {
	srv, st, eng, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	token := ReadWorkspaceAuthToken(srv.opts.Config)

	// Default SQLite backend reports realtime_events=false in /api/overview and 501 on /api/v1/events/stream.
	ovReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/overview", nil)
	ovReq.Header.Set("Authorization", "Bearer "+token)
	ovRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ovRec, ovReq)
	var ovPayload struct {
		StoreBackend   string `json:"store_backend"`
		RealtimeEvents bool   `json:"realtime_events"`
	}
	if ovRec.Code != http.StatusOK || json.Unmarshal(ovRec.Body.Bytes(), &ovPayload) != nil || ovPayload.RealtimeEvents || ovPayload.StoreBackend != "sqlite" {
		t.Fatalf("expected sqlite overview with realtime_events=false, got %d body=%s", ovRec.Code, ovRec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 on SQLite store, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Multiple concurrent SSE clients must share ONE underlying ListenChanges connection.
	notifyStore := &notifyingServerStore{
		ServerStore: st,
		events:      make(chan store.ChangeNotification, 4),
		started:     make(chan struct{}),
	}
	srv2, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "XTWIN_TEST_WEB_TOKEN",
		Config:       srv.opts.Config,
		Store:        notifyStore,
		Host:         srv.opts.Host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatalf("web.New with ChangeNotifier failed: %v", err)
	}

	var wg sync.WaitGroup
	recA := httptest.NewRecorder()
	recB := httptest.NewRecorder()
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelA()
	defer cancelB()

	runClient := func(ctx context.Context, rec *httptest.ResponseRecorder) {
		defer wg.Done()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/events/stream", nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token)
		srv2.Handler().ServeHTTP(rec, r)
	}

	wg.Add(2)
	go runClient(ctxA, recA)
	go runClient(ctxB, recB)

	select {
	case <-notifyStore.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shared listener to start")
	}
	// Wait until both subscribers are registered in the hub.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv2.eventsHub.mu.Lock()
		nSubs := len(srv2.eventsHub.subs)
		srv2.eventsHub.mu.Unlock()
		if nSubs == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	notifyStore.events <- store.ChangeNotification{
		Channel:   "xtwin_events",
		Event:     store.ChangeEventApprovalTransitioned,
		Target:    "APR-001",
		Actor:     "owner",
		Timestamp: "2026-11-30T00:00:00Z",
	}
	close(notifyStore.events)
	wg.Wait()

	if calls := notifyStore.listenCalls.Load(); calls != 1 {
		t.Fatalf("expected 2 concurrent SSE clients to share 1 ListenChanges call, got %d", calls)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{"clientA": recA, "clientB": recB} {
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200 SSE stream, got %d body=%s", name, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
			t.Fatalf("%s: expected text/event-stream Content-Type, got %q", name, ct)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "event: xtwin_change") || !strings.Contains(body, store.ChangeEventApprovalTransitioned) || !strings.Contains(body, `"APR-001"`) {
			t.Fatalf("%s: unexpected SSE body: %s", name, body)
		}
	}
}

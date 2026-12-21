package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestL2ChannelWebhookAndStdioCapabilitiesSendAndInteractive(t *testing.T) {
	var (
		mu             sync.Mutex
		webhookMethods []string
		gotReqID       string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeJSONResponse(w, http.StatusOK, map[string]any{
				"state":  "healthy",
				"detail": "wh-ch ok",
			})
			return
		}
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		mu.Lock()
		webhookMethods = append(webhookMethods, req.Method)
		gotReqID = r.Header.Get(logger.RequestIDHeader)
		mu.Unlock()

		switch req.Method {
		case "channel.send":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"ok":true}`),
			})
		case "channel.send_approval_card":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"external_ref":"card-ref-99"}`),
			})
		case "channel.update_callback_card":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"ok":true}`),
			})
		default:
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32601, Message: "unknown method"},
			})
		}
	}))
	defer srv.Close()

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	whDir := filepath.Join(pluginsDir, "wh-rich-ch")
	stdioDir := filepath.Join(pluginsDir, "stdio-sendonly-ch")
	if err := os.MkdirAll(whDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stdioDir, 0o750); err != nil {
		t.Fatal(err)
	}

	whManifest := `api_version: xtwin.io/v1alpha1
name: wh-rich-ch
version: 0.1.0
kind: channel
transport: webhook
endpoint: ` + srv.URL + `/rpc
capabilities:
  - interactive_cards
  - attachments
`
	if err := os.WriteFile(filepath.Join(whDir, "plugin.yaml"), []byte(whManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	stdioScript := `#!/bin/sh
line=$(head -n 1)
case "$line" in
  *'"method":"plugin.health"'*)
    printf '{"jsonrpc":"2.0","id":"1","result":{"state":"healthy","detail":"stdio send-only ready"}}\n'
    ;;
  *'"method":"channel.send"'*)
    printf '{"jsonrpc":"2.0","id":"1","result":{"ok":true}}\n'
    ;;
  *)
    printf '{"jsonrpc":"2.0","id":"1","error":{"code":-32601,"message":"method not found"}}\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(stdioDir, "ch.sh"), []byte(stdioScript), 0o700); err != nil {
		t.Fatal(err)
	}
	stdioManifest := `api_version: xtwin.io/v1alpha1
name: stdio-sendonly-ch
version: 0.1.0
kind: channel
transport: stdio
command: ["sh", "ch.sh"]
`
	if err := os.WriteFile(filepath.Join(stdioDir, "plugin.yaml"), []byte(stdioManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := Load(&config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	channels := host.Channels()
	if len(channels) != 2 {
		t.Fatalf("expected 2 L2 channels mounted, got %d", len(channels))
	}
	byName := make(map[string]sdk.Channel, len(channels))
	for _, ch := range channels {
		byName[ch.Name()] = ch
	}

	// 1. Send-only stdio channel must NOT satisfy ServeableChannel or InteractiveChannel.
	sendOnly := byName["stdio-sendonly-ch"]
	if sendOnly == nil {
		t.Fatal("missing stdio-sendonly-ch")
	}
	if _, isServeable := sendOnly.(sdk.ServeableChannel); isServeable {
		t.Fatal("send-only L2 channel must not implement ServeableChannel")
	}
	if _, isInteractive := sendOnly.(sdk.InteractiveChannel); isInteractive {
		t.Fatal("send-only L2 channel must not implement InteractiveChannel")
	}
	if gotCaps := sdk.ResolveChannelCapabilities(sendOnly); gotCaps != (sdk.ChannelCapabilities{}) {
		t.Fatalf("expected zero ChannelCapabilities for send-only channel, got %+v", gotCaps)
	}
	if err := sendOnly.Send(context.Background(), "thread-1", "hello stdio", nil); err != nil {
		t.Fatalf("stdio Send failed: %v", err)
	}

	// 2. Rich webhook channel supports declared ChannelCapabilities + InteractiveChannel without ServeableChannel.
	rich := byName["wh-rich-ch"]
	if rich == nil {
		t.Fatal("missing wh-rich-ch")
	}
	if _, isServeable := rich.(sdk.ServeableChannel); isServeable {
		t.Fatal("wh-rich-ch without inbound_listen must not implement ServeableChannel")
	}
	richCaps := sdk.ResolveChannelCapabilities(rich)
	if !richCaps.SupportsInteractiveCards || !richCaps.SupportsAttachments || richCaps.SupportsInboundListen {
		t.Fatalf("unexpected wh-rich-ch capabilities: %+v", richCaps)
	}
	ctx := logger.WithRequestID(context.Background(), "req-ch-99")
	if err := rich.Send(ctx, "th-2", "hello webhook", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("webhook Send failed: %v", err)
	}
	ic, ok := rich.(sdk.InteractiveChannel)
	if !ok {
		t.Fatal("expected wh-rich-ch to satisfy sdk.InteractiveChannel")
	}
	ref, err := ic.SendApprovalCard(ctx, "th-2", sdk.ApprovalCard{ApprovalID: "APR-9", Title: "Approve?"})
	if err != nil || ref != "card-ref-99" {
		t.Fatalf("SendApprovalCard got ref=%q err=%v", ref, err)
	}
	if err := ic.UpdateCallbackCard(ctx, ref, sdk.ActionOutcome{ApprovalID: "APR-9", Status: "approved"}, "op-1"); err != nil {
		t.Fatalf("UpdateCallbackCard failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotReqID != "req-ch-99" {
		t.Fatalf("expected X-Request-Id propagated, got %q", gotReqID)
	}
	if len(webhookMethods) != 3 {
		t.Fatalf("expected 3 RPC calls to webhook channel, got %v", webhookMethods)
	}

	reports := host.HealthReports(ctx)
	if len(reports) != 2 {
		t.Fatalf("expected 2 health reports, got %#v", reports)
	}
	for _, rep := range reports {
		if rep.State != sdk.HealthHealthy || rep.Kind != string(sdk.PluginKindChannel) {
			t.Fatalf("unexpected health report: %#v", rep)
		}
	}
}

func TestL2ChannelServeablePollStreamSSEAndWebhookPushBridges(t *testing.T) {
	// 1. Webhook poll bridge.
	var pollStep int
	pollSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "channel.poll" {
			pollStep++
			if pollStep == 1 {
				writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  json.RawMessage(`{"events":[{"id":"ev-p1","actor_id":"u1","thread_id":"t1","text":"from poll"}],"next_cursor":"c1"}`),
				})
				return
			}
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"events":[],"next_cursor":"c1"}`),
			})
			return
		}
		writeJSONResponse(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"ok":true}`)})
	}))
	defer pollSrv.Close()

	// 2. Webhook SSE bridge.
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"ev-sse-1\",\"actor_id\":\"u2\",\"thread_id\":\"t2\",\"text\":\"from sse\"}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true})
	}))
	defer sseSrv.Close()

	// 3. Stdio stream bridge.
	stdioScript := `#!/bin/sh
read -r _
printf '{"jsonrpc":"2.0","method":"channel.event","params":{"id":"ev-st-1","actor_id":"u3","thread_id":"t3","text":"from stdio stream"}}\n'
sleep 0.2
`
	stdioScriptPath := filepath.Join(t.TempDir(), "stream_ch.sh")
	if err := os.WriteFile(stdioScriptPath, []byte(stdioScript), 0o700); err != nil {
		t.Fatal(err)
	}

	// 4. Webhook push bridge (pick free ephemeral port).
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pushAddr := ln.Addr().String()
	_ = ln.Close()

	host, err := Load(&config.Config{
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "poll-ch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindChannel,
				Transport:  sdk.TransportWebhook,
				Endpoint:   pollSrv.URL + "/rpc",
				Env: map[string]string{
					envChannelCapabilities: "inbound_listen",
					envChannelListenMode:   "poll",
					envChannelPollInterval: "20ms",
				},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "sse-ch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindChannel,
				Transport:  sdk.TransportWebhook,
				Endpoint:   sseSrv.URL + "/rpc",
				Env: map[string]string{
					envChannelCapabilities: "inbound_listen",
					envChannelListenMode:   "sse",
					envChannelStreamURL:    sseSrv.URL + "/events",
				},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "stdio-stream-ch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindChannel,
				Transport:  sdk.TransportStdio,
				Command:    []string{stdioScriptPath},
				Env: map[string]string{
					envChannelCapabilities: "inbound_listen",
					envChannelListenMode:   "stream",
				},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "push-ch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindChannel,
				Transport:  sdk.TransportWebhook,
				Endpoint:   "http://127.0.0.1:9/unused",
				Env: map[string]string{
					envChannelCapabilities: "inbound_listen",
					envChannelListenMode:   "webhook",
					envChannelListenAddr:   pushAddr,
					envChannelInboundPath:  "/inbound",
					envChannelSecret:       "top-secret",
				},
			},
		},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	gotCh := make(chan sdk.Event, 8)
	listenCtx, cancelListen := context.WithCancel(context.Background())
	defer cancelListen()

	var wg sync.WaitGroup
	for _, ch := range host.Channels() {
		sc, ok := ch.(sdk.ServeableChannel)
		if !ok {
			t.Fatalf("expected channel %q to implement ServeableChannel", ch.Name())
		}
		wg.Add(1)
		go func(s sdk.ServeableChannel) {
			defer wg.Done()
			_ = s.Listen(listenCtx, func(_ context.Context, ev sdk.Event) {
				gotCh <- ev
			})
		}(sc)
	}

	// Wait briefly for push-ch HTTP server to bind, then verify auth + push delivery.
	var pushResp *http.Response
	client := &http.Client{Timeout: time.Second}
	pushURL := "http://" + pushAddr + "/inbound"
	for range 30 {
		reqUnauth, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, pushURL, bytes.NewBufferString(`{"text":"nope"}`))
		resp, reqErr := client.Do(reqUnauth)
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("expected 401 for missing secret, got %d", resp.StatusCode)
			}
			reqAuth, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, pushURL, bytes.NewBufferString(`{"id":"ev-push-1","actor_id":"u4","thread_id":"t4","text":"from push"}`))
			reqAuth.Header.Set("X-XTwin-Token", "top-secret")
			reqAuth.Header.Set("Content-Type", "application/json")
			pushResp, reqErr = client.Do(reqAuth)
			if reqErr != nil {
				t.Fatalf("push request failed: %v", reqErr)
			}
			_ = pushResp.Body.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pushResp == nil || pushResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted from push bridge, got %#v", pushResp)
	}

	seenTexts := make(map[string]string)
	deadline := time.After(5 * time.Second)
	for len(seenTexts) < 4 {
		select {
		case ev := <-gotCh:
			seenTexts[ev.Channel] = ev.Text
		case <-deadline:
			t.Fatalf("timed out waiting for 4 serveable channel events, got %#v", seenTexts)
		}
	}
	cancelListen()
	wg.Wait()

	if seenTexts["poll-ch"] != "from poll" ||
		seenTexts["sse-ch"] != "from sse" ||
		seenTexts["stdio-stream-ch"] != "from stdio stream" ||
		seenTexts["push-ch"] != "from push" {
		t.Fatalf("unexpected inbound channel events: %#v", seenTexts)
	}
}

func TestL2TrackerForgeAndJobOverWebhookAndStdio(t *testing.T) {
	var syncedTaskID string
	var createdPRTitle string
	var linkedIssue bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeJSONResponse(w, http.StatusOK, map[string]any{"state": "healthy", "detail": "l2 rpc ok"})
			return
		}
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		switch req.Method {
		case "tracker.sync_task":
			var p struct {
				TaskID string `json:"task_id"`
			}
			rawP, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(rawP, &p)
			syncedTaskID = p.TaskID
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"ok":true}`)})
		case "tracker.poll_records":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"records":[{"record_id":"R-1","title":"Row 1","status":"queued","hash":"h1"}]}`),
			})
		case "forge.list_prs":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"prs":[{"owner":"org","repo":"app","number":7,"title":"Fix bug","state":"open","html_url":"https://git.local/7"}]}`),
			})
		case "forge.get_pr":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"owner":"org","repo":"app","number":7,"title":"Fix bug","state":"merged","merged":true,"html_url":"https://git.local/7"}`),
			})
		case "forge.create_pr":
			var p sdk.CreatePRRequest
			rawP, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(rawP, &p)
			createdPRTitle = p.Title
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"owner":"org","repo":"app","number":8,"title":"` + p.Title + `","state":"open","html_url":"https://git.local/8"}`),
			})
		case "forge.list_comments":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"comments":[{"id":"c1","author":"rev","body":"LGTM"}]}`),
			})
		case "forge.get_issue":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"owner":"org","repo":"app","number":99,"title":"Issue 99","state":"open"}`),
			})
		case "forge.link_issue":
			linkedIssue = true
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"ok":true}`)})
		case "forge.close_issue":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"owner":"org","repo":"app","number":99,"title":"Issue 99","state":"closed"}`),
			})
		case "job.run":
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"checked":3,"changed":1,"summary":"webhook job synced"}`),
			})
		default:
			writeJSONResponse(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCError{Code: -32601, Message: "not found"}})
		}
	}))
	defer srv.Close()

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	jobDir := filepath.Join(pluginsDir, "stdio-job")
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		t.Fatal(err)
	}
	jobScript := `#!/bin/sh
line=$(head -n 1)
case "$line" in
  *'"method":"plugin.health"'*)
    printf '{"jsonrpc":"2.0","id":"1","result":{"state":"healthy","detail":"stdio-job ok"}}\n'
    ;;
  *'"method":"job.run"'*)
    printf '{"jsonrpc":"2.0","id":"1","result":{"checked":2,"changed":1,"summary":"stdio job ok"}}\n'
    ;;
  *)
    printf '{"jsonrpc":"2.0","id":"1","error":{"code":-32601,"message":"method not found"}}\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(jobDir, "run.sh"), []byte(jobScript), 0o700); err != nil {
		t.Fatal(err)
	}
	jobManifest := `api_version: xtwin.io/v1alpha1
name: stdio-job
version: 0.1.0
kind: job
transport: stdio
command: ["sh", "run.sh"]
interval: 30s
`
	if err := os.WriteFile(filepath.Join(jobDir, "plugin.yaml"), []byte(jobManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := Load(&config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-tracker-plain",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindTracker,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/rpc",
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-tracker-watch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindTracker,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/rpc",
				Env:        map[string]string{envTrackerWatchable: "true"},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-forge",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindForge,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/rpc",
				Env:        map[string]string{envForgeIssues: "true"},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-job",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindJob,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/rpc",
				Env:        map[string]string{envJobInterval: "45s"},
			},
		},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	ctx := context.Background()
	trackers := make(map[string]sdk.Tracker)
	for _, tr := range host.Trackers() {
		trackers[tr.Name()] = tr
	}
	if _, isWatchable := trackers["wh-tracker-plain"].(sdk.WatchableTracker); isWatchable {
		t.Fatal("wh-tracker-plain must NOT implement WatchableTracker")
	}
	if err := trackers["wh-tracker-plain"].SyncTask(ctx, "T-10", "done", map[string]any{"pr": 7}); err != nil {
		t.Fatalf("SyncTask failed: %v", err)
	}
	if syncedTaskID != "T-10" {
		t.Fatalf("expected T-10 synced, got %q", syncedTaskID)
	}
	wt, ok := trackers["wh-tracker-watch"].(sdk.WatchableTracker)
	if !ok {
		t.Fatal("wh-tracker-watch must implement WatchableTracker")
	}
	recs, err := wt.PollRecords(ctx, 10)
	if err != nil || len(recs) != 1 || recs[0].RecordID != "R-1" {
		t.Fatalf("PollRecords unexpected result: %#v err=%v", recs, err)
	}

	fg, ok := host.ResolveForge("wh-forge")
	if !ok {
		t.Fatal("expected wh-forge mounted")
	}
	prs, err := fg.ListPRs(ctx, "org", "app", "open", 10)
	if err != nil || len(prs) != 1 || prs[0].Forge != "wh-forge" {
		t.Fatalf("ListPRs unexpected: %#v err=%v", prs, err)
	}
	pr, err := fg.GetPR(ctx, "org", "app", 7)
	if err != nil || !pr.Merged {
		t.Fatalf("GetPR unexpected: %#v err=%v", pr, err)
	}
	created, err := fg.CreatePR(ctx, sdk.CreatePRRequest{Owner: "org", Repo: "app", Head: "feat", Base: "main", Title: "Add L2"})
	if err != nil || created.Number != 8 || createdPRTitle != "Add L2" {
		t.Fatalf("CreatePR unexpected: %#v err=%v", created, err)
	}
	comments, err := fg.ListComments(ctx, "org", "app", 7)
	if err != nil || len(comments) != 1 || comments[0].Body != "LGTM" {
		t.Fatalf("ListComments unexpected: %#v err=%v", comments, err)
	}
	ifg, ok := fg.(sdk.IssueForge)
	if !ok {
		t.Fatal("expected wh-forge with XTWIN_FORGE_ISSUES=true to satisfy sdk.IssueForge")
	}
	issue, err := ifg.GetIssue(ctx, "org", "app", 99)
	if err != nil || issue.Number != 99 {
		t.Fatalf("GetIssue unexpected: %#v err=%v", issue, err)
	}
	if err := ifg.LinkIssue(ctx, sdk.LinkIssueRequest{Owner: "org", Repo: "app", Number: 99, RefProject: "org/app", RefNumber: 8}); err != nil || !linkedIssue {
		t.Fatalf("LinkIssue failed: %v", err)
	}
	closedIssue, err := ifg.CloseIssue(ctx, sdk.CloseIssueRequest{Owner: "org", Repo: "app", Number: 99})
	if err != nil || closedIssue.State != "closed" {
		t.Fatalf("CloseIssue unexpected: %#v err=%v", closedIssue, err)
	}

	jobs := make(map[string]sdk.Job)
	for _, jb := range host.Jobs() {
		jobs[jb.Name()] = jb
	}
	if jobs["stdio-job"] == nil || jobs["stdio-job"].Interval() != 30*time.Second {
		t.Fatalf("unexpected stdio-job: %#v", jobs["stdio-job"])
	}
	if jobs["wh-job"] == nil || jobs["wh-job"].Interval() != 45*time.Second {
		t.Fatalf("unexpected wh-job: %#v", jobs["wh-job"])
	}
	resStdio, err := jobs["stdio-job"].Run(ctx, true)
	if err != nil || resStdio.JobName != "stdio-job" || !resStdio.DryRun || resStdio.Changed != 1 {
		t.Fatalf("unexpected stdio-job Run result: %#v err=%v", resStdio, err)
	}
	resWH, err := jobs["wh-job"].Run(ctx, false)
	if err != nil || resWH.JobName != "wh-job" || resWH.Checked != 3 || resWH.Changed != 1 {
		t.Fatalf("unexpected wh-job Run result: %#v err=%v", resWH, err)
	}

	reports := host.HealthReports(ctx)
	if len(reports) != 5 {
		t.Fatalf("expected 5 health reports (2 trackers + 1 forge + 2 jobs), got %d: %#v", len(reports), reports)
	}
	for _, rep := range reports {
		if rep.State != sdk.HealthHealthy {
			t.Fatalf("expected healthy report, got %#v", rep)
		}
	}
}

func TestStdioTrackerExampleIntegration(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	exampleDir := filepath.Join("..", "..", "examples", "plugins", "stdio-tracker")
	scanRep, scanErr := security.Scan(context.Background(), exampleDir, security.ScanOptions{})
	if scanErr != nil {
		t.Fatalf("security.Scan failed: %v", scanErr)
	}
	if scanRep.Stats.RedlineHits > 0 || len(scanRep.Findings) > 0 {
		t.Fatalf("expected stdio-tracker example to pass security scan cleanly, got %#v", scanRep)
	}

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	dstDir := filepath.Join(pluginsDir, "stdio-tracker")
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, fname := range []string{"plugin.yaml", "tracker.py"} {
		data, err := os.ReadFile(filepath.Join(exampleDir, fname))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, fname), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ledgerFile := filepath.Join(t.TempDir(), "ledger.json")
	t.Setenv("XTWIN_TRACKER_LEDGER", ledgerFile)

	host, err := Load(&config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load stdio-tracker failed: %v", err)
	}

	ctx := logger.WithRequestID(context.Background(), "req-example-1")
	reports := host.HealthReports(ctx)
	if len(reports) != 1 || reports[0].State != sdk.HealthHealthy || !strings.Contains(reports[0].Detail, "stdio-tracker ledger ready") {
		t.Fatalf("unexpected stdio-tracker health report: %#v", reports)
	}

	trackers := host.Trackers()
	if len(trackers) != 1 {
		t.Fatalf("expected 1 tracker, got %d", len(trackers))
	}
	wt, ok := trackers[0].(sdk.WatchableTracker)
	if !ok {
		t.Fatal("expected stdio-tracker to satisfy sdk.WatchableTracker")
	}

	if err := wt.SyncTask(ctx, "T-42", "in_progress", map[string]any{"title": "Implement L2 tracker"}); err != nil {
		t.Fatalf("SyncTask failed: %v", err)
	}
	recs, err := wt.PollRecords(ctx, 10)
	if err != nil {
		t.Fatalf("PollRecords failed: %v", err)
	}
	if len(recs) != 1 || recs[0].RecordID != "T-42" || recs[0].Status != "in_progress" || recs[0].Title != "Implement L2 tracker" || recs[0].Hash == "" {
		t.Fatalf("unexpected polled records: %#v", recs)
	}
}

func TestStdioPluginInjectsXtwinBinAndRespectsManifestOverride(t *testing.T) {
	t.Setenv("XTWIN_BIN", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "echo_env.sh")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"result\":{\"state\":\"healthy\",\"detail\":\"%s\"}}\\n' \"$XTWIN_BIN\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	defaultPlugin := newStdioPlugin(sdk.PluginManifest{
		Name:      "echo-default-bin",
		Kind:      sdk.PluginKindExecutor,
		Transport: sdk.TransportStdio,
		Command:   []string{scriptPath},
	})
	repDefault := defaultPlugin.Health(context.Background())
	if repDefault.State != sdk.HealthHealthy || repDefault.Detail != exe {
		t.Fatalf("expected injected XTWIN_BIN=%q, got %#v", exe, repDefault)
	}

	overridePlugin := newStdioPlugin(sdk.PluginManifest{
		Name:      "echo-override-bin",
		Kind:      sdk.PluginKindExecutor,
		Transport: sdk.TransportStdio,
		Command:   []string{scriptPath},
		Env:       map[string]string{"XTWIN_BIN": "/custom/xtwin"},
	})
	repOverride := overridePlugin.Health(context.Background())
	if repOverride.State != sdk.HealthHealthy || repOverride.Detail != "/custom/xtwin" {
		t.Fatalf("expected manifest XTWIN_BIN override=/custom/xtwin, got %#v", repOverride)
	}
}

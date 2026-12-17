package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func mockLookPath(present ...string) func(string) (string, error) {
	set := make(map[string]struct{}, len(present))
	for _, b := range present {
		set[b] = struct{}{}
	}
	return func(file string) (string, error) {
		if _, ok := set[file]; ok {
			return "/usr/local/bin/" + file, nil
		}
		return "", errors.New("executable file not found in $PATH")
	}
}

func mockLookupEnv(kv map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := kv[key]
		return v, ok
	}
}

func TestCatalogCompletenessAndFind(t *testing.T) {
	specs := Catalog()
	expectedIDs := []string{
		IDExecutorOpenAI, IDExecutorACP, IDExecutorPi, IDExecutorMultica, IDExecutorOrca, IDExecutorCLI,
		IDChannelWeb, IDChannelTelegram, IDChannelFeishu, IDChannelDingTalk,
		IDKnowledgeLocalVault, IDKnowledgeGitVault, IDKnowledgeEmbeddings,
		IDIntegrationForge, IDIntegrationMCP, IDIntegrationPlugins,
		IDGovernanceGate, IDGovernanceBudget, IDGovernanceSecurityScan,
	}
	if len(specs) != len(expectedIDs) {
		t.Fatalf("expected %d catalog entries, got %d", len(expectedIDs), len(specs))
	}

	seen := make(map[string]struct{}, len(specs))
	groupCounts := make(map[Group]int, len(AllGroups()))
	for _, sp := range specs {
		if _, dup := seen[sp.ID]; dup {
			t.Fatalf("duplicate capability ID %q", sp.ID)
		}
		seen[sp.ID] = struct{}{}
		groupCounts[sp.Group]++
		if strings.TrimSpace(sp.Name) == "" {
			t.Fatalf("capability %q missing Name", sp.ID)
		}
		if len(strings.TrimSpace(sp.ValueSummary)) < 25 {
			t.Fatalf("capability %q has overly terse ValueSummary: %q", sp.ID, sp.ValueSummary)
		}
		if strings.TrimSpace(sp.InstallHint) == "" {
			t.Fatalf("capability %q missing InstallHint", sp.ID)
		}
		if strings.TrimSpace(sp.ConfigPathHint) == "" {
			t.Fatalf("capability %q missing ConfigPathHint", sp.ID)
		}
	}

	for _, id := range expectedIDs {
		if _, ok := seen[id]; !ok {
			t.Fatalf("missing expected capability ID %q in catalog", id)
		}
		got, ok := Find("  " + strings.ToUpper(id) + "  ")
		if !ok || got.ID != id {
			t.Fatalf("Find(%q) returned (%+v, %v)", id, got, ok)
		}
	}

	for _, g := range AllGroups() {
		if groupCounts[g] == 0 {
			t.Fatalf("group %q has no capabilities", g)
		}
		byGroup := CatalogByGroup(g)
		if len(byGroup) != groupCounts[g] {
			t.Fatalf("CatalogByGroup(%q) len=%d, want %d", g, len(byGroup), groupCounts[g])
		}
	}

	if _, ok := Find(""); ok {
		t.Fatal("expected Find(\"\") to return false")
	}
	if _, ok := Find("nonexistent.capability"); ok {
		t.Fatal("expected Find(nonexistent) to return false")
	}

	// Verify Find returns a deep copy so mutations do not pollute catalog.
	sp, ok := Find(IDExecutorACP)
	if !ok || len(sp.AnyOfCLIs) == 0 {
		t.Fatalf("expected AnyOfCLIs on %s", IDExecutorACP)
	}
	sp.AnyOfCLIs[0] = "mutated-cli"
	fresh, _ := Find(IDExecutorACP)
	if fresh.AnyOfCLIs[0] == "mutated-cli" {
		t.Fatal("mutating Find result corrupted global catalog")
	}
}

func TestProbeNilConfigPreInitHostDiscovery(t *testing.T) {
	t.Run("empty_host_separates_ready_from_missing_prereq", func(t *testing.T) {
		rep := Probe(context.Background(), nil, ProbeOptions{
			LookPath:  mockLookPath(),
			LookupEnv: mockLookupEnv(nil),
		})
		if rep.Summary.Total != len(Catalog()) {
			t.Fatalf("expected total=%d, got %d", len(Catalog()), rep.Summary.Total)
		}
		if rep.Summary.Enabled != 0 || rep.Summary.ExplicitlyDisabled != 0 {
			t.Fatalf("expected 0 enabled and 0 dismissed for nil cfg, got %+v", rep.Summary)
		}
		if rep.Summary.Ready+rep.Summary.MissingPrereq != rep.Summary.Total {
			t.Fatalf("summary counts do not add up: %+v", rep.Summary)
		}

		// Built-in zero-prereq capabilities should be ready for 1-click enable.
		for _, id := range []string{
			IDExecutorCLI, IDChannelWeb, IDKnowledgeLocalVault,
			IDIntegrationMCP, IDIntegrationPlugins,
			IDGovernanceGate, IDGovernanceBudget, IDGovernanceSecurityScan,
		} {
			st, ok := rep.Find(id)
			if !ok || st.State != StateReady {
				t.Fatalf("expected %s to be ready on empty host, got %+v (ok=%v)", id, st, ok)
			}
		}

		// External CLI / env capabilities must report missing_prereq with actionable missing lists.
		openaiSt, _ := rep.Find(IDExecutorOpenAI)
		if openaiSt.State != StateMissingPrereq || len(openaiSt.MissingEnvVars) != 1 || openaiSt.MissingEnvVars[0] != "OPENAI_API_KEY" {
			t.Fatalf("unexpected openai status: %+v", openaiSt)
		}
		acpSt, _ := rep.Find(IDExecutorACP)
		if acpSt.State != StateMissingPrereq || len(acpSt.MissingCLIs) != 3 {
			t.Fatalf("unexpected acp status: %+v", acpSt)
		}
		forgeSt, _ := rep.Find(IDIntegrationForge)
		if forgeSt.State != StateMissingPrereq || len(forgeSt.MissingEnvVars) != 3 {
			t.Fatalf("unexpected forge status: %+v", forgeSt)
		}
	})

	t.Run("detected_host_prereqs_flip_to_ready", func(t *testing.T) {
		rep := Probe(context.Background(), nil, ProbeOptions{
			LookPath: mockLookPath("claude", "omp", "dws", "git"),
			LookupEnv: mockLookupEnv(map[string]string{
				"OPENAI_API_KEY":     "sk-placeholder",
				"TELEGRAM_BOT_TOKEN": "1234:placeholder",
				"GITLAB_TOKEN":       "glpat-placeholder",
			}),
		})
		for _, id := range []string{
			IDExecutorOpenAI, IDExecutorACP, IDExecutorPi,
			IDChannelTelegram, IDChannelDingTalk,
			IDKnowledgeGitVault, IDKnowledgeEmbeddings, IDIntegrationForge,
		} {
			st, ok := rep.Find(id)
			if !ok || st.State != StateReady {
				t.Fatalf("expected %s to be ready when prereqs detected, got %+v", id, st)
			}
		}
		for _, id := range []string{IDExecutorMultica, IDExecutorOrca, IDChannelFeishu} {
			st, _ := rep.Find(id)
			if st.State != StateMissingPrereq || len(st.MissingCLIs) != 1 {
				t.Fatalf("expected %s to remain missing_prereq, got %+v", id, st)
			}
		}
	})
}

func TestProbeFourStatesAndHealthDetails(t *testing.T) {
	ws := t.TempDir()
	existingVault := filepath.Join(ws, "notes")
	if err := os.MkdirAll(existingVault, 0o750); err != nil {
		t.Fatal(err)
	}
	lockfile := filepath.Join(ws, "security.lock")
	if err := os.WriteFile(lockfile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "acme-team"},
		Gate:      config.GateConfig{Mode: config.GateAutoLowRisk, Paused: false},
		Budget:    config.BudgetConfig{MonthlyLimitUSD: 50, WarnPercent: 80, HardStop: true},
		Security:  config.SecurityConfig{EnforceOnLoad: true, LockfilePath: lockfile},
		Executor: config.ExecutorConfig{
			Type:  "openai",
			Model: "gpt-4o-mini",
		},
		Executors: config.ExecutorsConfig{
			ACP:     &config.ACPExecutorConfig{Enabled: true},
			Pi:      &config.PiExecutorConfig{Enabled: true, CLIBin: "custom-omp"},
			Multica: &config.MulticaExecutorConfig{Enabled: true},
		},
		Web: config.WebConfig{
			Enabled: true,
			Addr:    "127.0.0.1:8080",
		},
		Channels: config.ChannelsConfig{
			Telegram: &config.TelegramChannelConfig{Enabled: true, TokenEnv: "CUSTOM_TG_TOKEN"},
			DingTalk: &config.DingTalkChannelConfig{Enabled: true},
		},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults: []config.VaultConfig{
				{ID: "local", Mode: config.VaultModeLocal, RootPath: existingVault},
				{ID: "team", Mode: config.VaultModeGit, GitRemoteURL: "https://example.com/team-kb.git"},
			},
			Embedding: config.EmbeddingConfig{
				Enabled: true,
				BaseURL: "http://127.0.0.1:11434/v1",
				Model:   "nomic-embed-text",
			},
		},
		Repos: map[string]config.RepoConfig{
			"app": {Forge: config.ForgeGitHub, Owner: "acme", Repo: "app"},
			"ops": {Forge: config.ForgeGitLab, Owner: "acme", Repo: "ops"},
		},
		MCPServers: []config.MCPServerConfig{
			{Name: "docs", Transport: "stdio", Command: []string{"npx", "-y", "mcp-docs"}},
			{Name: "remote", Transport: "http", URL: "https://mcp.example.com"},
		},
		Plugins: []sdk.PluginManifest{
			{Name: "daily-brief"},
		},
		Capabilities: config.CapabilitiesConfig{
			Dismissed: []string{IDChannelFeishu, IDExecutorOrca},
		},
	}

	rep := Probe(context.Background(), cfg, ProbeOptions{
		LookPath: mockLookPath("codex", "custom-omp", "dws", "git", "npx"),
		LookupEnv: mockLookupEnv(map[string]string{
			"OPENAI_API_KEY":  "sk-acme-dummy",
			"CUSTOM_TG_TOKEN": "tg-dummy",
			"GITHUB_TOKEN":    "gh-dummy",
			// GITLAB_TOKEN intentionally omitted to verify enabled-but-unhealthy reporting.
		}),
	})

	if rep.Workspace != "acme-team" {
		t.Fatalf("expected workspace acme-team, got %q", rep.Workspace)
	}

	// Enabled & healthy checks.
	healthyEnabled := []string{
		IDExecutorOpenAI, IDExecutorACP, IDExecutorPi,
		IDChannelWeb, IDChannelTelegram, IDChannelDingTalk,
		IDKnowledgeLocalVault, IDKnowledgeGitVault, IDKnowledgeEmbeddings,
		IDIntegrationMCP, IDIntegrationPlugins,
		IDGovernanceGate, IDGovernanceBudget, IDGovernanceSecurityScan,
	}
	for _, id := range healthyEnabled {
		st, ok := rep.Find(id)
		if !ok || st.State != StateEnabled || !st.Healthy {
			t.Fatalf("expected %s enabled+healthy, got %+v", id, st)
		}
		if strings.TrimSpace(st.HealthDetail) == "" {
			t.Fatalf("expected non-empty HealthDetail for enabled capability %s", id)
		}
	}

	// Enabled & unhealthy: multica missing CLI, forge missing GITLAB_TOKEN.
	multicaSt, _ := rep.Find(IDExecutorMultica)
	if multicaSt.State != StateEnabled || multicaSt.Healthy || len(multicaSt.MissingCLIs) != 1 || multicaSt.MissingCLIs[0] != "multica" {
		t.Fatalf("expected multica enabled+unhealthy missing multica CLI, got %+v", multicaSt)
	}
	forgeSt, _ := rep.Find(IDIntegrationForge)
	if forgeSt.State != StateEnabled || forgeSt.Healthy || len(forgeSt.MissingEnvVars) != 1 || forgeSt.MissingEnvVars[0] != "GITLAB_TOKEN" {
		t.Fatalf("expected forge enabled+unhealthy missing GITLAB_TOKEN, got %+v", forgeSt)
	}
	if !forgeSt.EnvPresent["GITHUB_TOKEN"] || forgeSt.EnvPresent["GITLAB_TOKEN"] {
		t.Fatalf("unexpected forge EnvPresent map: %+v", forgeSt.EnvPresent)
	}

	// Explicitly disabled checks.
	for _, id := range []string{IDChannelFeishu, IDExecutorOrca} {
		st, _ := rep.Find(id)
		if st.State != StateExplicitlyDisabled {
			t.Fatalf("expected %s explicitly_disabled, got %+v", id, st)
		}
	}

	// Remaining unconfigured zero-prereq capability is ready.
	cliSt, _ := rep.Find(IDExecutorCLI)
	if cliSt.State != StateReady {
		t.Fatalf("expected %s ready, got %+v", IDExecutorCLI, cliSt)
	}

	// Verify summary arithmetic & helper filters.
	if rep.Summary.Enabled != len(healthyEnabled)+2 ||
		rep.Summary.EnabledHealthy != len(healthyEnabled) ||
		rep.Summary.EnabledUnhealthy != 2 ||
		rep.Summary.ExplicitlyDisabled != 2 ||
		rep.Summary.Ready != 1 ||
		rep.Summary.MissingPrereq != 0 {
		t.Fatalf("unexpected summary: %+v", rep.Summary)
	}
	if len(rep.FilterByState(StateExplicitlyDisabled)) != 2 {
		t.Fatalf("FilterByState(explicitly_disabled) mismatch")
	}
	if len(rep.FilterByGroup(GroupChannels)) != 4 {
		t.Fatalf("FilterByGroup(channels) expected 4, got %d", len(rep.FilterByGroup(GroupChannels)))
	}
}

func TestProbeEdgeHealthCases(t *testing.T) {
	t.Run("local_ollama_openai_needs_no_api_key", func(t *testing.T) {
		cfg := &config.Config{
			Executor: config.ExecutorConfig{
				Type:    "openai",
				BaseURL: "http://localhost:11434/v1",
				Model:   "llama3",
			},
		}
		rep := Probe(context.Background(), cfg, ProbeOptions{
			LookPath:  mockLookPath(),
			LookupEnv: mockLookupEnv(nil),
		})
		st, _ := rep.Find(IDExecutorOpenAI)
		if st.State != StateEnabled || !st.Healthy {
			t.Fatalf("expected local openai endpoint healthy without API key, got %+v", st)
		}
	})

	t.Run("non_loopback_web_without_token_is_unhealthy", func(t *testing.T) {
		cfg := &config.Config{
			Web: config.WebConfig{
				Enabled: true,
				Addr:    "0.0.0.0:8080",
			},
		}
		rep := Probe(context.Background(), cfg, ProbeOptions{
			LookPath:  mockLookPath(),
			LookupEnv: mockLookupEnv(nil),
		})
		st, _ := rep.Find(IDChannelWeb)
		if st.State != StateEnabled || st.Healthy || len(st.MissingEnvVars) != 1 || st.MissingEnvVars[0] != config.DefaultWebAuthTokenEnv {
			t.Fatalf("expected non-loopback web without token unhealthy, got %+v", st)
		}
	})

	t.Run("executor_cli_variants", func(t *testing.T) {
		// Remote node delegated CLI executor does not require local binary.
		cfgRemote := &config.Config{
			Executor: config.ExecutorConfig{
				Type:     "cli",
				Command:  []string{"remote-tool", "--run"},
				NodeHost: "worker-1",
			},
		}
		repRemote := Probe(context.Background(), cfgRemote, ProbeOptions{
			LookPath:  mockLookPath(),
			LookupEnv: mockLookupEnv(nil),
		})
		stRemote, _ := repRemote.Find(IDExecutorCLI)
		if stRemote.State != StateEnabled || !stRemote.Healthy {
			t.Fatalf("expected remote node cli executor healthy, got %+v", stRemote)
		}

		// Missing local CLI binary marks unhealthy.
		cfgMissing := &config.Config{
			Executor: config.ExecutorConfig{
				Type:    "cli",
				Command: []string{"missing-script"},
			},
		}
		repMissing := Probe(context.Background(), cfgMissing, ProbeOptions{
			LookPath:  mockLookPath(),
			LookupEnv: mockLookupEnv(nil),
		})
		stMissing, _ := repMissing.Find(IDExecutorCLI)
		if stMissing.State != StateEnabled || stMissing.Healthy || len(stMissing.MissingCLIs) != 1 {
			t.Fatalf("expected missing local cli executor unhealthy, got %+v", stMissing)
		}
	})

	t.Run("missing_local_vault_and_lockfile_and_mcp_binary_unhealthy", func(t *testing.T) {
		cfg := &config.Config{
			Knowledge: config.KnowledgeConfig{
				Enabled: true,
				Vaults: []config.VaultConfig{
					{ID: "missing", Mode: config.VaultModeLocal, RootPath: "/nonexistent/xtwin-vault-path"},
					{ID: "git-no-remote", Mode: config.VaultModeGit},
				},
			},
			Security: config.SecurityConfig{
				EnforceOnLoad: true,
				LockfilePath:  "/nonexistent/xtwin-security.lock",
			},
			MCPServers: []config.MCPServerConfig{
				{Name: "broken-stdio", Transport: "stdio", Command: []string{"missing-mcp-bin"}},
			},
			Plugins: []sdk.PluginManifest{
				{Name: "broken-l2", Command: []string{"missing-plugin-bin"}},
			},
		}
		rep := Probe(context.Background(), cfg, ProbeOptions{
			LookPath:  mockLookPath("git"),
			LookupEnv: mockLookupEnv(nil),
			Stat: func(string) (os.FileInfo, error) {
				return nil, os.ErrNotExist
			},
		})
		for _, id := range []string{
			IDKnowledgeLocalVault, IDKnowledgeGitVault,
			IDGovernanceSecurityScan, IDIntegrationMCP, IDIntegrationPlugins,
		} {
			st, _ := rep.Find(id)
			if st.State != StateEnabled || st.Healthy {
				t.Fatalf("expected %s enabled+unhealthy, got %+v", id, st)
			}
		}
	})
}

func TestProbeNeverLeaksSecretsAndRedactsErrors(t *testing.T) {
	secrets := []string{
		"sk-proj-superSecretOpenAIKey9876543210abcdef",
		"123456789:AAHsuperSecretTelegramTokenValue987654",
		"ghp_superSecretGitHubTokenValue1234567890abcd",
		"xtwin-web-topsecret-token-value-999999",
		"sk-leaked-in-error-1234567890abcdef1234567890",
	}

	cfg := &config.Config{
		Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o"},
		Web:      config.WebConfig{Enabled: true, Addr: "0.0.0.0:8080"},
		Channels: config.ChannelsConfig{
			Telegram: &config.TelegramChannelConfig{Enabled: true},
			DingTalk: &config.DingTalkChannelConfig{Enabled: true},
		},
		Security: config.SecurityConfig{
			EnforceOnLoad: true,
			LockfilePath:  "/tmp/secret-lock",
		},
		Repos: map[string]config.RepoConfig{
			"demo": {Forge: config.ForgeGitHub, Owner: "acme", Repo: "demo"},
		},
	}

	rep := Probe(context.Background(), cfg, ProbeOptions{
		LookPath: func(file string) (string, error) {
			return "", errors.New("lookup failed: Authorization: Bearer " + secrets[4])
		},
		LookupEnv: mockLookupEnv(map[string]string{
			"OPENAI_API_KEY":     secrets[0],
			"TELEGRAM_BOT_TOKEN": secrets[1],
			"GITHUB_TOKEN":       secrets[2],
			"XTWIN_WEB_TOKEN":    secrets[3],
		}),
		Stat: func(string) (os.FileInfo, error) {
			return nil, errors.New("stat failed with token=" + secrets[4])
		},
	})

	rawJSON, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal(Report) failed: %v", err)
	}
	payload := string(rawJSON)
	for _, secret := range secrets {
		if strings.Contains(payload, secret) {
			t.Fatalf("secret value %q leaked into serialized Report: %s", secret, payload)
		}
	}

	// Env presence booleans must still be accurately recorded by variable name.
	openaiSt, _ := rep.Find(IDExecutorOpenAI)
	if !openaiSt.EnvPresent["OPENAI_API_KEY"] {
		t.Fatalf("expected OPENAI_API_KEY present=true, got %+v", openaiSt.EnvPresent)
	}
	dtSt, _ := rep.Find(IDChannelDingTalk)
	if !strings.Contains(dtSt.HealthDetail, "***") {
		t.Fatalf("expected redacted error in dingtalk HealthDetail, got %q", dtSt.HealthDetail)
	}
	secSt, _ := rep.Find(IDGovernanceSecurityScan)
	if !strings.Contains(secSt.HealthDetail, "***") {
		t.Fatalf("expected redacted error in security_scan HealthDetail, got %q", secSt.HealthDetail)
	}
}

func TestProbeCanceledContextAndConcurrentRace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cfg := &config.Config{
		Web:          config.WebConfig{Enabled: true},
		Capabilities: config.CapabilitiesConfig{Dismissed: []string{IDChannelFeishu}},
	}
	rep := Probe(ctx, cfg, ProbeOptions{
		LookPath:  mockLookPath(),
		LookupEnv: mockLookupEnv(nil),
	})
	webSt, _ := rep.Find(IDChannelWeb)
	if webSt.State != StateEnabled || webSt.Healthy || webSt.HealthDetail == "" {
		t.Fatalf("expected canceled enabled web to report unhealthy with detail, got %+v", webSt)
	}
	feishuSt, _ := rep.Find(IDChannelFeishu)
	if feishuSt.State != StateExplicitlyDisabled {
		t.Fatalf("expected canceled dismissed feishu to remain explicitly_disabled, got %+v", feishuSt)
	}

	// Concurrent race check sharing the same config across goroutines.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := Probe(context.Background(), cfg, ProbeOptions{
				LookPath:  mockLookPath("git", "dws"),
				LookupEnv: mockLookupEnv(map[string]string{"OPENAI_API_KEY": "sk-race-test"}),
			})
			if r.Summary.Total != len(Catalog()) {
				t.Errorf("unexpected total %d", r.Summary.Total)
			}
		}()
	}
	wg.Wait()
}

package intake

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestDirectoryCachePersistReloadConcurrencyAndSymlinkGuard(t *testing.T) {
	dataDir := t.TempDir()
	dc := NewDirectoryCache(dataDir)

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dc.ObserveEvent(sdk.Event{
				Channel:  "feishu",
				ThreadID: "oc_room_" + strings.Repeat("x", idx%3) + string(rune('a'+(idx%26))) + "_" + time.Duration(idx).String(),
				Metadata: map[string]string{"thread_name": "Support Group"},
			})
			dc.ObserveEvent(sdk.Event{
				Channel:  "feishu",
				ThreadID: "oc_release_room",
				Metadata: map[string]string{"thread_name": "Order-API Support Group"},
			})
			_ = dc.LookupTitle("feishu", "oc_release_room")
		}(i)
	}
	wg.Wait()

	cachePath := filepath.Join(dataDir, "directory_cache.json")
	fi, err := os.Lstat(cachePath)
	if err != nil {
		t.Fatalf("expected directory_cache.json written: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on directory_cache.json, got %o", fi.Mode().Perm())
	}

	reloaded := NewDirectoryCache(dataDir)
	if got := reloaded.LookupTitle("feishu", "oc_release_room"); got != "Order-API Support Group" {
		t.Fatalf("expected reloaded title 'Order-API Support Group', got %q", got)
	}
	for i := 0; i < 64; i++ {
		tid := "oc_room_" + strings.Repeat("x", i%3) + string(rune('a'+(i%26))) + "_" + time.Duration(i).String()
		if got := reloaded.LookupTitle("feishu", tid); got != "Support Group" {
			t.Fatalf("lost concurrent directory_cache entry on disk for %s: got %q", tid, got)
		}
	}

	// Symlink guard: refuse overwriting a symlinked directory_cache.json.
	symDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"sentinel":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symDir, "directory_cache.json")); err != nil {
		t.Fatal(err)
	}
	symCache := NewDirectoryCache(symDir)
	symCache.ObserveEvent(sdk.Event{
		Channel:  "telegram",
		ThreadID: "-10099",
		Metadata: map[string]string{"thread_name": "Incident Room"},
	})
	rawOutside, _ := os.ReadFile(outside)
	if string(rawOutside) != `{"sentinel":true}` {
		t.Fatalf("expected symlink target untouched, got %q", string(rawOutside))
	}
}

func TestRouterLayeredRouteEventQuotedIsolationAndLKGReload(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {
				RoutePrefix: "/ask",
				RouteLabel:  "General Assistant",
			},
			"sre": {
				RoutePrefix:    "/sre",
				RouteLabel:     "SRE Specialist",
				MentionAliases: []string{"sre-bot", "@oncall"},
				MatchChannels:  []string{"feishu", "dingtalk"},
				MatchKeywords:  []string{`(?i)\b(?:502|oomkilled|crashloop)\b`},
			},
			"release": {
				RoutePrefix:      "/rel",
				RouteLabel:       "Release Guard",
				MatchThreadNames: []string{"release-room"},
				MatchKeywords:    []string{`(?i)\b(?:rollback|canary|deploy)\b`},
				ExclusiveThread:  true,
			},
			"billing": {
				MatchThreads: []string{"oc_billing_thread"},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}

	r := NewRouter(cfg)

	// Layer 1: Built-in control commands (/digest, /executor) win even inside an exclusive thread!
	mCtrl := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "/executor openai",
		Metadata: map[string]string{"thread_name": "Prod Release-Room"},
	})
	if mCtrl.Mode != RouteModeControl || mCtrl.Action != ActionEngineSet || mCtrl.ExecutorType != "openai" {
		t.Fatalf("Layer 1 failed: expected /executor control route, got %+v", mCtrl)
	}

	// Layer 2: Explicit /prefix beats thread bindings and keywords.
	mPfx := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_billing_thread",
		Text:     "/sre check 502 spikes",
	})
	if mPfx.Mode != RouteModeDirect || mPfx.AgentName != "sre" || mPfx.Prefix != "/sre" {
		t.Fatalf("Layer 2 failed: expected /sre prefix route, got %+v", mPfx)
	}

	// Layer 3: @MentionAliases matches utterance on allowed channel, ignores wrong channel and quoted_text!
	mMention := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "hey @oncall please inspect order-api",
	})
	if mMention.AgentName != "sre" {
		t.Fatalf("Layer 3 failed: expected @oncall -> sre on feishu, got %+v", mMention)
	}
	mWrongChannel := r.RouteEvent(sdk.Event{
		Channel:  "telegram",
		ThreadID: "-1001",
		Text:     "hey @oncall please inspect order-api",
	})
	if mWrongChannel.AgentName != "assistant" {
		t.Fatalf("Layer 3 channel filter failed: expected fallback assistant on telegram, got %+v", mWrongChannel)
	}
	mQuotedMention := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "thanks for the update",
		Metadata: map[string]string{sdk.MetaKeyQuotedText: "ping @oncall we saw 502 earlier"},
	})
	if mQuotedMention.AgentName != "assistant" {
		t.Fatalf("quoted_text isolation failed: quoted @oncall/502 must NOT trigger sre, got %+v", mQuotedMention)
	}

	// Layer 4: Thread binding via cached DirectoryCache + ExclusiveThread enforcement!
	// First event populates directory cache for oc_rel_1 -> "Prod Release-Room" and matches keyword "canary".
	mExclAllow := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "please pause canary rollout",
	})
	if mExclAllow.AgentName != "release" || mExclAllow.BlockedExclusive {
		t.Fatalf("Layer 4 exclusive allow failed: expected release agent via cached thread name, got %+v", mExclAllow)
	}
	// Second event in oc_rel_1 has NO release keyword (even has global sre keyword "502"!) -> MUST block exclusively!
	mExclBlock := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "why is 502 happening in staging?",
	})
	if !mExclBlock.BlockedExclusive || mExclBlock.Mode != RouteModeIgnore {
		t.Fatalf("Layer 4 exclusive block failed: expected BlockedExclusive=true & Mode=ignore, got %+v", mExclBlock)
	}
	// Non-exclusive thread without keywords routes directly to bound agent.
	mThreadDirect := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_billing_thread",
		Text:     "invoice export question",
	})
	if mThreadDirect.AgentName != "billing" {
		t.Fatalf("Layer 4 direct thread binding failed: expected billing, got %+v", mThreadDirect)
	}

	// Layer 5: Keyword regex matches utterance, never matches quoted_text.
	mKw := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cid_ops",
		Text:     "pod entered CrashLoop after deploy",
	})
	if mKw.AgentName != "sre" {
		t.Fatalf("Layer 5 keyword match failed: expected sre, got %+v", mKw)
	}

	// L1 Declarative Pack route matcher propagation + LKG Reload safety!
	packDir := filepath.Join(t.TempDir(), "plugins", "db-pack")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packYAML := `api_version: v1
name: db-pack
version: 0.1.0
kind: pack
transport: declarative
agent_name: dba
mention_aliases: ["dba-helper"]
match_keywords: ["(?i)deadlock"]
`
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(packYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgWithPack := *cfg
	cfgWithPack.Workspace.PluginsDir = filepath.Dir(packDir)
	host, err := pluginhost.Load(&cfgWithPack, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}
	if err := r.Reload(&cfgWithPack, host); err != nil {
		t.Fatalf("Router.Reload with valid L1 pack failed: %v", err)
	}
	if mDBA := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "detected postgres deadlock"}); mDBA.AgentName != "dba" {
		t.Fatalf("expected L1 pack keyword route to dba, got %+v", mDBA)
	}

	// Bad regex in Reload MUST fail with ErrConfigInvalid and preserve Last-Known-Good routing table!
	badCfg := *cfg
	badCfg.Agents = map[string]config.AgentConfig{
		"assistant": {
			RoutePrefix:   "/ask",
			MatchKeywords: []string{"[unclosed-regex"},
		},
	}
	if err := badCfg.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected Config.Validate to reject invalid match_keywords regex, got %v", err)
	}
	reloadErr := r.Reload(&badCfg, host)
	if !errors.Is(reloadErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected Router.Reload to return ErrConfigInvalid on bad regex, got %v", reloadErr)
	}
	// Previous LKG table (including dba & sre) must still work!
	if mStillGood := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "detected postgres deadlock"}); mStillGood.AgentName != "dba" {
		t.Fatalf("expected LKG routing table retained after failed Reload, got %+v", mStillGood)
	}

	// Edge cases:
	// (a) Markdown quote-reply `> old line\n\n/sre check this` and `> old line\n\n/digest` must match Layers 1 & 2!
	if mQuoteCtrl := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "> previous status output\n\n/digest"}); mQuoteCtrl.Mode != RouteModeControl || mQuoteCtrl.Action != ActionDigest {
		t.Fatalf("expected quoted /digest to route to control digest, got %+v", mQuoteCtrl)
	}
	if mQuotePfx := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "> old message\n\n/sre inspect ingress"}); mQuotePfx.AgentName != "sre" || mQuotePfx.Prefix != "/sre" {
		t.Fatalf("expected quoted /sre command to route to sre via Layer 2, got %+v", mQuotePfx)
	}

	// (b) Adapter-stripped @mention aliases carried in MetaKeyMentionedNames route via Layer 3!
	if mStrippedAlias := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "please inspect order-api",
		Metadata: map[string]string{sdk.MetaKeyMentionedNames: "@XTwin @oncall"},
	}); mStrippedAlias.AgentName != "sre" || mStrippedAlias.MatchedLayer != MatchedLayerMentionAlias {
		t.Fatalf("expected MetaKeyMentionedNames @oncall to match sre in Layer 3, got %+v", mStrippedAlias)
	}

	// (c) Multiple ExclusiveThread specialists sharing the same thread must not prematurely block each other!
	sharedExclCfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: t.TempDir()},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"db_mig": {
				MatchThreads:    []string{"oc_shared_excl"},
				MatchKeywords:   []string{`(?i)\bmigration\b`},
				ExclusiveThread: true,
			},
			"release": {
				MatchThreads:    []string{"oc_shared_excl"},
				MatchKeywords:   []string{`(?i)\brollback\b`},
				ExclusiveThread: true,
			},
		},
	}
	rShared := NewRouter(sharedExclCfg)
	if mShared := rShared.RouteEvent(sdk.Event{Channel: "feishu", ThreadID: "oc_shared_excl", Text: "urgent rollback needed"}); mShared.AgentName != "release" || mShared.BlockedExclusive {
		t.Fatalf("expected second ExclusiveThread specialist 'release' to match before blocking, got %+v", mShared)
	}
	if mSharedBlock := rShared.RouteEvent(sdk.Event{Channel: "feishu", ThreadID: "oc_shared_excl", Text: "random lunch chat"}); !mSharedBlock.BlockedExclusive || mSharedBlock.Mode != RouteModeIgnore {
		t.Fatalf("expected non-matching message in shared ExclusiveThread to block, got %+v", mSharedBlock)
	}

	// (d) L1 DeclarativeProvider extending an EXISTING config.yaml agent: valid matchers must work,
	// and invalid regex on an existing agent in Reload must return ErrConfigInvalid while keeping LKG!
	extExistingDecl := staticDeclarativeProvider{
		agents: map[string]config.AgentConfig{
			"assistant": {
				MentionAliases: []string{"twin-helper"},
				MatchKeywords:  []string{`(?i)\brate_limit_exceeded\b`},
			},
		},
	}
	if err := r.Reload(cfg, extExistingDecl); err != nil {
		t.Fatalf("Reload with L1 pack extending existing agent failed: %v", err)
	}
	if mExt := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "hit rate_limit_exceeded on gateway"}); mExt.AgentName != "assistant" || mExt.MatchedLayer != "keyword" {
		t.Fatalf("expected L1 pack keyword matcher on existing agent 'assistant' to match Layer 5, got %+v", mExt)
	}
	badExistingDecl := staticDeclarativeProvider{
		agents: map[string]config.AgentConfig{
			"assistant": {
				MatchKeywords: []string{"[invalid-pack-regex"},
			},
		},
	}
	if err := r.Reload(cfg, badExistingDecl); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when L1 pack on existing agent has bad regex, got %v", err)
	}
	if mStillExt := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "hit rate_limit_exceeded on gateway"}); mStillExt.MatchedLayer != "keyword" {
		t.Fatalf("expected LKG preserved after bad L1 pack Reload, got %+v", mStillExt)
	}

	// (e) Concurrent Reload + RouteEvent race stress test.
	var raceWG sync.WaitGroup
	for g := 0; g < 12; g++ {
		raceWG.Add(1)
		go func(idx int) {
			defer raceWG.Done()
			for iter := 0; iter < 25; iter++ {
				if idx%3 == 0 {
					_ = r.Reload(cfg, extExistingDecl)
				} else if idx%3 == 1 {
					_ = r.Reload(cfg, badExistingDecl)
				} else {
					_ = r.RouteEvent(sdk.Event{
						Channel:  "feishu",
						ThreadID: "oc_race",
						Text:     "hey @oncall check 502",
						Metadata: map[string]string{"thread_name": "Race Room"},
					})
				}
			}
		}(g)
	}
	raceWG.Wait()
}

type staticDeclarativeProvider struct {
	agents map[string]config.AgentConfig
}

func (s staticDeclarativeProvider) DeclarativeAgents() map[string]config.AgentConfig {
	return s.agents
}

func (staticDeclarativeProvider) SystemPromptAddendum(string) string {
	return ""
}

func TestMatchThreadNameRegexAndGroupEnvResolution(t *testing.T) {
	cfg := &config.Config{
		Gate: config.GateConfig{Mode: config.GateAuto},
		Roles: config.RolesConfig{
			Default: "assistant",
		},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"sre": {
				RoutePrefix:      "/sre",
				MatchThreadNames: []string{"re:(?i)(worker|cache).*alert"},
				GroupEnvMap: map[string]string{
					"Staging Cache": "test/dev",
					"Prod Cache":    "prod",
				},
			},
		},
	}
	r := NewRouter(cfg)
	if err := r.Reload(cfg, nil); err != nil {
		t.Fatalf("expected valid re: thread pattern to compile, got %v", err)
	}

	ev := sdk.Event{
		ID:       "ev-re-thread-1",
		Channel:  "dingtalk",
		ActorID:  "u-1",
		ThreadID: "cid_re_1",
		Text:     "timeout on node-2",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Prod Cache Alert Room",
		},
	}
	res := r.RouteEvent(ev)
	if res.Mode != RouteModeDirect || res.AgentName != "sre" || res.MatchedLayer != "thread_binding" {
		t.Fatalf("expected thread_binding match via re: pattern, got %+v", res)
	}
	if res.ResolvedEnv != "prod" {
		t.Fatalf("expected ResolvedEnv='prod', got %q", res.ResolvedEnv)
	}
	if meta := res.DispatchMetadata(); meta[guard.MetaKeyResolvedEnv] != "prod" {
		t.Fatalf("expected DispatchMetadata resolved_env='prod', got %+v", meta)
	}

	// Invalid re: pattern must be rejected by strict Reload validation.
	badCfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"sre": {
				MatchThreadNames: []string{"re:(?i)[unclosed"},
			},
		},
	}
	if err := r.Reload(badCfg, nil); err == nil {
		t.Fatal("expected invalid re: match_thread_names pattern to return error")
	}
}

func TestParseWorkflowControlCommands(t *testing.T) {
	r := NewRouter(&config.Config{
		Roles:  config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
	})
	cases := []struct {
		text       string
		wantAction string
		wantArg    string
		wantBody   string
	}{
		{"/fix ISS-42 --repos api,web fix nil pointer", ActionFix, "ISS-42", "ISS-42 --repos api,web fix nil pointer"},
		{"/handoff T-001 coder please investigate", ActionHandoff, "T-001", "T-001 coder please investigate"},
		{"/deploy gateway staging main", ActionDeploy, "gateway", "gateway staging main"},
		{"/rollback gateway prod v1.2.3", ActionRollback, "gateway", "gateway prod v1.2.3"},
		{"/flow status", ActionFlow, "status", "status"},
		{"/flow worktree-gc", ActionFlow, "worktree-gc", "worktree-gc"},
	}
	for _, tc := range cases {
		res := r.Parse(tc.text)
		if res.Mode != RouteModeControl || res.Action != tc.wantAction || res.Arg != tc.wantArg || res.Body != tc.wantBody {
			t.Fatalf("Parse(%q) = %+v, want action=%q arg=%q body=%q", tc.text, res, tc.wantAction, tc.wantArg, tc.wantBody)
		}
	}
}

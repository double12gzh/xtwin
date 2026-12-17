package capabilities

import "strings"

// Canonical capability identifiers across XTwin's five architectural domains.
const (
	IDExecutorOpenAI  = "executor.openai"
	IDExecutorACP     = "executor.acp"
	IDExecutorPi      = "executor.pi"
	IDExecutorMultica = "executor.multica"
	IDExecutorOrca    = "executor.orca"
	IDExecutorCLI     = "executor.cli"

	IDChannelWeb      = "channel.web"
	IDChannelTelegram = "channel.telegram"
	IDChannelFeishu   = "channel.feishu"
	IDChannelDingTalk = "channel.dingtalk"

	IDKnowledgeLocalVault = "knowledge.local_vault"
	IDKnowledgeGitVault   = "knowledge.git_vault"
	IDKnowledgeEmbeddings = "knowledge.embeddings"

	IDIntegrationForge   = "integration.forge"
	IDIntegrationMCP     = "integration.mcp"
	IDIntegrationPlugins = "integration.plugins"

	IDGovernanceGate         = "governance.gate"
	IDGovernanceBudget       = "governance.budget"
	IDGovernanceSecurityScan = "governance.security_scan"
)

// Default environment variable names referenced by built-in capabilities.
const (
	envOpenAIAPIKey    = "OPENAI_API_KEY"     //nolint:gosec // G101: environment variable name, not a secret
	envTelegramToken   = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	envGitHubToken     = "GITHUB_TOKEN"       //nolint:gosec // G101: environment variable name, not a secret
	envGitCodeToken    = "GITCODE_TOKEN"      //nolint:gosec // G101: environment variable name, not a secret
	envGitLabToken     = "GITLAB_TOKEN"       //nolint:gosec // G101: environment variable name, not a secret
	defaultCLIMultica  = "multica"
	defaultCLIOrca     = "orca"
	defaultCLILark     = "lark-cli"
	defaultCLIDWS      = "dws"
	defaultCLIGit      = "git"
	executorTypeOpenAI = "openai"
	executorTypeACP    = "acp"
	executorTypePi     = "pi"
	executorTypeCLI    = "cli"
)

var catalogSpecs = []Spec{
	// Executors
	{
		ID:             IDExecutorOpenAI,
		Group:          GroupExecutors,
		Name:           "OpenAI-Compatible LLM",
		ValueSummary:   "Run AI conversations and multi-turn tool calls through OpenAI or any OpenAI-compatible gateway (including local Ollama).",
		RequiredEnv:    []string{envOpenAIAPIKey},
		InstallHint:    "Add OPENAI_API_KEY to your workspace .env (or configure executor.base_url for a local Ollama endpoint) and set executor.type: openai.",
		ConfigPathHint: "executor",
		HotReloadable:  false,
	},
	{
		ID:             IDExecutorACP,
		Group:          GroupExecutors,
		Name:           "Coding Agents (ACP)",
		ValueSummary:   "Delegate coding, debugging, and repository analysis tasks to local ACP-compatible coding agents such as Claude Code, Codex, or Gemini CLI.",
		AnyOfCLIs:      []string{"claude", "codex", "gemini"},
		InstallHint:    "Install an ACP-compatible coding CLI (claude, codex, or gemini), sign in, and enable executors.acp.enabled: true.",
		ConfigPathHint: "executors.acp",
		HotReloadable:  false,
	},
	{
		ID:             IDExecutorPi,
		Group:          GroupExecutors,
		Name:           "Pi / Oh-My-Pi Agent",
		ValueSummary:   "Execute multi-step coding and operational sessions via headless Pi or Oh-My-Pi (omp) with persistent session history.",
		AnyOfCLIs:      []string{"omp", "pi"},
		InstallHint:    "Install omp or pi on this host and enable executors.pi.enabled: true.",
		ConfigPathHint: "executors.pi",
		HotReloadable:  false,
	},
	{
		ID:             IDExecutorMultica,
		Group:          GroupExecutors,
		Name:           "Multica Orchestrator",
		ValueSummary:   "Dispatch issues and synchronize agent personas with a Multica workspace for coordinated multi-agent software delivery.",
		RequiredCLIs:   []string{defaultCLIMultica},
		InstallHint:    "Install the multica CLI, authenticate with your workspace, and enable executors.multica.enabled: true.",
		ConfigPathHint: "executors.multica",
		HotReloadable:  false,
	},
	{
		ID:             IDExecutorOrca,
		Group:          GroupExecutors,
		Name:           "Orca Worktree Agent",
		ValueSummary:   "Hand off repository tasks to isolated Orca Git worktrees and terminal sessions for parallel development.",
		RequiredCLIs:   []string{defaultCLIOrca},
		InstallHint:    "Install the orca CLI and enable executors.orca.enabled: true.",
		ConfigPathHint: "executors.orca",
		HotReloadable:  false,
	},
	{
		ID:             IDExecutorCLI,
		Group:          GroupExecutors,
		Name:           "Custom Command Executor",
		ValueSummary:   "Wire any local script or command-line program as a custom execution backend without writing Go code.",
		InstallHint:    "Set executor.type: cli and configure executor.command with the executable and arguments to run.",
		ConfigPathHint: "executor",
		HotReloadable:  false,
	},

	// Channels
	{
		ID:             IDChannelWeb,
		Group:          GroupChannels,
		Name:           "Embedded Web Console",
		ValueSummary:   "Review approvals, inspect tasks, chat with agents, and manage workspace settings from a built-in browser dashboard.",
		InstallHint:    "Enable web.enabled: true in config.local.yaml or start the console with 'xtwin serve --web --open'.",
		ConfigPathHint: "web",
		HotReloadable:  false,
	},
	{
		ID:             IDChannelTelegram,
		Group:          GroupChannels,
		Name:           "Telegram Bot",
		ValueSummary:   "Chat with your AI twin and approve or reject sensitive actions directly from Telegram on mobile or desktop.",
		RequiredEnv:    []string{envTelegramToken},
		InstallHint:    "Create a bot with @BotFather, store TELEGRAM_BOT_TOKEN in .env, and enable channels.telegram.enabled: true.",
		ConfigPathHint: "channels.telegram",
		HotReloadable:  false,
	},
	{
		ID:             IDChannelFeishu,
		Group:          GroupChannels,
		Name:           "Feishu / Lark",
		ValueSummary:   "Receive group mentions, send interactive approval cards, and synchronize Bitable tasks in Feishu / Lark.",
		RequiredCLIs:   []string{defaultCLILark},
		InstallHint:    "Install lark-cli, run 'lark-cli auth login --recommend', and enable channels.feishu.enabled: true.",
		ConfigPathHint: "channels.feishu",
		HotReloadable:  false,
	},
	{
		ID:             IDChannelDingTalk,
		Group:          GroupChannels,
		Name:           "DingTalk",
		ValueSummary:   "Connect DingTalk group chats and direct messages with interactive AI approval cards and real-time event streaming.",
		RequiredCLIs:   []string{defaultCLIDWS},
		InstallHint:    "Install the dws CLI, run 'dws auth login', and enable channels.dingtalk.enabled: true.",
		ConfigPathHint: "channels.dingtalk",
		HotReloadable:  false,
	},

	// Knowledge
	{
		ID:             IDKnowledgeLocalVault,
		Group:          GroupKnowledge,
		Name:           "Local Markdown / Obsidian Vault",
		ValueSummary:   "Index local Markdown or Obsidian notes so your twin automatically recalls project decisions, runbooks, and context.",
		InstallHint:    "Enable knowledge.enabled: true and configure a mode: local vault under knowledge.vaults.",
		ConfigPathHint: "knowledge.vaults",
		HotReloadable:  true,
	},
	{
		ID:             IDKnowledgeGitVault,
		Group:          GroupKnowledge,
		Name:           "Git-Backed Team Knowledge Vault",
		ValueSummary:   "Synchronize shared team documentation from a Git repository with draft review branches and automated curation.",
		RequiredCLIs:   []string{defaultCLIGit},
		InstallHint:    "Ensure git is installed, enable knowledge.enabled: true, and add a mode: git vault under knowledge.vaults.",
		ConfigPathHint: "knowledge.vaults",
		HotReloadable:  true,
	},
	{
		ID:             IDKnowledgeEmbeddings,
		Group:          GroupKnowledge,
		Name:           "Semantic Vector Embeddings",
		ValueSummary:   "Enhance knowledge search with dense vector embeddings (OpenAI or local Ollama) for meaning-based recall beyond exact keywords.",
		RequiredEnv:    []string{envOpenAIAPIKey},
		InstallHint:    "Set OPENAI_API_KEY in .env (or point knowledge.embedding.base_url at local Ollama) and enable knowledge.embedding.enabled: true.",
		ConfigPathHint: "knowledge.embedding",
		HotReloadable:  true,
	},

	// Integrations
	{
		ID:             IDIntegrationForge,
		Group:          GroupIntegrations,
		Name:           "Git Forge (GitHub / GitCode / GitLab)",
		ValueSummary:   "Review pull requests, inspect diffs, track issues, and enforce branch protections on GitHub, GitCode, or GitLab.",
		AnyOfEnv:       []string{envGitHubToken, envGitCodeToken, envGitLabToken},
		InstallHint:    "Set GITHUB_TOKEN, GITCODE_TOKEN, or GITLAB_TOKEN in .env and declare repositories under repos in config.yaml.",
		ConfigPathHint: "repos",
		HotReloadable:  true,
	},
	{
		ID:             IDIntegrationMCP,
		Group:          GroupIntegrations,
		Name:           "MCP Tool Servers",
		ValueSummary:   "Attach external Model Context Protocol (MCP) tool servers over stdio or HTTP so agents can query databases, docs, and APIs.",
		InstallHint:    "Declare one or more stdio or http server entries under mcp_servers in config.yaml.",
		ConfigPathHint: "mcp_servers",
		HotReloadable:  false,
	},
	{
		ID:             IDIntegrationPlugins,
		Group:          GroupIntegrations,
		Name:           "L1 / L2 Extension Plugins",
		ValueSummary:   "Extend your twin with declarative L1 persona/skill packs or out-of-process L2 webhook and JSON-RPC plugins.",
		InstallHint:    "Add a plugin pack under plugins/ or register plugin manifests under plugins in config.yaml.",
		ConfigPathHint: "plugins",
		HotReloadable:  true,
	},

	// Governance
	{
		ID:             IDGovernanceGate,
		Group:          GroupGovernance,
		Name:           "Human-in-the-Loop Approval Gate",
		ValueSummary:   "Guard sensitive actions with deterministic approval policies (AUTO, AUTO_LOW_RISK, or ALL_MANUAL) and instant pause controls.",
		InstallHint:    "Configure gate.mode (AUTO, AUTO_LOW_RISK, or ALL_MANUAL) under gate in config.yaml.",
		ConfigPathHint: "gate",
		HotReloadable:  true,
	},
	{
		ID:             IDGovernanceBudget,
		Group:          GroupGovernance,
		Name:           "Token Cost Budget & Circuit Breaker",
		ValueSummary:   "Monitor monthly LLM spending with cache-aware pricing, warning thresholds, and optional hard-stop cost protection.",
		InstallHint:    "Set budget.monthly_limit_usd (and optional hard_stop: true) under budget in config.yaml.",
		ConfigPathHint: "budget",
		HotReloadable:  true,
	},
	{
		ID:             IDGovernanceSecurityScan,
		Group:          GroupGovernance,
		Name:           "Plugin & Skill Security Audit",
		ValueSummary:   "Verify plugins and skills with clean-room static security scans and lockfile enforcement before they load.",
		InstallHint:    "Run 'xtwin security scan' and enable security.enforce_on_load: true in config.yaml.",
		ConfigPathHint: "security",
		HotReloadable:  true,
	},
}

// Catalog returns a deep copy of all capability specifications in canonical display order.
func Catalog() []Spec {
	out := make([]Spec, len(catalogSpecs))
	for i, s := range catalogSpecs {
		out[i] = s.Clone()
	}
	return out
}

// CatalogByGroup returns deep copies of all capability specifications in group.
func CatalogByGroup(group Group) []Spec {
	var out []Spec
	for _, s := range catalogSpecs {
		if s.Group == group {
			out = append(out, s.Clone())
		}
	}
	return out
}

// Find looks up a capability specification by ID (trimmed, case-insensitive).
func Find(id string) (Spec, bool) {
	needle := strings.ToLower(strings.TrimSpace(id))
	if needle == "" {
		return Spec{}, false
	}
	for _, s := range catalogSpecs {
		if strings.EqualFold(s.ID, needle) {
			return s.Clone(), true
		}
	}
	return Spec{}, false
}

export const VALID_TABS = new Set([
  "inbox", "approvals", "chat", "tasks", "capabilities", "knowledge", "route",
  "usage", "reliability", "why", "doctor", "security", "audit",
]);

export const DEFAULT_PAGE_SIZE = 10;
export const PAGE_SIZE_OPTIONS = [10, 25, 40];

export const runtime = {
  activeTab: "inbox",
  currentPaused: false,
  defaultPluginsDir: "",
  realtimeEnabled: false,
  latestOverview: null,
  latestBudgetText: "$0.00",
  activeKPIDetail: "",
  reconcilingEffectId: "",
  confirmCallback: null,
  isRefreshing: false,
};

export const state = {
  inbox: { items: [], counts: {}, truncated: false, selectedId: "", category: "", query: "", page: 1, pageSize: DEFAULT_PAGE_SIZE, bulkSelected: new Set() },
  approvals: { items: [], rules: [], truncated: false, selectedId: "", query: "", page: 1, pageSize: DEFAULT_PAGE_SIZE, bulkSelected: new Set() },
  tasks: { items: [], truncated: false, query: "", page: 1, pageSize: DEFAULT_PAGE_SIZE },
  scheduled: { items: [], truncated: false, page: 1, pageSize: DEFAULT_PAGE_SIZE },
  effects: { items: [], truncated: false, query: "", page: 1, pageSize: DEFAULT_PAGE_SIZE },
  deferred: { items: [], truncated: false, page: 1, pageSize: DEFAULT_PAGE_SIZE },
  kbNotes: { items: [], total: 0, page: 1, pageSize: DEFAULT_PAGE_SIZE, enabled: true },
  kbDrafts: { items: [], truncated: false, page: 1, pageSize: DEFAULT_PAGE_SIZE },
  audit: { items: [], total: 0, page: 1, pageSize: DEFAULT_PAGE_SIZE },
  doctor: null,
  jobs: [],
  capabilities: {
    report: null,
    stateFilter: "all",
    query: "",
    selectedId: "",
    reloadRequired: false,
    restartRequired: false,
    reloadSupported: false,
    lastAppliedFiles: [],
    onboardingChecked: false,
  },
};

// Preserved user edits across SSE background refreshes.
export const draftEdits = new Map();
export const draftEditMode = new Set();

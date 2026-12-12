package kernel

import (
	"sync"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/pluginhost"
)

// knowledgeDeps groups the optional knowledge retrieval and governance adapters:
// pre-dispatch context injection, /remember draft capture, and kb_promote/kb_graduate
// execution. One RWMutex covers all fields; each setter/getter is O(1) and rare.
type knowledgeDeps struct {
	mu        sync.RWMutex
	retriever KnowledgeRetriever
	promoter  KBPromoter
	proposer  KBDraftProposer
	graduator KBGraduator
}

// actionDeps groups operator-interaction helpers: act-confirm URL minting.
type actionDeps struct {
	mu     sync.RWMutex
	minter ActionConfirmURLMinter
}

// toolDeps groups the built-in ToolProviders injected into executor contexts.
type toolDeps struct {
	resource  *tools.ResourceToolProvider
	tasks     *intake.TaskHandbackToolProvider
	handoffs  *execrt.TaskHandoffToolProvider
	skillRefs *pluginhost.SkillReferenceToolProvider
}

// metricsState groups the bounded in-memory runtime counters.
type metricsState struct {
	mu               sync.Mutex
	eventCounts      map[EventMetricKey]int64
	distinctChannels map[string]struct{}
	admissionDrops   map[string]int64
	observeShadow    int64
}

// contextOnlyNotesState stores bounded recent background snippets from context_only threads keyed by task_id.
type contextOnlyNotesState struct {
	mu    sync.Mutex
	notes map[string][]string
}

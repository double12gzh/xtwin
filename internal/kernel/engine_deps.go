package kernel

import (
	"sync"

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

// actionDeps groups operator-interaction helpers: act-confirm URL minting and the
// interactive /menu intent registry.
type actionDeps struct {
	mu     sync.RWMutex
	minter ActionConfirmURLMinter
	menu   *MenuIntentRegistry
}

// toolDeps groups the built-in ToolProviders injected into executor contexts.
type toolDeps struct {
	resource  *ResourceToolProvider
	tasks     *TaskHandbackToolProvider
	handoffs  *TaskHandoffToolProvider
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

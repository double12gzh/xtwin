package node

import (
	"strings"
	"testing"
)

func newBufferTestTask(maxBytes int) *hostedTask {
	return &hostedTask{
		notify:         make(chan struct{}),
		status:         TaskStateRunning,
		maxBufferBytes: maxBytes,
		earliestSeq:    1,
	}
}

func TestHostedTaskSingleOversizedWriteReportsTruncation(t *testing.T) {
	ht := newBufferTestTask(128)
	ht.appendOutput("stdout", strings.Repeat("x", 1000))

	ht.mu.Lock()
	att, _ := ht.collectAttachLocked(0, 64)
	ht.mu.Unlock()

	if att.DroppedBytes != 872 || att.BufferedBytes != 128 || att.TotalBytes != 1000 {
		t.Fatalf("unexpected buffer accounting: dropped=%d buffered=%d total=%d", att.DroppedBytes, att.BufferedBytes, att.TotalBytes)
	}
	if !att.Truncated {
		t.Fatalf("expected truncated=true when the earliest retained chunk lost leading bytes")
	}
}

func TestHostedTaskTruncationClearsAfterHeadChunkEvicted(t *testing.T) {
	ht := newBufferTestTask(128)
	ht.appendOutput("stdout", strings.Repeat("a", 1000)) // seq 1, head trimmed
	ht.appendOutput("stdout", strings.Repeat("b", 100))  // evicts seq 1; seq 2 intact

	ht.mu.Lock()
	defer ht.mu.Unlock()

	// A reader that already consumed seq 1 sees no truncation for the intact seq 2.
	if att, _ := ht.collectAttachLocked(1, 64); att.Truncated {
		t.Fatalf("expected truncated=false for reader caught up to seq 1 when seq 2 is intact")
	}
	// A reader starting from scratch still observes truncation.
	if att, _ := ht.collectAttachLocked(0, 64); !att.Truncated {
		t.Fatalf("expected truncated=true for reader starting before evicted seq 1")
	}
}

func TestHostedTaskIntactBufferNotTruncated(t *testing.T) {
	ht := newBufferTestTask(128)
	ht.appendOutput("stdout", strings.Repeat("z", 64))

	ht.mu.Lock()
	defer ht.mu.Unlock()
	if att, _ := ht.collectAttachLocked(0, 64); att.Truncated || att.DroppedBytes != 0 {
		t.Fatalf("expected no truncation for in-bounds output, got truncated=%v dropped=%d", att.Truncated, att.DroppedBytes)
	}
}

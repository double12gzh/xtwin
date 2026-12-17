package render

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultProgressDelay    = 150 * time.Millisecond
	defaultProgressInterval = 80 * time.Millisecond
	defaultProgressMaxWidth = 96
	clearLineANSI           = "\r\x1b[2K"
	progressEllipsis        = "…"
)

var progressSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// ShouldShowProgress reports whether live stderr progress output should be enabled.
func ShouldShowProgress(resolvedFormat string, stderrIsTTY bool) bool {
	if resolvedFormat != FormatPretty || !stderrIsTTY {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb")
}

// ProgressOptions configures a single-line stderr TTY progress indicator.
type ProgressOptions struct {
	Writer   io.Writer
	Enabled  bool
	Color    bool
	Delay    time.Duration
	Interval time.Duration
	MaxWidth int
}

// Progress renders a transient single-line spinner and stage status to stderr.
type Progress struct {
	mu       sync.Mutex
	writer   io.Writer
	enabled  bool
	style    styler
	delay    time.Duration
	interval time.Duration
	maxWidth int

	title     string
	stage     string
	done      int
	total     int
	drawn     bool
	started   bool
	stopped   bool
	startedAt time.Time
	frameIdx  int

	stopCh   chan struct{}
	doneCh   chan struct{}
	notifyCh chan struct{}
}

// NewProgress constructs a Progress indicator with the given title and options.
func NewProgress(title string, opts ProgressOptions) *Progress {
	delay := opts.Delay
	if delay == 0 {
		delay = defaultProgressDelay
	} else if delay < 0 {
		delay = 0
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = defaultProgressInterval
	}
	maxWidth := opts.MaxWidth
	if maxWidth <= 0 {
		maxWidth = defaultProgressMaxWidth
	}
	return &Progress{
		writer:   opts.Writer,
		enabled:  opts.Enabled && opts.Writer != nil,
		style:    styler{color: opts.Color},
		delay:    delay,
		interval: interval,
		maxWidth: maxWidth,
		title:    strings.TrimSpace(title),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		notifyCh: make(chan struct{}, 1),
	}
}

// Start begins rendering periodic progress frames if enabled. Calling Start more than once is a no-op.
func (p *Progress) Start() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.enabled || p.started || p.stopped {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.startedAt = time.Now()
	p.mu.Unlock()

	go p.loop()
}

// Update records step counts and the active stage label, triggering an immediate redraw when active.
func (p *Progress) Update(done, total int, stage string) {
	if p == nil {
		return
	}
	cleanStage := strings.Join(strings.Fields(strings.TrimSpace(stage)), " ")
	p.mu.Lock()
	if !p.enabled || p.stopped {
		p.mu.Unlock()
		return
	}
	p.done = done
	p.total = total
	p.stage = cleanStage
	started := p.started
	p.mu.Unlock()

	if started {
		select {
		case p.notifyCh <- struct{}{}:
		default:
		}
	}
}

// SetStage updates the active stage label without changing step counters.
func (p *Progress) SetStage(stage string) {
	if p == nil {
		return
	}
	cleanStage := strings.Join(strings.Fields(strings.TrimSpace(stage)), " ")
	p.mu.Lock()
	if !p.enabled || p.stopped {
		p.mu.Unlock()
		return
	}
	p.stage = cleanStage
	started := p.started
	p.mu.Unlock()

	if started {
		select {
		case p.notifyCh <- struct{}{}:
		default:
		}
	}
}

// Stop halts background rendering and clears any previously drawn progress line.
// Calling Stop multiple times is safe and idempotent.
func (p *Progress) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.stopped = true
	wasStarted := p.started
	close(p.stopCh)
	p.mu.Unlock()

	if wasStarted {
		<-p.doneCh
	}

	p.mu.Lock()
	if p.drawn && p.writer != nil {
		_, _ = io.WriteString(p.writer, clearLineANSI)
		p.drawn = false
	}
	p.mu.Unlock()
}

func (p *Progress) loop() {
	defer close(p.doneCh)

	if p.delay > 0 {
		timer := time.NewTimer(p.delay)
		select {
		case <-p.stopCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
	}

	p.drawFrame(true)

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.drawFrame(true)
		case <-p.notifyCh:
			p.drawFrame(false)
		}
	}
}

func (p *Progress) drawFrame(advanceSpinner bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.enabled || p.stopped || p.writer == nil {
		return
	}
	if advanceSpinner {
		p.frameIdx = (p.frameIdx + 1) % len(progressSpinnerFrames)
	}
	line := p.formatLineLocked()
	if _, err := io.WriteString(p.writer, clearLineANSI+line); err == nil {
		p.drawn = true
	}
}

func (p *Progress) formatLineLocked() string {
	spinner := progressSpinnerFrames[p.frameIdx%len(progressSpinnerFrames)]
	title := p.title
	if title == "" {
		title = "Working"
	}

	countTag := ""
	if p.total > 0 {
		done := p.done
		if done < 0 {
			done = 0
		}
		if done > p.total {
			done = p.total
		}
		countTag = fmt.Sprintf("[%d/%d]", done, p.total)
	}

	elapsed := time.Since(p.startedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	elapsedTag := fmt.Sprintf("(%.1fs)", elapsed.Seconds())

	// Compute visible width budget so the stage suffix never wraps in the terminal.
	fixedWidth := displayWidth(spinner) + 1 + displayWidth(title) + 1 + displayWidth(elapsedTag)
	if countTag != "" {
		fixedWidth += 1 + displayWidth(countTag)
	}

	stage := p.stage
	stagePrefix := ""
	if stage != "" {
		const sep = " · "
		avail := p.maxWidth - fixedWidth - displayWidth(sep) - 1 // reserve 1 cell for trailing ellipsis
		if avail >= 4 {
			stage = truncateWidth(stage, avail)
			if !strings.HasSuffix(stage, progressEllipsis) {
				stage += progressEllipsis
			}
			stagePrefix = sep
		} else {
			stage = ""
		}
	} else if fixedWidth+1 <= p.maxWidth {
		title += progressEllipsis
	}

	var b strings.Builder
	b.WriteString(p.style.yellow(spinner))
	b.WriteByte(' ')
	b.WriteString(p.style.bold(title))
	if countTag != "" {
		b.WriteByte(' ')
		b.WriteString(p.style.dim(countTag))
	}
	if stage != "" {
		b.WriteString(stagePrefix)
		b.WriteString(stage)
	}
	b.WriteByte(' ')
	b.WriteString(p.style.dim(elapsedTag))
	return b.String()
}

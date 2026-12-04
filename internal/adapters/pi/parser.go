package pi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

// parsedStream aggregates the authoritative outcome of a Pi / OMP JSONL event stream.
type parsedStream struct {
	SessionID      string
	Model          string
	Output         string
	DeltaOutput    strings.Builder
	Usage          sdk.UsageMetrics
	HasUsage       bool
	ToolsUsed      []string
	ToolCount      int
	Settled        bool
	Aborted        bool
	ErrorMessage   string
	EventsParsed   int
	MalformedLines int
}

type jsonEvent struct {
	Type     string          `json:"type"`
	ID       string          `json:"id,omitempty"`
	ToolName string          `json:"toolName,omitempty"`
	IsError  bool            `json:"isError,omitempty"`
	Aborted  bool            `json:"aborted,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	Message  *jsonMessage    `json:"message,omitempty"`
	Messages []jsonMessage   `json:"messages,omitempty"`
	Usage    *jsonUsage      `json:"usage,omitempty"`
	Assist   *jsonAssistPart `json:"assistantMessageEvent,omitempty"`
}

type jsonAssistPart struct {
	Type    string `json:"type"`
	Delta   string `json:"delta,omitempty"`
	Content string `json:"content,omitempty"`
	Error   string `json:"error,omitempty"`
}

type jsonMessage struct {
	Role         string          `json:"role"`
	Model        string          `json:"model,omitempty"`
	StopReason   string          `json:"stopReason,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
	Content      json.RawMessage `json:"content,omitempty"`
	Usage        *jsonUsage      `json:"usage,omitempty"`
}

type jsonContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type jsonUsage struct {
	Input       int            `json:"input"`
	Output      int            `json:"output"`
	CacheRead   int            `json:"cacheRead"`
	CacheWrite  int            `json:"cacheWrite"`
	TotalTokens int            `json:"totalTokens"`
	Cost        *jsonUsageCost `json:"cost,omitempty"`
}

type jsonUsageCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

// parseJSONLStream consumes a strict LF-delimited JSONL stream from Pi or OMP.
// It uses bufio.Reader.ReadBytes('\n') rather than bufio.Scanner so arbitrarily
// large tool payloads never hit a 64KB token limit and Unicode separators
// (U+2028 / U+2029) inside JSON strings are never treated as record boundaries.
func parseJSONLStream(r io.Reader, onProgress func(string)) (parsedStream, error) {
	var res parsedStream
	br := bufio.NewReaderSize(r, 64*1024)
	throttle := newProgressThrottle(2*time.Second, onProgress)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r\n"))
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var ev jsonEvent
				if jErr := json.Unmarshal(trimmed, &ev); jErr == nil {
					res.EventsParsed++
					res.applyEvent(ev, throttle)
				} else {
					res.MalformedLines++
				}
			} else if len(trimmed) > 0 {
				res.MalformedLines++
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return res, err
		}
	}

	if strings.TrimSpace(res.Output) == "" && res.DeltaOutput.Len() > 0 {
		res.Output = strings.TrimSpace(res.DeltaOutput.String())
	}
	return res, nil
}

func (p *parsedStream) applyEvent(ev jsonEvent, throttle *progressThrottle) {
	switch ev.Type {
	case "session":
		if strings.TrimSpace(ev.ID) != "" {
			p.SessionID = strings.TrimSpace(ev.ID)
		}

	case "tool_execution_start":
		if name := strings.TrimSpace(ev.ToolName); name != "" {
			p.ToolCount++
			p.ToolsUsed = append(p.ToolsUsed, name)
			throttle.Emit(fmt.Sprintf("Running tool: %s", name))
		}

	case "tool_execution_end":
		if ev.IsError && strings.TrimSpace(ev.ToolName) != "" {
			throttle.Emit(fmt.Sprintf("Tool %s reported an error; continuing...", strings.TrimSpace(ev.ToolName)))
		}

	case "compaction_start":
		throttle.Emit("Compacting conversation context...")

	case "auto_retry_start":
		throttle.Emit("Retrying after transient provider error...")

	case "message_update":
		if ev.Assist != nil {
			switch ev.Assist.Type {
			case "text_delta":
				p.DeltaOutput.WriteString(ev.Assist.Delta)
			case "error":
				if strings.TrimSpace(ev.Assist.Error) != "" {
					p.ErrorMessage = strings.TrimSpace(ev.Assist.Error)
				}
			}
		}

	case "message_end":
		if ev.Message != nil && strings.EqualFold(ev.Message.Role, "assistant") {
			p.applyAssistantMessage(*ev.Message)
		}

	case "agent_end":
		if strings.TrimSpace(p.Output) == "" {
			for i := len(ev.Messages) - 1; i >= 0; i-- {
				if strings.EqualFold(ev.Messages[i].Role, "assistant") {
					if txt := extractMessageText(ev.Messages[i].Content); txt != "" {
						p.Output = txt
						break
					}
				}
			}
		}

	case "agent_settled":
		p.Settled = true
		if ev.Aborted {
			p.Aborted = true
		}
	}
}

func (p *parsedStream) applyAssistantMessage(msg jsonMessage) {
	if m := strings.TrimSpace(msg.Model); m != "" {
		p.Model = m
	}
	if txt := extractMessageText(msg.Content); txt != "" {
		p.Output = txt
	}
	if strings.EqualFold(msg.StopReason, "error") || strings.EqualFold(msg.StopReason, "aborted") {
		if em := strings.TrimSpace(msg.ErrorMessage); em != "" {
			p.ErrorMessage = em
		}
	}
	if msg.Usage != nil {
		p.addUsage(*msg.Usage)
	}
}

func (p *parsedStream) addUsage(u jsonUsage) {
	if u.Input == 0 && u.Output == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.TotalTokens == 0 && (u.Cost == nil || u.Cost.Total == 0) {
		return
	}
	p.HasUsage = true
	// XTwin's BudgetConfig.CalculateCost subtracts CacheReadTokens and CacheCreationTokens
	// from PromptTokens, whereas Pi/OMP reports `input` as non-cached prompt tokens.
	p.Usage.PromptTokens += u.Input + u.CacheRead + u.CacheWrite
	p.Usage.CompletionTokens += u.Output
	p.Usage.CacheReadTokens += u.CacheRead
	p.Usage.CacheCreationTokens += u.CacheWrite
	tot := u.TotalTokens
	if tot == 0 {
		tot = u.Input + u.Output + u.CacheRead + u.CacheWrite
	}
	p.Usage.TotalTokens += tot
	if u.Cost != nil && u.Cost.Total > 0 {
		p.Usage.CostUSD += u.Cost.Total
	}
}

func extractMessageText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if trimmed[0] == '[' {
		var blocks []jsonContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					parts = append(parts, strings.TrimSpace(b.Text))
				}
			}
			return strings.TrimSpace(strings.Join(parts, "\n"))
		}
	}
	return ""
}

type progressThrottle struct {
	interval time.Duration
	lastEmit time.Time
	fn       func(string)
}

func newProgressThrottle(interval time.Duration, fn func(string)) *progressThrottle {
	return &progressThrottle{interval: interval, fn: fn}
}

func (t *progressThrottle) Emit(msg string) {
	if t == nil || t.fn == nil || strings.TrimSpace(msg) == "" {
		return
	}
	now := time.Now()
	if !t.lastEmit.IsZero() && now.Sub(t.lastEmit) < t.interval {
		return
	}
	t.lastEmit = now
	t.fn(msg)
}

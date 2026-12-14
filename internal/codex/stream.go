package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/claude"
)

const (
	// maxToolResultBytes caps each tool result, as for Claude Code.
	maxToolResultBytes = 16 << 10
	// maxEventBytes caps the output whose events are kept in a Turn; later
	// events still reach onEvent.
	maxEventBytes = 16 << 20
)

// Tool names Codex's activity is shown with. Commands, web searches and
// plans use the names Claude Code's equivalents have, so the web UI shows
// them the same way; MCP tools are named mcp__<server>__<tool>, as Claude
// Code names them.
const (
	ToolCommand    = "Bash"
	ToolFileChange = "FileChange"
	ToolWebSearch  = "WebSearch"
	ToolPlan       = "TodoWrite"
)

// streamEvent is one line of `codex exec --json` output.
type streamEvent struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Item     json.RawMessage `json:"item"`
	Message  string          `json:"message"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// item is a thread item: the subset of its fields Mosso reads.
type item struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	// agent_message, reasoning
	Text string `json:"text"`
	// command_execution
	Command          string `json:"command"`
	AggregatedOutput string `json:"aggregated_output"`
	ExitCode         *int   `json:"exit_code"`
	Status           string `json:"status"`
	// file_change
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
	// mcp_tool_call
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    *struct {
		Content           json.RawMessage `json:"content"`
		StructuredContent json.RawMessage `json:"structured_content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	// web_search
	Query string `json:"query"`
	// todo_list
	Items []struct {
		Text      string `json:"text"`
		Completed bool   `json:"completed"`
	} `json:"items"`
	// error
	Message string `json:"message"`
}

// StreamParser builds a claude.Turn from `codex exec --json` output one
// line at a time, emitting Codex's activity as claude.Events: its messages
// as text, and its commands, file changes, MCP tool calls, web searches and
// plan updates as tool_use and tool_result pairs.
type StreamParser struct {
	turn      claude.Turn
	done      bool   // turn.completed or turn.failed was seen
	active    bool   // Codex did something: a message, a command, a tool call...
	lastError string // the latest error event, for a run that ends without a turn
	// started are the items whose tool_use was emitted; plans are the plan
	// last shown for each todo_list item.
	started map[string]bool
	plans   map[string]string
	planN   int
	bytes   int
	// onSession and onEvent are called as for claude.StreamParser.
	onSession func(string)
	onEvent   func(claude.Event)
}

// NewStreamParser returns a parser. onSession, if set, is called once with
// the thread ID (the session that follow-ups resume) as soon as it is
// known; onEvent, if set, with each event.
func NewStreamParser(onSession func(string), onEvent func(claude.Event)) *StreamParser {
	return &StreamParser{
		turn:      claude.Turn{Events: []claude.Event{}},
		started:   map[string]bool{},
		plans:     map[string]string{},
		onSession: onSession, onEvent: onEvent,
	}
}

// ParseStream parses a whole output, for tests and tools.
func ParseStream(out string) (*claude.Turn, error) {
	p := NewStreamParser(nil, nil)
	for _, line := range strings.Split(out, "\n") {
		p.Line(line)
	}
	return p.Finish()
}

// Line parses one line of output. Lines that are not JSON (Codex may print
// warnings) and event types Mosso does not use are skipped.
func (p *StreamParser) Line(line string) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return
	}
	var e streamEvent
	if json.Unmarshal([]byte(line), &e) != nil {
		return
	}
	switch e.Type {
	case "thread.started":
		if e.ThreadID != "" && p.turn.SessionID == "" {
			p.turn.SessionID = e.ThreadID
			if p.onSession != nil {
				p.onSession(e.ThreadID)
			}
		}
	case "item.started", "item.updated", "item.completed":
		var it item
		if json.Unmarshal(e.Item, &it) != nil || it.ID == "" {
			return
		}
		p.item(strings.TrimPrefix(e.Type, "item."), it, len(line))
	case "turn.completed":
		p.done = true
	case "turn.failed":
		p.done = true
		p.turn.IsError, p.turn.Subtype = true, "error"
		p.turn.Result = "Codex reported an error"
		if e.Error != nil && e.Error.Message != "" {
			p.turn.Result = e.Error.Message
		}
	case "error":
		// Also sent for problems Codex recovers from, such as a retried
		// stream; only fatal if no turn end follows.
		if e.Message != "" {
			p.lastError = e.Message
		}
	}
}

// Finish returns the Turn. It fails if Codex did not end the turn.
func (p *StreamParser) Finish() (*claude.Turn, error) {
	if !p.done {
		if p.lastError != "" {
			return nil, fmt.Errorf("codex: %s", p.lastError)
		}
		return nil, errors.New("codex produced no result")
	}
	if !p.turn.IsError {
		p.turn.Subtype = "success"
	}
	return &p.turn, nil
}

func (p *StreamParser) emit(size int, events ...claude.Event) {
	keep := p.bytes+size <= maxEventBytes
	if keep {
		p.bytes += size
	}
	for _, e := range events {
		if keep {
			p.turn.Events = append(p.turn.Events, e)
		}
		if p.onEvent != nil {
			p.onEvent(e)
		}
	}
}

// toolUse emits an item's tool_use once.
func (p *StreamParser) toolUse(size int, id, name string, input any) {
	if p.started[id] {
		return
	}
	p.started[id] = true
	b, _ := json.Marshal(input)
	p.emit(size, claude.Event{Type: "tool_use", ToolUseID: id, Name: name, Input: b})
}

func (p *StreamParser) toolResult(size int, id, content string, isError bool) {
	p.emit(size, claude.Event{Type: "tool_result", ToolUseID: id, Content: truncate(content, maxToolResultBytes), IsError: isError})
}

// Active reports whether Codex did anything in the turn so far: answered,
// ran a command, changed a file, called a tool, searched or planned.
// Reasoning and error notices do not count. A turn that failed before it
// was active can be run again without repeating any of its work.
func (p *StreamParser) Active() bool { return p.active }

func (p *StreamParser) item(phase string, it item, size int) {
	completed := phase == "completed"
	if it.Type != "reasoning" && it.Type != "error" {
		p.active = true
	}
	switch it.Type {
	case "agent_message":
		if completed && it.Text != "" {
			p.turn.Result = it.Text
			p.emit(size, claude.Event{Type: "text", Text: it.Text})
		}
	case "command_execution":
		p.toolUse(size, it.ID, ToolCommand, map[string]string{"command": it.Command})
		if completed {
			out, failed := it.AggregatedOutput, it.Status == "failed" || it.Status == "declined"
			if it.ExitCode != nil && *it.ExitCode != 0 {
				failed = true
				if strings.TrimSpace(out) == "" {
					out = fmt.Sprintf("exit code %d", *it.ExitCode)
				}
			}
			p.toolResult(size, it.ID, out, failed)
		}
	case "file_change":
		type change struct {
			Path string `json:"path"`
			Kind string `json:"kind"`
		}
		changes := make([]change, 0, len(it.Changes))
		var lines []string
		for _, c := range it.Changes {
			changes = append(changes, change{c.Path, c.Kind})
			lines = append(lines, c.Kind+" "+c.Path)
		}
		p.toolUse(size, it.ID, ToolFileChange, map[string]any{"changes": changes})
		if completed {
			p.toolResult(size, it.ID, strings.Join(lines, "\n"), it.Status == "failed")
		}
	case "mcp_tool_call":
		args := it.Arguments
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage("{}")
		}
		p.toolUse(size, it.ID, "mcp__"+it.Server+"__"+it.Tool, args)
		if completed {
			switch {
			case it.Error != nil && it.Error.Message != "":
				p.toolResult(size, it.ID, it.Error.Message, true)
			case it.Result != nil:
				p.toolResult(size, it.ID, mcpContent(it.Result.Content, it.Result.StructuredContent), it.Status == "failed")
			default:
				p.toolResult(size, it.ID, "", it.Status == "failed")
			}
		}
	case "web_search":
		p.toolUse(size, it.ID, ToolWebSearch, map[string]string{"query": it.Query})
		if completed {
			p.toolResult(size, it.ID, "Searched the web for: "+it.Query, false)
		}
	case "todo_list":
		// Every change of the plan shows as a TodoWrite, as Claude's do.
		type todo struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		}
		todos := make([]todo, 0, len(it.Items))
		for _, t := range it.Items {
			status := "pending"
			if t.Completed {
				status = "completed"
			}
			todos = append(todos, todo{t.Text, status})
		}
		b, _ := json.Marshal(todos)
		if p.plans[it.ID] == string(b) {
			return
		}
		p.plans[it.ID] = string(b)
		p.planN++
		id := fmt.Sprintf("%s#%d", it.ID, p.planN)
		p.toolUse(size, id, ToolPlan, map[string]any{"todos": todos})
		p.toolResult(size, id, "Plan updated", false)
	case "error":
		if completed && it.Message != "" {
			p.emit(size, claude.Event{Type: "text", Text: "Codex: " + it.Message})
		}
	}
}

// mcpContent flattens an MCP tool result's content blocks into text;
// blocks other than text leave a placeholder. Without content, the
// structured content is shown.
func mcpContent(content, structured json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) == nil && len(blocks) > 0 {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			} else if b.Type != "" {
				parts = append(parts, "["+b.Type+"]")
			}
		}
		return strings.Join(parts, "\n")
	}
	if len(structured) > 0 && string(structured) != "null" {
		return string(structured)
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "\n[mosso: truncated]"
}

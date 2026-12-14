// Package worker is the Mosso worker that runs inside each Vercel Sandbox.
//
// The worker owns the Claude Code processes of one workspace: the Mosso
// server submits a message, the worker acknowledges it at once and runs
// Claude Code asynchronously, recording everything Claude does to an
// append-only, fsync'd event log in the sandbox's filesystem. The server
// polls the worker for events by sequence number, so it can disconnect,
// restart or come back after the sandbox session has stopped and resumed,
// and still read everything that happened. The worker's HTTP API listens on
// loopback only; the server reaches it through the Vercel Sandbox command
// API (see internal/server/remote.go).
package worker

import (
	"encoding/json"
	"time"

	"github.com/riggleg/mosso/internal/claude"
)

// DefaultStateDir is where the worker keeps its state in a sandbox. It is
// outside the repository checkout but inside the sandbox's persisted
// filesystem, so it survives a session stop and resume.
const DefaultStateDir = "/vercel/sandbox/.mosso"

// DefaultPort is the loopback port the worker's API listens on.
const DefaultPort = 7777

// Event types.
const (
	// EventUser is a prompt submitted by the user (Text, Attachments).
	EventUser = "user"
	// EventClaude is a piece of Claude Code's activity (Event).
	EventClaude = "claude"
	// EventSession reports the Claude Code session ID of the task
	// (SessionID), as soon as Claude Code prints it.
	EventSession = "session"
	// EventResult ends a task Claude Code finished (Result).
	EventResult = "result"
	// EventError ends a task that failed before Claude Code produced a
	// result (Text explains).
	EventError = "error"
	// EventStopped ends a task the user interrupted.
	EventStopped = "stopped"
	// EventInterrupted ends a task that was still running when the worker
	// last stopped: the sandbox session ended or the worker was restarted.
	EventInterrupted = "interrupted"
	// EventNotice is a message from the worker, for example that the log
	// reached its size limit.
	EventNotice = "notice"
	// EventPing is a heartbeat on a followed event stream. It has no
	// sequence number and is never recorded.
	EventPing = "ping"
	// EventToolCall is a call of one of Mosso's tools (Call: ID, Name,
	// Arguments) that Claude made during a task, for the Mosso server to
	// run (see calls.go).
	EventToolCall = "tool_call"
	// EventToolResult ends a tool call (Call: ID, and Result or Error).
	EventToolResult = "tool_result"
)

// Event is one entry of the worker's log. Seq increases by one per event;
// it is the cursor the server polls with.
type Event struct {
	Seq  int64     `json:"seq,omitempty"`
	Time time.Time `json:"time"`
	Type string    `json:"type"`
	// TaskID groups the events of one message.
	TaskID string `json:"task_id,omitempty"`
	Text   string `json:"text,omitempty"`
	// Attachments is opaque to the worker: the server's description of the
	// files attached to a user message, stored and returned as is.
	Attachments json.RawMessage `json:"attachments,omitempty"`
	// Key is the user message's Message.Key, if it had one.
	Key string `json:"key,omitempty"`
	// Retry marks the user event of a message sent again (Message.Retry).
	Retry bool `json:"retry,omitempty"`
	// Reason, on an error event, says why in a way the server acts on:
	// ReasonCodexAuth.
	Reason    string        `json:"reason,omitempty"`
	Event     *claude.Event `json:"event,omitempty"`
	Result    *Result       `json:"result,omitempty"`
	SessionID string        `json:"session_id,omitempty"`
	Call      *ToolCall     `json:"call,omitempty"`
}

// ReasonCodexAuth is the reason of an error event when Codex's login did
// not work before Codex did anything, for example because another sandbox
// refreshed the login and so invalidated its refresh token. Sending the
// message again with a newer login does not repeat any work.
const ReasonCodexAuth = "codex_auth"

// ToolCall is a tool call in a tool_call event, or its outcome in a
// tool_result event.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// Terminal reports whether the event ends its task.
func (e Event) Terminal() bool {
	switch e.Type {
	case EventResult, EventError, EventStopped, EventInterrupted:
		return true
	}
	return false
}

// Result is how Claude Code ended a task.
type Result struct {
	Text         string  `json:"text"`
	IsError      bool    `json:"is_error"`
	Subtype      string  `json:"subtype,omitempty"`
	Model        string  `json:"model,omitempty"`
	NumTurns     int     `json:"num_turns"`
	DurationMS   int64   `json:"duration_ms"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Status is the worker's answer to GET /status.
type Status struct {
	// State is "idle" or "running".
	State string `json:"state"`
	// Seq is the sequence number of the latest event.
	Seq int64 `json:"seq"`
	// SessionID is the Claude Code session the worker last saw.
	SessionID string `json:"session_id,omitempty"`
	// TaskID and StartedAt describe the running task.
	TaskID    string     `json:"task_id,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	// Version identifies the worker build.
	Version string `json:"version"`
	PID     int    `json:"pid"`
	// PendingCalls are the tool calls waiting for the server to run them.
	PendingCalls []string `json:"pending_calls,omitempty"`
}

// Agents a message can be for.
const (
	AgentClaude = "claude"
	AgentCodex  = "codex"
)

// Message is the body of POST /messages: one prompt for the workspace's
// agent.
type Message struct {
	// Agent is the agent CLI that runs the message: AgentClaude (also
	// when empty, as before agents could be chosen) or AgentCodex.
	Agent string `json:"agent,omitempty"`
	// Text is what the user typed; it is recorded as the user event.
	Text        string          `json:"text"`
	Attachments json.RawMessage `json:"attachments,omitempty"`
	// Prompt is what Claude Code receives: Text plus, for example, a note
	// about the attachments.
	Prompt string `json:"prompt"`
	// SessionID continues a Claude Code conversation; empty starts one.
	SessionID string `json:"session_id,omitempty"`
	// Dir is the absolute working directory for Claude Code.
	Dir          string `json:"dir"`
	SystemPrompt string `json:"system_prompt,omitempty"`
	// Model is the model to run (claude --model, codex --model); empty
	// uses the agent's default.
	Model string `json:"model,omitempty"`
	// Token is the agent's credential for this task: Claude Code's OAuth
	// token, or the content of Codex's auth.json (a ChatGPT login). The
	// worker holds it in memory for the task only. It never writes the
	// Claude token to disk; Codex reads its login from auth.json, which
	// exists only while Codex runs (see codex.go).
	Token string `json:"token"`
	// Retry says the message is one Mosso already sent, which failed
	// before the agent did anything (ReasonCodexAuth): its user event is
	// marked, so the chat does not show the message twice.
	Retry bool `json:"retry,omitempty"`
	// Key, if set, makes sending the message idempotent: the worker runs
	// a message with a given key once, however often it is sent (see
	// Accepted.Duplicate). Mosso keys the messages it queues.
	Key string `json:"key,omitempty"`
}

// Accepted is the body of a 202 response to POST /messages.
type Accepted struct {
	TaskID string `json:"task_id"`
	// Seq is the sequence number of the recorded user event.
	Seq int64 `json:"seq"`
	// Duplicate says the message's key was already in the log: nothing
	// new started, and TaskID and Seq are the earlier task's. EndSeq is
	// the sequence number of that task's terminal event, 0 while it runs.
	Duplicate bool  `json:"duplicate,omitempty"`
	EndSeq    int64 `json:"end_seq,omitempty"`
}

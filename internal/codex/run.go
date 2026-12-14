package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// RunOptions describe one `codex exec` turn.
type RunOptions struct {
	// SessionID is the thread to resume; empty starts one.
	SessionID string
	// Model is passed to --model; empty uses Codex's default.
	Model string
	// Instructions are added as developer instructions, like Claude
	// Code's --append-system-prompt.
	Instructions string
	// MCP is the command that runs Mosso's MCP server ("mosso"), or nil.
	MCP []string
	// ToolTimeout is how long Codex waits for one of Mosso's tools.
	ToolTimeout time.Duration
}

// Args returns the arguments of `codex` for a turn whose prompt is fed on
// stdin. Everything is a command-line override (-c), so no configuration
// file is written, and the user's own ~/.codex/config.toml in the sandbox,
// if any, still applies otherwise.
//
// Approvals and Codex's own sandbox are off, as Claude Code's permissions
// are bypassed: nobody can approve a command in a headless run, and the
// Vercel Sandbox (a microVM) is the isolation boundary. Credentials stay
// in auth.json (cli_auth_credentials_store="file"): a sandbox has no OS
// keyring, and Mosso hands the file in and takes the refreshed one back.
func Args(o RunOptions) []string {
	args := []string{"exec", "--json", "--skip-git-repo-check",
		"--sandbox", "danger-full-access",
		"-c", `approval_policy="never"`,
		"-c", `cli_auth_credentials_store="file"`,
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	if o.Instructions != "" {
		args = append(args, "-c", "developer_instructions="+tomlValue(o.Instructions))
	}
	if len(o.MCP) > 0 {
		args = append(args,
			"-c", "mcp_servers.mosso.command="+tomlValue(o.MCP[0]),
			"-c", "mcp_servers.mosso.args="+tomlValue(o.MCP[1:]))
		if o.ToolTimeout > 0 {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.mosso.tool_timeout_sec=%d", int(o.ToolTimeout.Seconds())))
		}
	}
	// Options go before resume, which takes the thread and the prompt.
	if o.SessionID != "" {
		args = append(args, "resume", o.SessionID)
	}
	return append(args, "-")
}

// tomlValue encodes a string or a list of strings as a TOML value. A JSON
// string is a valid TOML basic string (TOML has the same escapes,
// including \uXXXX), and a JSON array of strings a valid TOML array.
func tomlValue(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return `""`
	}
	return strings.TrimSuffix(b.String(), "\n")
}

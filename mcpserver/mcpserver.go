// Package mcpserver serves bgraph's agent tools (package agent: affected_tests, test_commands, dependents_of,
// explain_selection, unresolved_imports, repo_status and impact_preview) over the Model Context Protocol with the
// official Go SDK (docs/agents.md). The server keeps one *bgraph.Index open for the whole session, so the scan cache
// and the analysis memo stay warm.
//
// A host that already runs its own MCP server can register the same tools with AddTools, or serve agent.Specs and
// agent.Tools.Call with any other implementation.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
)

// Options configures MCP wire output and optional JSONL per-call telemetry.
type Options struct {
	// TextOnly omits duplicate StructuredContent JSON from every tool response (and omits OutputSchema advertisement),
	// cutting MCP wire tokens by ~40-65% when TextContent suffices.
	TextOnly bool
	// OpsLog, when non-nil, receives one JSONL OpsRecord line per tool invocation.
	OpsLog io.Writer
}

// OpsRecord is one JSONL telemetry entry written to Options.OpsLog on each MCP tool call.
type OpsRecord struct {
	Timestamp       string  `json:"ts"`
	Tool            string  `json:"tool"`
	LatencyMs       float64 `json:"latency_ms"`
	TextOnly        bool    `json:"text_only,omitempty"`
	Compact         bool    `json:"compact,omitempty"`
	BudgetTokens    int     `json:"budget_tokens,omitempty"`
	TextBytes       int     `json:"text_bytes"`
	StructuredBytes int     `json:"structured_bytes"`
	WireBytes       int     `json:"wire_bytes"`
	EstTokens       int     `json:"est_tokens"`
	IsError         bool    `json:"is_error,omitempty"`
}

// ToolCaller dispatches MCP tool calls (implemented by *agent.Tools locally and by *daemon.Client / *daemon.FallbackCaller remotely).
type ToolCaller interface {
	Call(ctx context.Context, name string, args json.RawMessage) (agent.Result, error)
}

// New builds the MCP server for ix, with agent.Instructions as its instructions. It does not take ownership of ix: the caller
// closes it.
func New(ix *bgraph.Index, version string) (*mcp.Server, error) {
	return NewWithOptions(ix, version, Options{})
}

// NewWithOptions builds the MCP server for ix with explicit wire and telemetry Options.
func NewWithOptions(ix *bgraph.Index, version string, opt Options) (*mcp.Server, error) {
	return NewWithCallerOptions(agent.NewTools(ix), version, opt)
}

// NewWithCaller builds the MCP server backed by caller (local *agent.Tools or a warm daemon proxy).
func NewWithCaller(caller ToolCaller, version string) (*mcp.Server, error) {
	return NewWithCallerOptions(caller, version, Options{})
}

// NewWithCallerOptions builds the MCP server backed by caller with explicit wire and telemetry Options.
func NewWithCallerOptions(caller ToolCaller, version string, opt Options) (*mcp.Server, error) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "bgraph", Version: version}, &mcp.ServerOptions{Instructions: agent.Instructions})
	if err := AddToolsWithCallerOptions(srv, caller, opt); err != nil {
		return nil, err
	}
	return srv, nil
}

// AddTools registers every agent tool of t on srv. A tool error (bad arguments, a git failure) is returned as a tool result
// with IsError set, not as a protocol error.
func AddTools(srv *mcp.Server, t *agent.Tools) error {
	return AddToolsWithOptions(srv, t, Options{})
}

// AddToolsWithOptions registers every agent tool of t on srv with explicit wire and telemetry Options.
func AddToolsWithOptions(srv *mcp.Server, t *agent.Tools, opt Options) error {
	return AddToolsWithCallerOptions(srv, t, opt)
}

// AddToolsWithCaller registers every agent tool on srv using caller to execute calls.
func AddToolsWithCaller(srv *mcp.Server, caller ToolCaller) error {
	return AddToolsWithCallerOptions(srv, caller, Options{})
}

// AddToolsWithCallerOptions registers every agent tool on srv using caller with explicit wire and telemetry Options.
func AddToolsWithCallerOptions(srv *mcp.Server, caller ToolCaller, opt Options) error {
	specs, err := agent.Specs()
	if err != nil {
		return err
	}
	var logMu sync.Mutex
	writeLog := func(rec OpsRecord) {
		if opt.OpsLog == nil {
			return
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return
		}
		b = append(b, '\n')
		logMu.Lock()
		_, _ = opt.OpsLog.Write(b)
		logMu.Unlock()
	}

	for _, s := range specs {
		var outSchema any = s.OutputSchema
		if opt.TextOnly {
			outSchema = nil
		}
		tool := &mcp.Tool{Name: s.Name, Description: s.Description, InputSchema: s.InputSchema, OutputSchema: outSchema}
		f := false
		if s.ReadOnly {
			tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &f}
		} else {
			// Writes files (test_commands: runner list files into list_dir) but deletes nothing (agent.ToolSpec.ReadOnly).
			tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}
		}
		name := s.Name
		srv.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			start := time.Now()
			var args json.RawMessage
			if req.Params != nil {
				args = req.Params.Arguments
			}
			if opt.TextOnly {
				args = ensureDefaultTextOnly(args)
			}
			compact, budget := peekCallFlags(args)
			res, err := caller.Call(ctx, name, args)
			elapsedMs := math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
			if err != nil {
				errText := err.Error()
				writeLog(OpsRecord{
					Timestamp:    start.UTC().Format(time.RFC3339Nano),
					Tool:         name,
					LatencyMs:    elapsedMs,
					TextOnly:     true,
					Compact:      compact,
					BudgetTokens: budget,
					TextBytes:    len(errText),
					WireBytes:    len(errText),
					EstTokens:    agent.EstimateTokens(errText),
					IsError:      true,
				})
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: errText}}}, nil
			}
			omitStructured := opt.TextOnly || res.TextOnly
			var structured any
			structBytes := 0
			if !omitStructured {
				structured = res.Structured
				if opt.OpsLog != nil && structured != nil {
					if sb, merr := json.Marshal(structured); merr == nil {
						structBytes = len(sb)
					}
				}
			}
			wireBytes := len(res.Text) + structBytes
			writeLog(OpsRecord{
				Timestamp:       start.UTC().Format(time.RFC3339Nano),
				Tool:            name,
				LatencyMs:       elapsedMs,
				TextOnly:        omitStructured,
				Compact:         compact,
				BudgetTokens:    budget,
				TextBytes:       len(res.Text),
				StructuredBytes: structBytes,
				WireBytes:       wireBytes,
				EstTokens:       (wireBytes + 3) / 4,
			})
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: res.Text}},
				StructuredContent: structured,
			}, nil
		})
	}
	return nil
}

func ensureDefaultTextOnly(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{"text_only":true}`)
	}
	if trimmed[0] != '{' {
		return raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return raw
	}
	if _, exists := m["text_only"]; exists {
		return raw
	}
	m["text_only"] = json.RawMessage("true")
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func peekCallFlags(raw json.RawMessage) (compact bool, budget int) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false, 0
	}
	var probe struct {
		Compact      any `json:"compact"`
		BudgetTokens any `json:"budget_tokens"`
	}
	if json.Unmarshal(trimmed, &probe) != nil {
		return false, 0
	}
	switch v := probe.Compact.(type) {
	case bool:
		compact = v
	case string:
		compact = v == "true" || v == "1"
	}
	switch v := probe.BudgetTokens.(type) {
	case float64:
		budget = int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			budget = n
		}
	}
	return compact, budget
}

// Run serves ix on stdio until the client disconnects or ctx ends.
func Run(ctx context.Context, ix *bgraph.Index, version string) error {
	return RunWithOptions(ctx, ix, version, Options{})
}

// RunWithOptions serves ix on stdio with explicit wire and telemetry Options.
func RunWithOptions(ctx context.Context, ix *bgraph.Index, version string, opt Options) error {
	return RunWithCallerOptions(ctx, agent.NewTools(ix), version, opt)
}

// RunWithCaller serves caller on stdio until the client disconnects or ctx ends.
func RunWithCaller(ctx context.Context, caller ToolCaller, version string) error {
	return RunWithCallerOptions(ctx, caller, version, Options{})
}

// RunWithCallerOptions serves caller on stdio with explicit wire and telemetry Options.
func RunWithCallerOptions(ctx context.Context, caller ToolCaller, version string, opt Options) error {
	srv, err := NewWithCallerOptions(caller, version, opt)
	if err != nil {
		return err
	}
	return srv.Run(ctx, &mcp.StdioTransport{})
}

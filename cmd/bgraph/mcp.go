package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/daemon"
	"github.com/qxbao/bgraph/mcpserver"
)

// remoteFlag handles --remote (auto-discover warm daemon), --remote=false (disable), or --remote=<addr|daemon.json>.
type remoteFlag struct {
	enabled bool
	addr    string
}

func (r *remoteFlag) IsBoolFlag() bool { return true }
func (r *remoteFlag) String() string {
	if !r.enabled {
		return "false"
	}
	if r.addr == "" {
		return "true"
	}
	return r.addr
}
func (r *remoteFlag) Set(v string) error {
	s := strings.TrimSpace(v)
	if b, err := strconv.ParseBool(s); err == nil {
		r.enabled = b
		r.addr = ""
		return nil
	}
	if s == "" {
		r.enabled = true
		r.addr = ""
		return nil
	}
	r.enabled = true
	r.addr = s
	return nil
}

// runMCP serves the MCP protocol on stdio (stdout carries protocol messages only; diagnostics go to stderr).
func runMCP(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runMCPWithCallerOptions(ctx, args, stderr, mcpserver.RunWithOptions, mcpserver.RunWithCallerOptions)
}

func runMCPWith(ctx context.Context, args []string, stderr io.Writer, serve func(context.Context, *bgraph.Index, string) error) int {
	return runMCPWithCaller(ctx, args, stderr, serve, mcpserver.RunWithCaller)
}

func runMCPWithOptions(ctx context.Context, args []string, stderr io.Writer, serve func(context.Context, *bgraph.Index, string, mcpserver.Options) error) int {
	return runMCPWithCallerOptions(ctx, args, stderr, serve, mcpserver.RunWithCallerOptions)
}

func runMCPWithCaller(ctx context.Context, args []string, stderr io.Writer,
	serveLocal func(context.Context, *bgraph.Index, string) error,
	serveCaller func(context.Context, mcpserver.ToolCaller, string) error) int {
	return runMCPWithCallerOptions(ctx, args, stderr,
		func(ctx context.Context, ix *bgraph.Index, ver string, _ mcpserver.Options) error {
			return serveLocal(ctx, ix, ver)
		},
		func(ctx context.Context, caller mcpserver.ToolCaller, ver string, _ mcpserver.Options) error {
			return serveCaller(ctx, caller, ver)
		})
}

func runMCPWithCallerOptions(ctx context.Context, args []string, stderr io.Writer,
	serveLocal func(context.Context, *bgraph.Index, string, mcpserver.Options) error,
	serveCaller func(context.Context, mcpserver.ToolCaller, string, mcpserver.Options) error) int {
	fs := flag.NewFlagSet("bgraph mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	var remote remoteFlag
	fs.Var(&remote, "remote", "proxy MCP tool calls to a running warm `bgraph serve` daemon (optional =ADDR or =path/to/daemon.json)")
	localFallback := fs.Bool("local-fallback", true, "with --remote, fall back to a local in-process index when the warm daemon is not running")
	var opt bgraph.Options
	var textOnly bool
	var opsLogPath string
	fs.StringVar(&opt.StateDir, "state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	fs.BoolVar(&textOnly, "text-only", false, "omit duplicate structuredContent JSON from tool responses (send concise TextContent only)")
	fs.StringVar(&opsLogPath, "ops-log", "", "append per-call JSONL telemetry (tool, latency_ms, wire_bytes, est_tokens) to FILE")
	fs.StringVar(&opt.Python, "python", "", "interpreter of the dynamic layer (overrides bgraph.toml [dynamic_layer] python)")
	fs.StringVar(&opt.Node, "node", "", "node executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] node)")
	fs.StringVar(&opt.Ruby, "ruby", "", "ruby executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] ruby)")
	fs.StringVar(&opt.PHP, "php", "", "php executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] php)")
	fs.StringVar(&opt.Go, "go", "", "go command of the dynamic layer (overrides bgraph.toml [dynamic_layer] go)")
	fs.StringVar(&opt.Cargo, "cargo", "", "cargo command of the dynamic layer (overrides bgraph.toml [dynamic_layer] cargo)")
	fs.StringVar(&opt.Dart, "dart", "", "dart executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] dart)")
	fs.StringVar(&opt.Flutter, "flutter", "", "flutter executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] flutter)")
	fs.StringVar(&opt.Elixir, "elixir", "", "elixir executable of the dynamic layer (overrides bgraph.toml [dynamic_layer] elixir)")
	fs.BoolVar(&opt.TrustNativeEnv, "trust-native-env", false, "as bgraph.toml [dynamic_layer] trust_native_env = true")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "mcp: extra arguments: %v\n", fs.Args())
		return 2
	}
	// bgraph.Open makes the state dir absolute and refuses one inside the repository; make it absolute here too for daemon.Connect.
	if opt.StateDir != "" {
		abs, err := filepath.Abs(opt.StateDir)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		opt.StateDir = abs
	}
	var mcpOpt mcpserver.Options
	mcpOpt.TextOnly = textOnly
	if opsLogPath != "" {
		if err := os.MkdirAll(filepath.Dir(opsLogPath), 0o755); err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		f, err := os.OpenFile(opsLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		defer f.Close()
		mcpOpt.OpsLog = f
	}

	if remote.enabled {
		repoRoot := resolveRepoRootBestEffort(ctx, *root)
		client, _, cerr := daemon.Connect(ctx, repoRoot, opt.StateDir, remote.addr)
		if cerr == nil {
			if *localFallback {
				fc := daemon.NewFallbackCaller(client, func(lctx context.Context) (*bgraph.Index, error) {
					return bgraph.Open(lctx, *root, opt)
				}, stderr)
				defer fc.Close()
				if err := serveCaller(ctx, fc, buildVersion(), mcpOpt); err != nil && ctx.Err() == nil {
					fmt.Fprintln(stderr, "error:", err)
					return 1
				}
				return 0
			}
			defer client.Close()
			if err := serveCaller(ctx, client, buildVersion(), mcpOpt); err != nil && ctx.Err() == nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
			return 0
		}
		if !*localFallback {
			fmt.Fprintf(stderr, "error: warm daemon unavailable: %v\n", cerr)
			return 1
		}
		fmt.Fprintf(stderr, "bgraph mcp: warm daemon unavailable (%v); falling back to local index\n", cerr)
	}
	ix, err := bgraph.Open(ctx, *root, opt)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer ix.Close()
	// The server runs until the client leaves: report a degraded cache now (stderr goes to the MCP host log).
	printCacheWarnings(stderr, ix)
	if err := serveLocal(ctx, ix, buildVersion(), mcpOpt); err != nil && ctx.Err() == nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

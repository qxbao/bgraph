package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/daemon"
	"github.com/qxbao/bgraph/internal/gitx"
)

// runServe implements `bgraph serve`: keeps one warm *bgraph.Index open across CLI and MCP clients over
// a 0600 Unix domain socket (Linux/macOS) or loopback 127.0.0.1:0 + 0600 token/port file (Windows).
func runServe(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	return runServeCtx(ctx, args, stdout, stderr)
}

func runServeCtx(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	addr := fs.String("addr", "", "explicit listen address (Unix socket path on Unix, loopback host:port on Windows)")
	idle := fs.Duration("idle", 0, "automatically shut down after this idle duration (0 = stay running until interrupted)")
	statusFlag := fs.Bool("status", false, "check whether a warm daemon is running for this repo and print its health")
	stopFlag := fs.Bool("stop", false, "gracefully stop the running warm daemon for this repo")
	asJSON := fs.Bool("json", false, "print daemon metadata / health in JSON")
	var opt bgraph.Options
	fs.StringVar(&opt.StateDir, "state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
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
		fmt.Fprintf(stderr, "serve: extra arguments: %v\n", fs.Args())
		return 2
	}
	if *statusFlag && *stopFlag {
		fmt.Fprintln(stderr, "serve: --status and --stop are mutually exclusive")
		return 2
	}
	if opt.StateDir != "" {
		abs, err := filepath.Abs(opt.StateDir)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		opt.StateDir = abs
	}

	if *statusFlag || *stopFlag {
		repoRoot := resolveRepoRootBestEffort(ctx, *root)
		client, health, err := daemon.Connect(ctx, repoRoot, opt.StateDir, *addr)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		defer client.Close()
		if *stopFlag {
			if err := client.Shutdown(ctx); err != nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
			if *asJSON {
				return printJSON(stdout, stderr, map[string]any{"stopped": true, "pid": health.PID, "address": health.Address})
			}
			fmt.Fprintf(stdout, "stopped daemon pid=%d (%s)\n", health.PID, health.Address)
			return 0
		}
		if *asJSON {
			return printJSON(stdout, stderr, health)
		}
		fmt.Fprintf(stdout, "running: pid=%d network=%s address=%s root=%s uptime=%dms\n",
			health.PID, health.Network, health.Address, health.Root, health.UptimeMS)
		return 0
	}

	ix, err := bgraph.Open(ctx, *root, opt)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	// The daemon runs until stopped or idle: report a degraded cache now.
	printCacheWarnings(stderr, ix)
	srv, err := daemon.Start(ctx, daemon.ServerOptions{
		Index:       ix,
		StateDir:    opt.StateDir,
		Addr:        *addr,
		Version:     buildVersion(),
		IdleTimeout: *idle,
		OwnIndex:    true,
	})
	if err != nil {
		_ = ix.Close()
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	info := srv.Info()
	if *asJSON {
		line, err := json.Marshal(struct {
			Network  string `json:"network"`
			Address  string `json:"address"`
			PID      int    `json:"pid"`
			Root     string `json:"root"`
			InfoFile string `json:"info_file"`
		}{
			Network:  info.Network,
			Address:  info.Address,
			PID:      info.PID,
			Root:     info.Root,
			InfoFile: srv.InfoPath(),
		})
		if err == nil {
			fmt.Fprintln(stdout, string(line))
		}
	} else {
		fmt.Fprintf(stdout, "bgraph daemon listening on %s://%s (pid %d, root %s, info %s)\n",
			info.Network, info.Address, info.PID, info.Root, srv.InfoPath())
	}

	if err := srv.Wait(); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func resolveRepoRootBestEffort(ctx context.Context, dir string) string {
	r, err := gitx.Open(ctx, dir)
	if err != nil {
		return ""
	}
	defer r.Close()
	return r.Root
}

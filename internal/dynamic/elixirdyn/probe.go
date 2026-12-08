// Package elixirdyn is bgraph's Elixir BEAM :cover dynamic layer:
// per-test-file recording via Erlang/OTP's built-in :cover, :code.all_loaded/0, and :erlang.trace/3,
// with fail-closed unobserved-I/O auditing, a def/defp body guard, line-shift protection,
// and batched Code.string_to_quoted/2 compiler verification.
package elixirdyn

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	"github.com/qxbao/bgraph/internal/tree"
)

// Eco is the ecosystem name of the records this package produces.
const Eco = elixir.Name

// CollectorID identifies the Elixir BEAM :cover collector and record format.
// Bump it whenever what the collector observes or writes changes (never bump dynamic.Fingerprint's global prefix).
const CollectorID = "elixir-cover-1"

// RunnerMix matches internal/eco/elixir.RunnerMix.
const RunnerMix = elixir.RunnerMix

// ResolveElixir resolves the Elixir executable: cfg when set (relative to root if it has a path separator, else looked up on
// PATH), otherwise "elixir" on PATH.
func ResolveElixir(root, cfg string) (string, error) {
	return resolveExe(root, cfg, "elixir")
}

// ResolveMix resolves the mix executable corresponding to elixirExe: checks the directory of elixirExe first so a custom
// --elixir toolchain pairs with its own mix, falling back to "mix" on PATH.
func ResolveMix(elixirExe string) (string, error) {
	if elixirExe != "" {
		dir := filepath.Dir(elixirExe)
		names := []string{"mix"}
		if runtime.GOOS == "windows" {
			names = []string{"mix.exe", "mix.bat", "mix.cmd", "mix"}
		}
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, nil
			}
		}
	}
	p, err := exec.LookPath("mix")
	if err != nil {
		return "", fmt.Errorf("mix not found on PATH: %w", err)
	}
	return p, nil
}

func resolveExe(root, cfg, def string) (string, error) {
	if cfg == "" {
		p, err := exec.LookPath(def)
		if err != nil {
			return "", fmt.Errorf("%s not found on PATH: %w", def, err)
		}
		return p, nil
	}
	if strings.ContainsAny(cfg, `/\`) {
		p := cfg
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, filepath.FromSlash(p))
		}
		p = filepath.Clean(p)
		st, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("%s executable %s: %w", def, cfg, err)
		}
		if st.IsDir() {
			return "", fmt.Errorf("%s executable %s is a directory", def, cfg)
		}
		return p, nil
	}
	p, err := exec.LookPath(cfg)
	if err != nil {
		return "", fmt.Errorf("%s executable %q not found on PATH: %w", def, cfg, err)
	}
	return p, nil
}

// Probe is the portable cached toolchain version description of an Elixir/OTP runtime (zero host paths).
type Probe struct {
	Exe           string
	MixExe        string
	ElixirVersion string // e.g. "1.17.3"
	OTPVersion    string // e.g. "27 [erts-15.1]"
	OS            string
	Arch          string
}

type probeKey struct {
	exe   string
	mtime int64
	size  int64
}

// ProbeCache caches Elixir executable probes keyed by executable path, modification time, and size.
type ProbeCache struct {
	mu   sync.Mutex
	seen map[probeKey]Probe
}

// Get probes the Elixir executable exe (cached by path + mtime + size).
func (c *ProbeCache) Get(ctx context.Context, exe string) (Probe, error) {
	st, err := os.Stat(exe)
	if err != nil {
		return Probe{}, err
	}
	k := probeKey{exe: exe, mtime: st.ModTime().UnixNano(), size: st.Size()}
	c.mu.Lock()
	if p, ok := c.seen[k]; ok {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()

	p, err := runProbe(ctx, exe)
	if err != nil {
		return Probe{}, err
	}
	c.mu.Lock()
	if c.seen == nil {
		c.seen = map[probeKey]Probe{}
	}
	c.seen[k] = p
	c.mu.Unlock()
	return p, nil
}

func runProbe(ctx context.Context, exe string) (Probe, error) {
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, exe, "--version")
	if tmp, err := os.MkdirTemp("", "bgraph-exprobe-"); err == nil {
		defer os.RemoveAll(tmp)
		cmd.Dir = tmp
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return Probe{}, fmt.Errorf("probe %s --version: %w (%s)", exe, err, strings.TrimSpace(out.String()))
	}
	exVer, otpVer := ParseVersionOutput(out.String())
	if exVer == "" {
		return Probe{}, fmt.Errorf("probe %s: cannot parse Elixir version from %q", exe, strings.TrimSpace(out.String()))
	}
	mixExe, _ := ResolveMix(exe)
	return Probe{
		Exe:           exe,
		MixExe:        mixExe,
		ElixirVersion: exVer,
		OTPVersion:    otpVer,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
	}, nil
}

// ParseVersionOutput extracts portable Elixir and Erlang/OTP version strings from `elixir --version` output,
// stripping any host-specific paths or build flags.
func ParseVersionOutput(out string) (elixirVer, otpVer string) {
	for _, raw := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Erlang/OTP ") {
			rest := strings.TrimPrefix(line, "Erlang/OTP ")
			// Keep OTP major version and erts tag if present (e.g. "27 [erts-15.1]"), strip other host/build flags.
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				otpVer = fields[0]
				for _, f := range fields[1:] {
					if strings.HasPrefix(f, "[erts-") && strings.HasSuffix(f, "]") {
						otpVer += " " + f
						break
					}
				}
			}
			continue
		}
		if strings.HasPrefix(line, "Elixir ") {
			rest := strings.TrimPrefix(line, "Elixir ")
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				elixirVer = fields[0]
			}
		}
	}
	return elixirVer, otpVer
}

// EnvParts returns the portable interpreter description lines and config/manifest file digests for project in tree t.
// Contains zero host paths so CI-recorded Elixir records are reusable across machines with matching Elixir/OTP + Mix inputs.
func EnvParts(probe Probe, project string, t tree.Tree) ([]string, map[string]string, error) {
	if probe.ElixirVersion == "" {
		return nil, nil, fmt.Errorf("elixir probe has empty version")
	}
	if t == nil {
		return nil, nil, fmt.Errorf("no repository tree")
	}
	osName := probe.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	arch := probe.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	interp := []string{
		"os=" + osName,
		"arch=" + arch,
		"elixir=" + probe.ElixirVersion,
		"otp=" + probe.OTPVersion,
	}
	files := map[string]string{}
	addFile := func(p string) {
		p = path.Clean(p)
		if t.Has(p) {
			if k := t.Key(p); k != "" {
				files[p] = k
			}
		}
	}
	proj := cleanProject(project)
	// Include project and ancestor/umbrella mix.exs, mix.lock, and config/*.exs (zero host paths).
	dirs := projectAncestors(proj)
	for _, d := range dirs {
		addFile(joinRel(d, "mix.exs"))
		addFile(joinRel(d, "mix.lock"))
	}
	cfgPrefixes := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "." {
			cfgPrefixes = append(cfgPrefixes, "config/")
		} else {
			cfgPrefixes = append(cfgPrefixes, d+"/config/")
		}
	}
	for _, f := range t.Files() {
		if path.Ext(f) != ".exs" {
			continue
		}
		for _, pre := range cfgPrefixes {
			if strings.HasPrefix(f, pre) {
				addFile(f)
				break
			}
		}
	}
	return interp, files, nil
}

// Fingerprint computes the portable environment fingerprint for an Elixir Mix project in tree t.
// Uses dynamic.Fingerprint with CollectorID (never bumps the global bgraph-env-3 prefix).
func Fingerprint(probe Probe, project string, t tree.Tree) (string, error) {
	interp, files, err := EnvParts(probe, project, t)
	if err != nil {
		return "", err
	}
	return dynamic.Fingerprint(CollectorID, interp, files), nil
}

func cleanProject(p string) string {
	p = path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	if p == "" || p == "/" {
		return "."
	}
	return p
}

func joinRel(dir, rel string) string {
	if dir == "" || dir == "." {
		return path.Clean(rel)
	}
	return path.Join(dir, rel)
}

// projectAncestors returns proj and any ancestor directories up to "." that hold a Mix manifest (for umbrella apps).
func projectAncestors(proj string) []string {
	out := []string{proj}
	for d := proj; d != "." && d != "" && d != "/"; {
		p := path.Dir(d)
		if p == d {
			break
		}
		out = append(out, p)
		d = p
	}
	return out
}

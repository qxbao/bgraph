package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Target is an instruction-file family.
type Target string

const (
	// TargetClaude is Claude Code: CLAUDE.md and .claude/skills.
	TargetClaude Target = "claude"
	// TargetAgents is the AGENTS.md family (Codex, Cursor, Antigravity, opencode...): AGENTS.md and .agents/skills.
	TargetAgents Target = "agents"
)

// MCPTarget is an MCP host configuration target.
type MCPTarget string

const (
	// MCPClaude is Claude Code (.mcp.json).
	MCPClaude MCPTarget = "claude"
	// MCPCursor is Cursor (.cursor/mcp.json).
	MCPCursor MCPTarget = "cursor"
	// MCPVSCode is VS Code / GitHub Copilot (.vscode/mcp.json).
	MCPVSCode MCPTarget = "vscode"
	// MCPCodex is OpenAI Codex (.codex/config.toml).
	MCPCodex MCPTarget = "codex"
)

// HookCommand is the shell command the hook runs (Claude Code and Codex share the hook protocol).
const HookCommand = "bgraph agent hook"

// codexHooks is Codex's project hook file.
const codexHooks = ".codex/hooks.json"

// codexConfig is Codex's project configuration file.
const codexConfig = ".codex/config.toml"

// InstallOptions selects what Install writes. The instruction-file block is always written; the rest is opt-in.
type InstallOptions struct {
	// Targets: the instruction files to write. Empty: the existing ones among CLAUDE.md and AGENTS.md, or both when neither
	// exists. A CLAUDE.md that imports AGENTS.md (an `@AGENTS.md` line) is skipped when AGENTS.md is written.
	Targets []Target
	// Skill writes the bgraph-test skill (.claude/skills and/or .agents/skills, per target).
	Skill bool
	// Hook adds the PostToolUse hook, per target: Claude Code's to .claude/settings.local.json (personal, not committed: the
	// hook needs bgraph on PATH), Codex's to .codex/hooks.json (Codex reads it in a trusted project and runs it once the user approves it with /hooks).
	Hook bool
	// MCP adds the bgraph server to project MCP host configs (auto-detected among .mcp.json, .cursor/mcp.json,
	// .vscode/mcp.json and .codex/config.toml unless MCPTargets is set).
	MCP bool
	// MCPTargets selects which MCP host configs to write when MCP is true. Empty: auto-detect existing agent directories/files
	// before Install writes hooks or skills, defaulting to MCPClaude (.mcp.json) when none exist.
	MCPTargets []MCPTarget
}

// Change is one file Install or Uninstall touched.
type Change struct {
	Path   string `json:"path"`   // repo-relative, slash-separated
	Action string `json:"action"` // created | updated | removed | unchanged | skipped
	Note   string `json:"note,omitempty"`
}

// Install writes bgraph's agent guidance into the repository at root. It is idempotent: a second run reports every file
// unchanged. Only bgraph's own block, skill, hook entry and server entry are written; nothing else in the files changes
// except that JSON files are re-indented.
func Install(root string, opt InstallOptions) ([]Change, error) {
	targets, err := resolveTargets(root, opt.Targets)
	if err != nil {
		return nil, err
	}
	var mcpTargets []MCPTarget
	if opt.MCP || len(opt.MCPTargets) > 0 {
		// Snapshot pre-existing agent directories before opt.Skill / opt.Hook create .claude or .codex directories.
		mcpTargets, err = resolveMCPTargets(root, opt.MCPTargets, opt.Targets)
		if err != nil {
			return nil, err
		}
	}
	var out []Change
	writeAgents := false
	for _, t := range targets {
		writeAgents = writeAgents || t == TargetAgents
	}
	for _, t := range targets {
		file := instructionFile(t)
		if t == TargetClaude && writeAgents {
			if b, err := os.ReadFile(filepath.Join(root, file)); err == nil && importsAgents(string(b)) {
				out = append(out, Change{Path: file, Action: "skipped", Note: "imports AGENTS.md"})
				continue
			}
		}
		c, err := editText(root, file, func(s string) string { return UpsertBlock(s, Block()) })
		if err != nil {
			return out, err
		}
		out = append(out, c)
	}
	if opt.Skill {
		for _, t := range targets {
			c, err := writeSkill(root, skillPath(t))
			if err != nil {
				return out, err
			}
			out = append(out, c)
		}
	}
	if opt.Hook {
		for _, t := range targets {
			// Claude Code on Windows runs shell commands through a PowerShell tool as well; Codex calls every shell command Bash.
			file, note, matcher := ".claude/settings.local.json", "", "Bash|PowerShell"
			if t == TargetAgents {
				file, note, matcher = codexHooks, "Codex runs it in a trusted project after approval: /hooks", "Bash"
			}
			c, err := editJSON(root, file, func(o map[string]any) bool { return addHook(o, matcher) })
			if err != nil {
				return out, err
			}
			if c.Action != "unchanged" {
				c.Note = note
			}
			out = append(out, c)
		}
	}
	if opt.MCP || len(opt.MCPTargets) > 0 {
		for _, mt := range mcpTargets {
			c, err := installMCPTarget(root, mt)
			if err != nil {
				return out, err
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// Uninstall removes everything Install can write, whatever options it was given: the marked blocks, the generated skills,
// the hook entry and the server entry. A file left empty by the removal is deleted; anything else is kept.
func Uninstall(root string) ([]Change, error) {
	var out []Change
	for _, t := range []Target{TargetClaude, TargetAgents} {
		c, err := editText(root, instructionFile(t), func(s string) string { r, _ := RemoveBlock(s); return r })
		if err != nil {
			return out, err
		}
		if c.Action != "unchanged" {
			out = append(out, c)
		}
		c, err = removeSkill(root, skillPath(t))
		if err != nil {
			return out, err
		}
		if c.Action != "unchanged" {
			out = append(out, c)
		}
	}
	for _, e := range []struct {
		file string
		edit func(map[string]any) bool
	}{
		{".claude/settings.local.json", removeHook},
		{".claude/settings.json", removeHook},
		{codexHooks, removeHook},
		{".mcp.json", removeMCP},
		{".cursor/mcp.json", removeMCP},
		{".vscode/mcp.json", removeVSCodeMCP},
	} {
		c, err := editJSON(root, e.file, e.edit)
		if err != nil {
			return out, err
		}
		if c.Action != "unchanged" {
			out = append(out, c)
		}
	}
	c, err := removeCodexMCP(root)
	if err != nil {
		return out, err
	}
	if c.Action != "unchanged" {
		out = append(out, c)
	}
	return out, nil
}

func instructionFile(t Target) string {
	if t == TargetClaude {
		return "CLAUDE.md"
	}
	return "AGENTS.md"
}

func skillPath(t Target) string {
	if t == TargetClaude {
		return ".claude/skills/" + SkillName + "/SKILL.md"
	}
	return ".agents/skills/" + SkillName + "/SKILL.md"
}

// ParseTargets parses a comma-separated target list ("claude,agents"); "" and "auto" mean the default (nil).
func ParseTargets(s string) ([]Target, error) {
	if s == "" || s == "auto" {
		return nil, nil
	}
	var ts []Target
	for _, p := range strings.Split(s, ",") {
		switch t := Target(strings.TrimSpace(p)); t {
		case TargetClaude, TargetAgents:
			if !slices.Contains(ts, t) {
				ts = append(ts, t)
			}
		default:
			return nil, fmt.Errorf("unknown target %q (want claude, agents or auto)", p)
		}
	}
	return ts, nil
}

// ParseMCPTargets parses a comma-separated MCP host target list ("claude,cursor,vscode,codex" or "all");
// "" and "auto" mean auto-detection (nil).
func ParseMCPTargets(s string) ([]MCPTarget, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "auto" {
		return nil, nil
	}
	if s == "all" {
		return []MCPTarget{MCPClaude, MCPCursor, MCPVSCode, MCPCodex}, nil
	}
	var ts []MCPTarget
	for _, p := range strings.Split(s, ",") {
		switch t := MCPTarget(strings.TrimSpace(p)); t {
		case MCPClaude, MCPCursor, MCPVSCode, MCPCodex:
			if !slices.Contains(ts, t) {
				ts = append(ts, t)
			}
		default:
			return nil, fmt.Errorf("unknown MCP target %q (want claude, cursor, vscode, codex, all or auto)", strings.TrimSpace(p))
		}
	}
	return ts, nil
}

func resolveMCPTargets(root string, explicit []MCPTarget, instrTargets []Target) ([]MCPTarget, error) {
	if len(explicit) > 0 {
		var out []MCPTarget
		for _, t := range explicit {
			switch t {
			case MCPClaude, MCPCursor, MCPVSCode, MCPCodex:
				if !slices.Contains(out, t) {
					out = append(out, t)
				}
			default:
				return nil, fmt.Errorf("unknown MCP target %q (want claude, cursor, vscode, codex)", t)
			}
		}
		return out, nil
	}
	pathExists := func(rels ...string) (bool, error) {
		for _, rel := range rels {
			_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		}
		return false, nil
	}
	var out []MCPTarget
	hasClaude, err := hasUserClaude(root)
	if err != nil {
		return nil, err
	}
	if hasClaude || slices.Contains(instrTargets, TargetClaude) {
		out = append(out, MCPClaude)
	}
	for _, cand := range []struct {
		target MCPTarget
		paths  []string
	}{
		{MCPCursor, []string{".cursor", ".cursor/mcp.json"}},
		{MCPVSCode, []string{".vscode", ".vscode/mcp.json"}},
	} {
		ok, err := pathExists(cand.paths...)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, cand.target)
		}
	}
	codexOK, err := hasUserCodex(root)
	if err != nil {
		return nil, err
	}
	if codexOK {
		out = append(out, MCPCodex)
	}
	if len(out) == 0 {
		out = []MCPTarget{MCPClaude}
	}
	return out, nil
}

// hasUserClaude reports whether the repository has `.mcp.json`, user content in `CLAUDE.md`, or `.claude` entries not
// solely created by `bgraph agent install` (keeping repeated `Install` calls idempotent in `.cursor`/`.vscode`/`.codex`-only repos).
func hasUserClaude(root string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, ".mcp.json")); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if b, err := os.ReadFile(filepath.Join(root, "CLAUDE.md")); err == nil {
		rest, hadBlock := RemoveBlock(string(b))
		if !hadBlock || strings.TrimSpace(rest) != "" {
			return true, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	dir := filepath.Join(root, ".claude")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(ents) == 0 {
		return true, nil
	}
	for _, e := range ents {
		switch e.Name() {
		case "settings.local.json":
			if e.IsDir() {
				return true, nil
			}
			b, err := os.ReadFile(filepath.Join(dir, "settings.local.json"))
			if err != nil {
				return false, err
			}
			obj := map[string]any{}
			if json.Unmarshal(b, &obj) != nil || !removeHook(obj) || len(obj) > 0 {
				return true, nil
			}
		case "skills":
			if !e.IsDir() {
				return true, nil
			}
			sents, err := os.ReadDir(filepath.Join(dir, "skills"))
			if err != nil {
				return false, err
			}
			if len(sents) != 1 || sents[0].Name() != SkillName || !sents[0].IsDir() {
				return true, nil
			}
			skillDir := filepath.Join(dir, "skills", SkillName)
			bents, err := os.ReadDir(skillDir)
			if err != nil {
				return false, err
			}
			if len(bents) != 1 || bents[0].Name() != "SKILL.md" || bents[0].IsDir() {
				return true, nil
			}
			sb, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
			if err != nil {
				return false, err
			}
			if !strings.Contains(string(sb), skillMarker) {
				return true, nil
			}
		default:
			return true, nil
		}
	}
	return false, nil
}

// hasUserCodex reports whether the repository has Codex configuration or a .codex directory not solely created by
// `bgraph agent install --hook` (keeping repeated `Install` calls idempotent when Hook and MCP are both enabled).
func hasUserCodex(root string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(codexConfig))); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	dir := filepath.Join(root, ".codex")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(ents) != 1 || ents[0].Name() != "hooks.json" || ents[0].IsDir() {
		return true, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "hooks.json"))
	if err != nil {
		return false, err
	}
	obj := map[string]any{}
	if json.Unmarshal(b, &obj) != nil {
		return true, nil
	}
	return !removeHook(obj) || len(obj) > 0, nil
}

func installMCPTarget(root string, mt MCPTarget) (Change, error) {
	switch mt {
	case MCPClaude:
		return editJSON(root, ".mcp.json", addMCP)
	case MCPCursor:
		return editJSON(root, ".cursor/mcp.json", addMCP)
	case MCPVSCode:
		return editJSON(root, ".vscode/mcp.json", addVSCodeMCP)
	case MCPCodex:
		return addCodexMCP(root)
	default:
		return Change{}, fmt.Errorf("unknown MCP target %q", mt)
	}
}

func resolveTargets(root string, ts []Target) ([]Target, error) {
	if len(ts) > 0 {
		return ts, nil
	}
	for _, t := range []Target{TargetClaude, TargetAgents} {
		if _, err := os.Stat(filepath.Join(root, instructionFile(t))); err == nil {
			ts = append(ts, t)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if len(ts) == 0 {
		ts = []Target{TargetClaude, TargetAgents}
	}
	return ts, nil
}

var agentsImport = regexp.MustCompile(`(?m)^\s*@\.?/?AGENTS\.md\s*$`)

func importsAgents(s string) bool { return agentsImport.MatchString(s) }

// editText applies edit to a text file (missing = empty). An empty result deletes the file.
func editText(root, rel string, edit func(string) string) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Change{}, err
	}
	old := string(b)
	s := edit(old)
	switch {
	case s == old:
		return Change{Path: rel, Action: "unchanged"}, nil
	case strings.TrimSpace(s) == "":
		if !exists {
			return Change{Path: rel, Action: "unchanged"}, nil
		}
		return Change{Path: rel, Action: "removed"}, removeFile(root, p)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return Change{}, err
	}
	action := "updated"
	if !exists {
		action = "created"
	}
	return Change{Path: rel, Action: action}, os.WriteFile(p, []byte(s), 0o644)
}

func writeSkill(root, rel string) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	if b, err := os.ReadFile(p); err == nil && !strings.Contains(string(b), skillMarker) {
		return Change{Path: rel, Action: "skipped", Note: "a skill not written by bgraph has this name"}, nil
	}
	return editText(root, rel, func(string) string { return Skill() })
}

func removeSkill(root, rel string) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !strings.Contains(string(b), skillMarker) {
		return Change{Path: rel, Action: "unchanged"}, nil
	}
	if err != nil {
		return Change{}, err
	}
	if err := os.Remove(p); err != nil {
		return Change{}, err
	}
	removeEmptyParents(root, p)
	return Change{Path: rel, Action: "removed"}, nil
}

// editJSON applies edit to a JSON object file (missing = {}); edit reports whether it changed the object. An object left
// empty is deleted.
func editJSON(root, rel string, edit func(map[string]any) bool) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Change{}, err
	}
	obj := map[string]any{}
	if exists && len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &obj); err != nil {
			return Change{}, fmt.Errorf("%s: %w", rel, err)
		}
	}
	if !edit(obj) {
		return Change{Path: rel, Action: "unchanged"}, nil
	}
	if len(obj) == 0 {
		if !exists {
			return Change{Path: rel, Action: "unchanged"}, nil
		}
		return Change{Path: rel, Action: "removed"}, removeFile(root, p)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep `&&` and `<` readable in hook commands
	enc.SetIndent("", "  ")
	if err := enc.Encode(obj); err != nil {
		return Change{}, err
	}
	nb := bytes.TrimRight(buf.Bytes(), "\n")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return Change{}, err
	}
	action := "updated"
	if !exists {
		action = "created"
	}
	return Change{Path: rel, Action: action}, os.WriteFile(p, append(nb, '\n'), 0o644)
}

func removeFile(root, p string) error {
	if err := os.Remove(p); err != nil {
		return err
	}
	removeEmptyParents(root, p)
	return nil
}

// removeEmptyParents removes the now-empty directories above p, up to (not including) root.
func removeEmptyParents(root, p string) {
	root = filepath.Clean(root)
	for d := filepath.Dir(p); d != root && strings.HasPrefix(d, root+string(filepath.Separator)); d = filepath.Dir(d) {
		if os.Remove(d) != nil { // fails when not empty
			return
		}
	}
}

// addHook adds {"matcher": matcher, "hooks": [{"type": "command", "command": HookCommand}]} to hooks.PostToolUse.
func addHook(obj map[string]any, matcher string) bool {
	hooks, _ := obj["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	post, _ := hooks["PostToolUse"].([]any)
	for _, e := range post {
		if isOurHook(e) {
			return false
		}
	}
	hooks["PostToolUse"] = append(post, map[string]any{
		"matcher": matcher,
		"hooks":   []any{map[string]any{"type": "command", "command": HookCommand, "timeout": 10}},
	})
	obj["hooks"] = hooks
	return true
}

func removeHook(obj map[string]any) bool {
	hooks, _ := obj["hooks"].(map[string]any)
	post, _ := hooks["PostToolUse"].([]any)
	kept := post[:0:0]
	for _, e := range post {
		if !isOurHook(e) {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(post) {
		return false
	}
	if len(kept) == 0 {
		delete(hooks, "PostToolUse")
	} else {
		hooks["PostToolUse"] = kept
	}
	if len(hooks) == 0 {
		delete(obj, "hooks")
	}
	return true
}

func isOurHook(e any) bool {
	m, _ := e.(map[string]any)
	hs, _ := m["hooks"].([]any)
	if len(hs) != 1 {
		return false
	}
	h, _ := hs[0].(map[string]any)
	return h["command"] == HookCommand
}

// addMCP adds mcpServers.bgraph = {"command": "bgraph", "args": ["mcp"]}. An existing bgraph entry is kept as it is.
func addMCP(obj map[string]any) bool {
	servers, _ := obj["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if _, ok := servers["bgraph"]; ok {
		return false
	}
	servers["bgraph"] = map[string]any{"command": "bgraph", "args": []any{"mcp"}}
	obj["mcpServers"] = servers
	return true
}

// removeMCP removes mcpServers.bgraph only when it is the entry addMCP writes (a customized entry is the user's).
func removeMCP(obj map[string]any) bool {
	servers, _ := obj["mcpServers"].(map[string]any)
	e, _ := servers["bgraph"].(map[string]any)
	args, _ := e["args"].([]any)
	if e == nil || e["command"] != "bgraph" || len(args) != 1 || args[0] != "mcp" || len(e) != 2 {
		return false
	}
	delete(servers, "bgraph")
	if len(servers) == 0 {
		delete(obj, "mcpServers")
	}
	return true
}

// addVSCodeMCP adds servers.bgraph = {"type": "stdio", "command": "bgraph", "args": ["mcp"]} to .vscode/mcp.json.
func addVSCodeMCP(obj map[string]any) bool {
	servers, _ := obj["servers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if _, ok := servers["bgraph"]; ok {
		return false
	}
	servers["bgraph"] = map[string]any{"type": "stdio", "command": "bgraph", "args": []any{"mcp"}}
	obj["servers"] = servers
	return true
}

// removeVSCodeMCP removes servers.bgraph from .vscode/mcp.json only when it matches addVSCodeMCP's exact entry.
func removeVSCodeMCP(obj map[string]any) bool {
	servers, _ := obj["servers"].(map[string]any)
	e, _ := servers["bgraph"].(map[string]any)
	args, _ := e["args"].([]any)
	if e == nil || e["type"] != "stdio" || e["command"] != "bgraph" || len(args) != 1 || args[0] != "mcp" || len(e) != 3 {
		return false
	}
	delete(servers, "bgraph")
	if len(servers) == 0 {
		delete(obj, "servers")
	}
	return true
}

const codexMCPBlock = "[mcp_servers.bgraph]\ncommand = \"bgraph\"\nargs = [\"mcp\"]"

var codexBgraphHeaderRe = regexp.MustCompile(`^\s*\[\s*mcp_servers\.bgraph\s*\]\s*(?:#.*)?$`)

// addCodexMCP appends [mcp_servers.bgraph] to .codex/config.toml without reformatting existing settings or comments.
func addCodexMCP(root string) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(codexConfig))
	b, err := os.ReadFile(p)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Change{}, err
	}
	var doc map[string]any
	if exists && len(bytes.TrimSpace(b)) > 0 {
		doc = map[string]any{}
		if err := toml.Unmarshal(b, &doc); err != nil {
			return Change{}, fmt.Errorf("%s: %w", codexConfig, err)
		}
		if rawServers, ok := doc["mcp_servers"]; ok {
			servers, isMap := rawServers.(map[string]any)
			if !isMap {
				return Change{}, fmt.Errorf("%s: mcp_servers is not a table", codexConfig)
			}
			if _, ok := servers["bgraph"]; ok {
				return Change{Path: codexConfig, Action: "unchanged"}, nil
			}
		}
	}
	nl := "\n"
	if bytes.Contains(b, []byte("\r\n")) {
		nl = "\r\n"
	}
	block := strings.ReplaceAll(codexMCPBlock, "\n", nl)
	var next string
	if len(bytes.TrimSpace(b)) == 0 {
		next = block + nl
	} else {
		next = strings.TrimRight(string(b), "\r\n") + nl + nl + block + nl
	}
	var check map[string]any
	if toml.Unmarshal([]byte(next), &check) != nil {
		if doc == nil {
			doc = map[string]any{}
		}
		servers, _ := doc["mcp_servers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers["bgraph"] = map[string]any{"command": "bgraph", "args": []string{"mcp"}}
		doc["mcp_servers"] = servers
		mb, merr := toml.Marshal(doc)
		if merr != nil {
			return Change{}, fmt.Errorf("%s: %w", codexConfig, merr)
		}
		next = strings.ReplaceAll(string(mb), "\n", nl)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return Change{}, err
	}
	action := "updated"
	if !exists {
		action = "created"
	}
	return Change{Path: codexConfig, Action: action}, os.WriteFile(p, []byte(next), 0o644)
}

// removeCodexMCP removes [mcp_servers.bgraph] from .codex/config.toml only when it matches addCodexMCP's exact entry,
// preserving user comments and sibling settings.
func removeCodexMCP(root string) (Change, error) {
	p := filepath.Join(root, filepath.FromSlash(codexConfig))
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Change{Path: codexConfig, Action: "unchanged"}, nil
	}
	if err != nil {
		return Change{}, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return Change{Path: codexConfig, Action: "unchanged"}, nil
	}
	doc := map[string]any{}
	if err := toml.Unmarshal(b, &doc); err != nil {
		return Change{}, fmt.Errorf("%s: %w", codexConfig, err)
	}
	servers, _ := doc["mcp_servers"].(map[string]any)
	e, _ := servers["bgraph"].(map[string]any)
	args, _ := e["args"].([]any)
	if e == nil || e["command"] != "bgraph" || len(args) != 1 || args[0] != "mcp" || len(e) != 2 {
		return Change{Path: codexConfig, Action: "unchanged"}, nil
	}
	delete(servers, "bgraph")
	if len(servers) == 0 {
		delete(doc, "mcp_servers")
	}

	stripped, ok := stripCodexBgraphSection(string(b), doc)
	if !ok {
		if len(doc) == 0 {
			stripped = ""
		} else {
			mb, merr := toml.Marshal(doc)
			if merr != nil {
				return Change{}, fmt.Errorf("%s: %w", codexConfig, merr)
			}
			stripped = string(mb)
		}
	}
	if strings.TrimSpace(stripped) == "" {
		return Change{Path: codexConfig, Action: "removed"}, removeFile(root, p)
	}
	return Change{Path: codexConfig, Action: "updated"}, os.WriteFile(p, []byte(stripped), 0o644)
}

func stripCodexBgraphSection(src string, wantDoc map[string]any) (string, bool) {
	nl := "\n"
	if strings.Contains(src, "\r\n") {
		nl = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	start := -1
	for i, l := range lines {
		if codexBgraphHeaderRe.MatchString(l) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", false
	}
	end := len(lines)
	lastKV := start
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "[") {
			end = lastKV + 1
			break
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			lastKV = i
		}
	}
	before := strings.TrimRight(strings.Join(lines[:start], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[end:], "\n"), "\n")
	var out string
	switch {
	case before == "" && after == "":
		out = ""
	case before == "":
		out = after
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
	case after == "":
		out = before + "\n"
	default:
		out = before + "\n\n" + after
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
	}
	gotDoc := map[string]any{}
	if strings.TrimSpace(out) != "" {
		if toml.Unmarshal([]byte(out), &gotDoc) != nil {
			return "", false
		}
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		return "", false
	}
	return strings.ReplaceAll(out, "\n", nl), true
}

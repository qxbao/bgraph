package agent

import (
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

// ToolSpec describes one tool for a host that serves it from its own MCP server: the name, the description shown to the
// agent, the JSON schemas of the arguments and of the structured result, and whether it only reads.
type ToolSpec struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	// ReadOnly: the tool changes nothing (MCP annotations readOnlyHint and idempotentHint, openWorldHint false). A tool that is
	// not read-only may write files (test_commands writes runner list files into list_dir) but never deletes or edits
	// anything else: it is served as readOnlyHint false, destructiveHint false, idempotentHint true, openWorldHint false.
	ReadOnly bool `json:"readOnly"`
}

// Tool descriptions, as the agent reads them.
const (
	descAffected = "Select the tests affected by the change between base and head (default: merge-base with the default branch → working tree). " +
		"Returns scope (none|graph|package|module|full), fail-closed risk, the tests (with reasons unless compact=true), and the widening/warnings sections that explain why " +
		"the scope was widened. Pass compact=true (nulls the verbose per-test reasons/files arrays while keeping runner_paths and test_modules), text_only=true, or budget_tokens (fair waterFill cap) to cut token usage while keeping fail-closed scope, widening, warnings and counts. " +
		"scope=full means run everything. To get runnable shell commands, use test_commands. " +
		`Example: {"compact":true,"order":"fail_fast","text_only":true}`
	descTestCommands = "After editing code: the commands that run only the tests affected by the change (default: merge-base with the " +
		"default branch → working tree), one shell line each, to run from the repository root instead of the whole suite. " +
		"Pass order=\"fail_fast\" to run previously_failed and 1-hop direct tests (diversified with RTP_add) before widened suites without dropping any test. " +
		"scope=full returns no command and means run the whole test suite; scope=none means no test is affected. " +
		"The widening section says why the scope was widened. " +
		`Example: {"order":"fail_fast","previously_failed":["go:pkg/auth"],"text_only":true}`
	descDependents = "List the files that depend (transitively) on the given files, tests first, each with the dependency chain (unless compact=true), " +
		"plus the test units reached. Pass compact=true (nulls the chain and reasons/files arrays while keeping runner_paths and test_modules), text_only=true or budget_tokens (fair per-file waterFill cap) on large fan-out queries while keeping unresolved imports and counts. " +
		"Note: dependents_of walks direct file graph nodes only; before editing manifests, configs, lockfiles or bgraph.toml [[rule]] targets, call impact_preview instead. " +
		`Example: {"files":["src/core.ts","src/util.ts"],"compact":true,"budget_tokens":600}`
	descExplain = "Explain why a test unit is selected, or where a changed file leads, for the change between base and head. " +
		"Also returns the selection's scope and widening/warnings. " +
		`Example: {"target":"src/app.test.ts","base":"HEAD"}`
	descUnresolved = "List imports in the repository (or at rev) that bgraph could not resolve statically, filterable by class " +
		"(unknown|dynamic|ambiguous|uncertain_scan) and path_prefix, each with its widening scope and a ready-to-paste bgraph.toml " +
		"[[rule]], [[config]] or [[dynamic]] suggestion. " +
		`Example: {"class":"dynamic","path_prefix":"services/api/","limit":50}`
	descRepoStatus = "Report repository health and index status: git HEAD and default base, bgraph.toml presence and validation, " +
		"working-tree graph statistics, detected ecosystems and test runners, durable scan-cache warnings, and dynamic-layer record " +
		"store status. " +
		`Example: {"eco":"go"}`
	descImpactPreview = "Before editing, adding or deleting files: simulate the true fail-closed blast radius through bgraph's full selector " +
		"and dynamic layer with zero disk mutation. Unlike dependents_of, impact_preview evaluates manifests, configs, lockfiles, global inputs, " +
		"bgraph.toml [[rule]] targets and unresolved import scopes — returning scope, fail-closed risk (UNKNOWN|HIGH|MEDIUM|LOW), blast_share, " +
		"triggered widening[], top reverse-dependency bottleneck hubs, and preview test commands. " +
		`Example: {"files":["tsconfig.json","packages/core/src/index.ts"],"status":"M","order":"fail_fast","compact":true}`
)

// Specs returns the tool specs, in the order a server should list them.
func Specs() ([]ToolSpec, error) {
	var specs []ToolSpec
	add := func(name, desc string, in, out *jsonschema.Schema, err error) error {
		// test_commands writes runner list files when list_dir is given (runner.Commands), so it is not read-only.
		readOnly := name != ToolTestCommands
		if err != nil {
			return fmt.Errorf("%s schema: %w", name, err)
		}
		ib, err := json.Marshal(in)
		if err != nil {
			return err
		}
		ob, err := json.Marshal(out)
		if err != nil {
			return err
		}
		specs = append(specs, ToolSpec{Name: name, Description: desc, InputSchema: ib, OutputSchema: ob, ReadOnly: readOnly})
		return nil
	}
	for _, f := range []func() error{
		func() error {
			in, out, err := schemas[AffectedInput, AffectedOutput]()
			return add(ToolAffected, descAffected, in, out, err)
		},
		func() error {
			in, out, err := schemas[TestCommandsInput, TestCommandsOutput]()
			return add(ToolTestCommands, descTestCommands, in, out, err)
		},
		func() error {
			in, out, err := schemas[DependentsInput, DependentsOutput]()
			return add(ToolDependents, descDependents, in, out, err)
		},
		func() error {
			in, out, err := schemas[ExplainInput, ExplainOutput]()
			return add(ToolExplain, descExplain, in, out, err)
		},
		func() error {
			in, out, err := schemas[UnresolvedInput, UnresolvedOutput]()
			return add(ToolUnresolved, descUnresolved, in, out, err)
		},
		func() error {
			in, out, err := schemas[RepoStatusInput, RepoStatusOutput]()
			return add(ToolRepoStatus, descRepoStatus, in, out, err)
		},
		func() error {
			in, out, err := schemas[ImpactPreviewInput, ImpactPreviewOutput]()
			return add(ToolImpactPreview, descImpactPreview, in, out, err)
		},
	} {
		if err := f(); err != nil {
			return nil, err
		}
	}
	return specs, nil
}

func schemas[In, Out any]() (*jsonschema.Schema, *jsonschema.Schema, error) {
	in, err := jsonschema.For[In](nil)
	if err != nil {
		return nil, nil, err
	}
	out, err := jsonschema.For[Out](nil)
	return in, out, err
}

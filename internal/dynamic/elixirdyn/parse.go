package elixirdyn

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/tree"
)

// parseScript validates each (name, base, head) triple using Elixir's own Code.string_to_quoted/2,
// rejects syntax errors and forbidden AST nodes (macros/quote/protocols), and prints def/defp line spans.
const parseScript = `
defmodule BgraphExParseCheck do
  @forbidden [:defmacro, :defmacrop, :defguard, :defguardp, :quote, :unquote, :unquote_splicing, :defprotocol, :defimpl, :defoverridable, :defdelegate]

  def run(args) do
    args
    |> Enum.chunk_every(3)
    |> Enum.each(fn [name, base_path, head_path] ->
      case {check(base_path), check(head_path)} do
        {{:error, msg}, _} ->
          IO.puts("ERR #{name}: does not parse at the base (#{msg})")
        {_, {:error, msg}} ->
          IO.puts("ERR #{name}: does not parse at the head (#{msg})")
        {{:ok, bdefs}, {:ok, hdefs}} ->
          IO.puts("OK #{name}|#{Enum.join(bdefs, ",")}|#{Enum.join(hdefs, ",")}")
      end
    end)
  end

  defp check(path) do
    src = File.read!(path)
    case Code.string_to_quoted(src, token_metadata: true, columns: true) do
      {:error, {_meta, msg, tok}} ->
        {:error, "#{inspect(msg)} #{inspect(tok)}"}
      {:ok, ast} ->
        {_ast, {bad, defs}} =
          Macro.prewalk(ast, {nil, []}, fn
            {op, meta, _args} = node, {nil, acc} when op in @forbidden ->
              ln = Keyword.get(meta, :line, 0)
              {node, {"forbidden AST construct #{op} at line #{ln}", acc}}
            {op, meta, [_head, kw]} = node, {nil, acc} when op in [:def, :defp] and is_list(kw) ->
              start_ln = Keyword.get(meta, :line, 0)
              end_ln =
                case Keyword.get(meta, :end) do
                  e when is_list(e) -> Keyword.get(e, :line, start_ln)
                  _ -> start_ln
                end
              {node, {nil, ["#{start_ln}-#{end_ln}" | acc]}}
            node, state ->
              {node, state}
          end)
        if bad != nil do
          {:error, bad}
        else
          {:ok, Enum.reverse(defs)}
        end
    end
  end
end

BgraphExParseCheck.run(System.argv())
`

// ParseFile is one changed Elixir source file whose changes BodyGuard accepted.
type ParseFile struct {
	Path       string
	Base, Head []byte
}

// ParseFiles returns the files ParseCheck must verify with the Elixir parser (every KindLines file).
func ParseFiles(changed []Changed, base, head tree.Tree) ([]ParseFile, string) {
	var out []ParseFile
	for _, c := range changed {
		if c.Kind != KindLines {
			continue
		}
		b, err1 := base.Read(c.Path)
		h, err2 := head.Read(c.Path)
		if err1 != nil || err2 != nil {
			return nil, c.Path + ": cannot read both versions"
		}
		out = append(out, ParseFile{Path: c.Path, Base: b, Head: h})
	}
	return out, ""
}

// ParseCheck runs a single batched `elixir -e <parseScript> -- <name> <base> <head>...` invocation
// to verify that base and head parse cleanly with Elixir's real Code.string_to_quoted/2 parser and
// that its def/defp spans agree with BodyGuard's structural view. Returns "" when all pass.
func ParseCheck(ctx context.Context, elixirExe string, files []ParseFile) string {
	if len(files) == 0 {
		return ""
	}
	dir, err := os.MkdirTemp("", "bgraph-exparse-")
	if err != nil {
		return "cannot parse-check changed Elixir files: " + err.Error()
	}
	defer os.RemoveAll(dir)

	args := []string{"-e", parseScript, "--"}
	for i, f := range files {
		b := filepath.Join(dir, fmt.Sprintf("%d-base.ex", i))
		h := filepath.Join(dir, fmt.Sprintf("%d-head.ex", i))
		if os.WriteFile(b, f.Base, 0o600) != nil || os.WriteFile(h, f.Head, 0o600) != nil {
			return "cannot parse-check changed Elixir files: cannot write temporary files"
		}
		args = append(args, f.Path, b, h)
	}

	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(pctx, elixirExe, args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Sprintf("cannot parse-check changed Elixir files with %s: %v %s", elixirExe, err, strings.TrimSpace(errb.String()))
	}

	ok := 0
	for _, l := range strings.Split(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "ERR "):
			return strings.TrimPrefix(l, "ERR ")
		case strings.HasPrefix(l, "OK "):
			parts := strings.Split(strings.TrimPrefix(l, "OK "), "|")
			if ok >= len(files) || len(parts) != 3 || parts[0] != files[ok].Path {
				return "unexpected output of the Elixir parse check: " + l
			}
			f := files[ok]
			if !sameDefs(f.Base, parts[1]) || !sameDefs(f.Head, parts[2]) {
				return f.Path + ": the guard's view of def/defp spans differs from Elixir's AST: its block structure cannot be trusted"
			}
			ok++
		}
	}
	if ok != len(files) {
		return fmt.Sprintf("parse-checking changed Elixir files gave %d results for %d files", ok, len(files))
	}
	return ""
}

// sameDefs reports whether the def/defp spans reported by Elixir's Code.string_to_quoted/2 match BodyGuard's parsed defs.
func sameDefs(src []byte, exDefs string) bool {
	pf, why := parseElixirStructure(src)
	if why != "" {
		return false
	}
	left := map[[2]int]int{}
	if exDefs != "" {
		for _, d := range strings.Split(exDefs, ",") {
			a, b, ok := strings.Cut(d, "-")
			x, err1 := strconv.Atoi(a)
			y, err2 := strconv.Atoi(b)
			if !ok || err1 != nil || err2 != nil {
				return false
			}
			left[[2]int{x, y}]++
		}
	}
	take := func(k [2]int) bool {
		if left[k] == 0 {
			return false
		}
		left[k]--
		return true
	}
	for _, d := range pf.defs {
		if !d.inline {
			if !take([2]int{d.from, d.to}) {
				return false
			}
			continue
		}
		// Single-line `, do: expr`: Elixir's token_metadata has start line equal to d.from.
		found := false
		for k, n := range left {
			if n > 0 && k[0] == d.from {
				found = take(k)
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, n := range left {
		if n != 0 {
			return false
		}
	}
	return true
}

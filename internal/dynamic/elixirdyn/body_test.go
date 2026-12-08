package elixirdyn

import (
	"strings"
	"testing"
)

func TestBodyGuardAcceptsDefAndDefpBodyEdits(t *testing.T) {
	base := `defmodule Math do
  @moduledoc "pure math"
  def add(a, b) do
    a + b
  end

  defp mul(a, b) do
    a * b
  end

  def sub(a, b), do: a - b
end
`
	// 1. Same-line body edit in defp mul.
	head := strings.Replace(base, "a * b", "a * b + 0", 1)
	spans, shift, first, why := BodyGuard("lib/math.ex", []byte(base), []byte(head))
	if why != "" {
		t.Fatalf("unexpected refusal: %s", why)
	}
	if shift || first != 0 {
		t.Fatalf("expected no shift, got shift=%v first=%d", shift, first)
	}
	if len(spans) != 1 || spans[0].What != "defp mul" || spans[0].From != 7 || spans[0].To != 9 {
		t.Fatalf("spans = %+v, want [{7 9 defp mul}]", spans)
	}

	// 2. Multi-line body edit in def add triggers line shift at base line 4.
	headShift := strings.Replace(base, "    a + b\n", "    x = a + b\n    x\n", 1)
	spans, shift, first, why = BodyGuard("lib/math.ex", []byte(base), []byte(headShift))
	if why != "" {
		t.Fatalf("unexpected refusal on multi-line body edit: %s", why)
	}
	if !shift || first != 4 {
		t.Fatalf("expected shift at line 4, got shift=%v first=%d", shift, first)
	}
	if len(spans) != 1 || spans[0].What != "def add" {
		t.Fatalf("spans = %+v", spans)
	}

	// 3. Single-line `, do:` body edit in def sub.
	headInline := strings.Replace(base, "a - b", "a - b + 0", 1)
	spans, shift, _, why = BodyGuard("lib/math.ex", []byte(base), []byte(headInline))
	if why != "" || shift || len(spans) != 1 || spans[0].What != "def sub" || spans[0].From != 11 {
		t.Fatalf("inline edit: spans=%+v shift=%v why=%q", spans, shift, why)
	}

	// 4. Same-line comment edit inside body: accepted with 0 changed spans and no shift.
	headComment := strings.Replace(base, "a + b", "a + b # ok", 1)
	spans, shift, _, why = BodyGuard("lib/math.ex", []byte(base), []byte(headComment))
	if why != "" || shift || len(spans) != 0 {
		t.Fatalf("comment-only edit: spans=%+v shift=%v why=%q", spans, shift, why)
	}
}

func TestBodyGuardFaultInjectionRefusals(t *testing.T) {
	base := `defmodule Demo do
  @timeout 5000
  defstruct [:name, :age]

  def greet(u) when is_map(u) do
    u.name
  end

  def add(a, b \\ 0) do
    a + b
  end
end
`
	cases := map[string]struct {
		base, head string
	}{
		"defmacro in file": {
			base: "defmodule M do\n  defmacro foo(x) do\n    quote do: unquote(x)\n  end\n  def bar(x) do\n    x\n  end\nend\n",
			head: "defmodule M do\n  defmacro foo(x) do\n    quote do: unquote(x)\n  end\n  def bar(x) do\n    x + 1\n  end\nend\n",
		},
		"quote in file": {
			base: "defmodule M do\n  def ast(x) do\n    quote do: x\n  end\nend\n",
			head: "defmodule M do\n  def ast(x) do\n    quote do: x + 1\n  end\nend\n",
		},
		"__using__ callback": {
			base: "defmodule M do\n  def __using__(_opts) do\n    :ok\n  end\nend\n",
			head: "defmodule M do\n  def __using__(_opts) do\n    :error\n  end\nend\n",
		},
		"@attr edit": {
			base: base,
			head: strings.Replace(base, "@timeout 5000", "@timeout 9000", 1),
		},
		"@external_resource": {
			base: "defmodule M do\n  @external_resource \"priv/x.txt\"\n  def f do\n    1\n  end\nend\n",
			head: "defmodule M do\n  @external_resource \"priv/x.txt\"\n  def f do\n    2\n  end\nend\n",
		},
		"@before_compile": {
			base: "defmodule M do\n  @before_compile Hooks\n  def f do\n    1\n  end\nend\n",
			head: "defmodule M do\n  @before_compile Hooks\n  def f do\n    2\n  end\nend\n",
		},
		"defprotocol": {
			base: "defprotocol P do\n  def run(x)\nend\n",
			head: "defprotocol P do\n  def run(x)\n  def stop(x)\nend\n",
		},
		"defimpl": {
			base: "defimpl String.Chars, for: Demo do\n  def to_string(d) do\n    d.name\n  end\nend\n",
			head: "defimpl String.Chars, for: Demo do\n  def to_string(d) do\n    d.name <> \"!\"\n  end\nend\n",
		},
		"defstruct edit": {
			base: base,
			head: strings.Replace(base, "defstruct [:name, :age]", "defstruct [:name, :age, :role]", 1),
		},
		"signature change": {
			base: base,
			head: strings.Replace(base, "def add(a, b \\\\ 0)", "def add(a, b \\\\ 1)", 1),
		},
		"when guard change": {
			base: base,
			head: strings.Replace(base, "when is_map(u)", "when is_struct(u)", 1),
		},
		"new clause added": {
			base: base,
			head: strings.Replace(base, "  def add(a, b \\\\ 0) do", "  def add(0, 0), do: 0\n  def add(a, b \\\\ 0) do", 1),
		},
		"unobserved File IO introduced": {
			base: base,
			head: strings.Replace(base, "    a + b", "    File.read!(\"a.txt\")\n    a + b", 1),
		},
		"unobserved System IO introduced": {
			base: base,
			head: strings.Replace(base, "    a + b", "    System.cmd(\"echo\", [\"hi\"])\n    a + b", 1),
		},
		"unobserved Port IO introduced": {
			base: base,
			head: strings.Replace(base, "    a + b", "    Port.open({:spawn, \"ls\"}, [])\n    a + b", 1),
		},
		"unobserved :os IO introduced": {
			base: base,
			head: strings.Replace(base, "    a + b", "    :os.cmd(~c\"id\")\n    a + b", 1),
		},
		"nested def inside body": {
			base: "defmodule M do\n  def f do\n    1\n  end\nend\n",
			head: "defmodule M do\n  def f do\n    def g, do: 2\n  end\nend\n",
		},
		"unbalanced end": {
			base: base,
			head: strings.Replace(base, "    a + b\n  end", "    a + b", 1),
		},
		"unterminated string": {
			base: base,
			head: strings.Replace(base, "u.name", "\"unterminated", 1),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, _, why := BodyGuard("lib/demo.ex", []byte(tc.base), []byte(tc.head))
			if why == "" {
				t.Fatalf("case %q: BodyGuard accepted forbidden edit", name)
			}
		})
	}
}

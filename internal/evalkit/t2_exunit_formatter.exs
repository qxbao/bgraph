# ExUnit formatter used by bgraph-eval's Elixir T2 oracle (internal/evalkit/t2elixir.go). It is required into the VM before Mix
# starts (`elixir -r <this file> -S mix test --formatter ExUnit.CLIFormatter --formatter BgraphEval.Formatter`) and appends one
# tab-separated line per finished test (T), per finished module (M) and per finished suite (S) to $BGRAPH_EVAL_RESULTS.
defmodule BgraphEval.Formatter do
  @moduledoc false
  use GenServer

  @impl true
  def init(_opts), do: {:ok, System.fetch_env!("BGRAPH_EVAL_RESULTS")}

  @impl true
  def handle_cast({:test_finished, %ExUnit.Test{} = test}, path) do
    status =
      case test.state do
        nil -> "passed"
        {:failed, _} -> "failed"
        {:invalid, _} -> "failed"
        {:skipped, _} -> "skipped"
        {:excluded, _} -> "skipped"
        _ -> "other"
      end

    emit(path, ["T", status, to_string(test.tags[:file] || ""), inspect(test.name)])
    {:noreply, path}
  end

  def handle_cast({:module_finished, %ExUnit.TestModule{} = mod}, path) do
    status =
      case mod.state do
        {:failed, _} -> "failed"
        _ -> "ok"
      end

    emit(path, ["M", status, to_string(Map.get(mod, :file) || ""), inspect(mod.name)])
    {:noreply, path}
  end

  def handle_cast({:suite_finished, _}, path) do
    emit(path, ["S", "done", "", ""])
    {:noreply, path}
  end

  def handle_cast(_event, path), do: {:noreply, path}

  defp emit(path, fields) do
    line = fields |> Enum.map(&String.replace(&1, ["\t", "\n"], " ")) |> Enum.join("\t")
    File.write!(path, line <> "\n", [:append])
  end
end

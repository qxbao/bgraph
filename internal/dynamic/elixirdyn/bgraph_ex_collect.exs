# bgraph Elixir BEAM :cover dynamic collector (elixir-cover-1).
# Runs one isolated ExUnit test file with OTP :cover, :code.all_loaded/0, and :erlang.trace/3
# (external OS port / command detection) and writes a JSON report to BGRAPH_EX_OUT.

defmodule BgraphExCollector do
  @collector_id "elixir-cover-1"

  def main do
    out_path = System.fetch_env!("BGRAPH_EX_OUT")
    root = Path.expand(System.fetch_env!("BGRAPH_EX_ROOT"))
    test_file = System.fetch_env!("BGRAPH_EX_TEST_FILE")
    nonce = System.get_env("BGRAPH_EX_NONCE") || ""

    {another_cover, cover_ok} = start_cover()
    compile_errors = if cover_ok, do: cover_compile_beams(root), else: []

    tracer = start_port_tracer()
    :erlang.trace(:all, true, [:procs, :ports])

    extra_args =
      case System.argv() do
        [_ | rest] -> rest
        _ -> []
      end

    {passed, ran, failed, skipped, run_err} = run_exunit_file(test_file, extra_args)

    :erlang.trace(:all, false, [:procs, :ports])
    ports_opened = stop_port_tracer(tracer)

    {line_cov, loaded_sources, unmapped} =
      if cover_ok do
        collect_coverage_and_loaded(root)
      else
        {%{}, collect_loaded_sources(root), []}
      end

    if cover_ok do
      try do
        :cover.stop()
      catch
        _, _ -> :ok
      end
    end

    incomplete =
      compile_errors ++
        if(run_err != nil, do: [run_err], else: [])

    report = %{
      "collector" => @collector_id,
      "nonce" => nonce,
      "passed" => passed,
      "tests_ran" => ran,
      "tests_failed" => failed,
      "tests_skipped" => skipped,
      "another_cover" => another_cover,
      "ports_opened" => ports_opened,
      "loaded_sources" => loaded_sources,
      "unmapped_modules" => unmapped,
      "line_cov" => line_cov,
      "incomplete" => incomplete
    }

    File.mkdir_p!(Path.dirname(out_path))
    File.write!(out_path, encode_json(report))

    if passed and run_err == nil do
      System.halt(0)
    else
      System.halt(1)
    end
  end

  defp start_cover do
    case :cover.start() do
      {:ok, _pid} -> {false, true}
      {:error, {:already_started, _pid}} -> {true, false}
      {:error, _reason} -> {false, false}
    end
  end

  defp cover_compile_beams(root) do
    dirs = beam_dirs(root)

    Enum.flat_map(dirs, fn dir ->
      case :cover.compile_beam_directory(String.to_charlist(dir)) do
        {:error, reason} ->
          ["cover compile_beam_directory #{dir}: #{inspect(reason)}"]

        results when is_list(results) ->
          Enum.flat_map(results, fn
            {:ok, _mod} -> []
            {:error, {reason, file}} -> ["cover compile #{file}: #{inspect(reason)}"]
            {:error, reason} -> ["cover compile #{dir}: #{inspect(reason)}"]
          end)
      end
    end)
  end

  defp beam_dirs(root) do
    base =
      if Code.ensure_loaded?(Mix.Project) do
        paths = [Mix.Project.compile_path()]
        build = Mix.Project.build_path()
        lib_dir = Path.join(build, "lib")

        extra =
          case File.ls(lib_dir) do
            {:ok, apps} ->
              Enum.map(apps, fn a -> Path.join([lib_dir, a, "ebin"]) end)

            _ ->
              []
          end

        paths ++ extra
      else
        []
      end

    base
    |> Enum.uniq()
    |> Enum.filter(fn d ->
      File.dir?(d) and repo_beam_dir?(d, root)
    end)
  end

  defp repo_beam_dir?(dir, root) do
    case File.ls(dir) do
      {:ok, files} ->
        Enum.any?(files, fn f ->
          String.ends_with?(f, ".beam") and beam_from_repo?(Path.join(dir, f), root)
        end)

      _ ->
        false
    end
  end

  defp beam_from_repo?(beam_path, root) do
    case :beam_lib.chunks(String.to_charlist(beam_path), [:compile_info]) do
      {:ok, {_mod, [compile_info: info]}} ->
        case Keyword.get(info, :source) do
          src when is_list(src) ->
            abs = Path.expand(List.to_string(src))
            String.starts_with?(abs, root <> "/")

          _ ->
            false
        end

      _ ->
        false
    end
  end

  defp start_port_tracer do
    spawn(fn -> port_tracer_loop([]) end)
  end

  defp port_tracer_loop(acc) do
    receive do
      {:trace, _pid, :open, _port, driver} ->
        acc =
          if external_port_driver?(driver) do
            [format_driver(driver) | acc]
          else
            acc
          end

        port_tracer_loop(acc)

      {:stop, caller} ->
        send(caller, {:ports, acc |> Enum.reverse() |> Enum.uniq()})

      _other ->
        port_tracer_loop(acc)
    end
  end

  defp stop_port_tracer(pid) do
    send(pid, {:stop, self()})

    receive do
      {:ports, ports} -> ports
    after
      2_000 -> []
    end
  end

  defp external_port_driver?(driver) do
    s = format_driver(driver)
    not (s in ["efile", "ram_file", "tcp_inet", "udp_inet", "sctp_inet", "tty_sl", "fd", "inet_gethost", "zlib", "crypto"])
  end

  defp format_driver(driver) when is_atom(driver), do: Atom.to_string(driver)
  defp format_driver(driver) when is_list(driver), do: List.to_string(driver)
  defp format_driver(driver), do: inspect(driver)

  defp run_exunit_file(test_file, extra_args) do
    try do
      if Code.ensure_loaded?(Mix.Task) do
        Mix.Task.run("app.start", [])
      end

      ExUnit.configure(autorun: false)

      helper = Path.join(Path.dirname(test_file), "test_helper.exs")
      top_helper = "test/test_helper.exs"

      cond do
        File.regular?(top_helper) -> Code.require_file(top_helper)
        File.regular?(helper) -> Code.require_file(helper)
        true -> ExUnit.start(autorun: false)
      end

      case apply_exunit_args(extra_args) do
        :ok ->
          ExUnit.configure(autorun: false)
          Code.require_file(test_file)
          res = ExUnit.run()
          total = Map.get(res, :total, 0)
          failures = Map.get(res, :failures, 0)
          skipped = Map.get(res, :skipped, 0)
          excluded = Map.get(res, :excluded, 0)
          ran = max(0, total - excluded)
          {failures == 0 and ran > 0, ran, failures, skipped, nil}

        {:error, msg} ->
          {false, 0, 1, 0, msg}
      end
    rescue
      e ->
        {false, 0, 1, 0, Exception.format(:error, e, __STACKTRACE__)}
    catch
      kind, reason ->
        {false, 0, 1, 0, "#{kind}: #{inspect(reason)}"}
    end
  end

  defp apply_exunit_args([]), do: :ok

  defp apply_exunit_args(args) do
    strict = [
      include: :keep,
      exclude: :keep,
      only: :keep,
      trace: :boolean,
      color: :boolean,
      slowest: :integer,
      max_failures: :integer,
      max_cases: :integer,
      seed: :integer,
      formatter: :keep,
      timeout: :integer,
      warnings_as_errors: :boolean
    ]

    case OptionParser.parse(args, strict: strict) do
      {parsed, [], []} ->
        cfg = ExUnit.configuration()
        only_vals = parsed |> Keyword.get_values(:only) |> Enum.map(&parse_exunit_tag/1)
        inc_vals = parsed |> Keyword.get_values(:include) |> Enum.map(&parse_exunit_tag/1)
        exc_vals = parsed |> Keyword.get_values(:exclude) |> Enum.map(&parse_exunit_tag/1)

        opts = [autorun: false]

        opts =
          cond do
            only_vals != [] ->
              # Matches Mix.Tasks.Test: --only excludes :test and includes the specified tags (+ any --include).
              opts ++ [exclude: [:test] ++ exc_vals, include: only_vals ++ inc_vals]

            inc_vals != [] or exc_vals != [] ->
              cur_inc = Keyword.get(cfg, :include, [])
              cur_exc = Keyword.get(cfg, :exclude, [])
              opts ++ [include: cur_inc ++ inc_vals, exclude: cur_exc ++ exc_vals]

            true ->
              opts
          end

        opts =
          Enum.reduce([:trace, :max_failures, :max_cases, :seed, :timeout], opts, fn k, acc ->
            case Keyword.fetch(parsed, k) do
              {:ok, v} -> Keyword.put(acc, k, v)
              :error -> acc
            end
          end)

        ExUnit.configure(opts)
        :ok

      {_parsed, rest, invalid} ->
        {:error, "unsupported mix test args: #{inspect({rest, invalid})}"}
    end
  end

  defp parse_exunit_tag(str) do
    case String.split(str, ":", parts: 2) do
      [k] ->
        String.to_atom(k)

      [k, "true"] ->
        {String.to_atom(k), true}

      [k, "false"] ->
        {String.to_atom(k), false}

      [k, v] ->
        {String.to_atom(k), v}
    end
  end

  defp collect_coverage_and_loaded(root) do
    covered_mods = :cover.modules()

    {cov_map, unmapped} =
      Enum.reduce(covered_mods, {%{}, []}, fn mod, {acc, unm} ->
        src = module_source(mod)

        case :cover.analyse(mod, :calls, :line) do
          {:ok, lines} ->
            cond do
              src == nil ->
                {acc, [inspect(mod) | unm]}

              String.starts_with?(src, root <> "/") ->
                per_file = Map.get(acc, src, %{})

                per_file =
                  Enum.reduce(lines, per_file, fn
                    {{_m, ln}, cnt}, m when is_integer(ln) and ln > 0 and is_integer(cnt) ->
                      Map.update(m, ln, cnt, &(&1 + cnt))

                    _, m ->
                      m
                  end)

                {Map.put(acc, src, per_file), unm}

              true ->
                {acc, unm}
            end

          {:error, _} ->
            {acc, unm}
        end
      end)

    line_cov_json =
      Map.new(cov_map, fn {src, ln_map} ->
        pairs =
          ln_map
          |> Enum.sort_by(fn {ln, _} -> ln end)
          |> Enum.map(fn {ln, cnt} -> [ln, cnt] end)

        {src, pairs}
      end)

    loaded = collect_loaded_sources(root)
    {line_cov_json, loaded, Enum.uniq(Enum.reverse(unmapped))}
  end

  defp collect_loaded_sources(root) do
    :code.all_loaded()
    |> Enum.map(fn {mod, _file} -> module_source(mod) end)
    |> Enum.filter(fn src -> is_binary(src) and String.starts_with?(src, root <> "/") end)
    |> Enum.uniq()
    |> Enum.sort()
  end

  defp module_source(mod) do
    try do
      info = mod.module_info(:compile)

      case Keyword.get(info, :source) do
        src when is_list(src) -> Path.expand(List.to_string(src))
        _ -> nil
      end
    catch
      _, _ -> nil
    end
  end

  # Minimal self-contained JSON encoder (works on all Elixir/OTP versions without external deps).
  defp encode_json(nil), do: "null"
  defp encode_json(true), do: "true"
  defp encode_json(false), do: "false"
  defp encode_json(n) when is_integer(n), do: Integer.to_string(n)
  defp encode_json(s) when is_binary(s), do: "\"" <> escape_json_str(s) <> "\""

  defp encode_json(list) when is_list(list) do
    "[" <> Enum.map_join(list, ",", &encode_json/1) <> "]"
  end

  defp encode_json(map) when is_map(map) do
    entries =
      map
      |> Enum.sort_by(fn {k, _} -> to_string(k) end)
      |> Enum.map_join(",", fn {k, v} -> encode_json(to_string(k)) <> ":" <> encode_json(v) end)

    "{" <> entries <> "}"
  end

  defp escape_json_str(s) do
    s
    |> String.replace("\\", "\\\\")
    |> String.replace("\"", "\\\"")
    |> String.replace("\n", "\\n")
    |> String.replace("\r", "\\r")
    |> String.replace("\t", "\\t")
  end
end

BgraphExCollector.main()

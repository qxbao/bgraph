# Shared helpers for the real-toolchain smoke checks (.github/workflows/verify.yml). Sourced by .github/verify/<eco>.sh after
# it sets ECO (job label) and SAMPLE (a txtar file under .github/verify/samples).
#
# A sample txtar holds the base tree under `base/`, one overlay per scenario under `<scenario>/` and the expectations of a
# scenario in a `<scenario>.want` section, one per line:
#
#   scope graph|module|full|none   the selection scope
#   select UNIT / noselect UNIT     UNIT is (not) in tests
#   narrowed UNIT / nonarrowed UNIT UNIT is (not) in narrowed (dynamic layer)
#   kept UNIT NAME                  UNIT runs with a class filter that includes NAME
#   nowiden                         no widening
#   command TEXT                    some printed command contains TEXT
#   commands N                      exactly N commands
#
# Failures are counted rather than fatal, so one run reports every mismatch; finish() writes the job summary and sets the
# exit code.

set -euo pipefail

VERIFY_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
BGRAPH=${BGRAPH:-bgraph}
WORK=${VERIFY_WORK:-${RUNNER_TEMP:-/tmp}/bgraph-verify-$ECO}
if command -v cygpath >/dev/null 2>&1; then WORK=$(cygpath -u "$WORK"); fi
REPO= STATE= OUT= TAG=
FAILS=0
CHECKS=0
NOTES=()

export GIT_AUTHOR_NAME=bgraph-verify GIT_AUTHOR_EMAIL=verify@example.invalid
export GIT_COMMITTER_NAME=bgraph-verify GIT_COMMITTER_EMAIL=verify@example.invalid

group() { echo "::group::$*"; }
endgroup() { echo "::endgroup::"; }

ok() {
	CHECKS=$((CHECKS + 1))
	echo "ok   - [${TAG:-$ECO}] $*"
}

bad() {
	CHECKS=$((CHECKS + 1))
	FAILS=$((FAILS + 1))
	echo "::error title=verify $ECO::[${TAG:-$ECO}] $*"
	NOTES+=("[${TAG:-$ECO}] $*")
}

# check DESC CMD...: run CMD, count it as a passed or failed check.
check() {
	local desc=$1
	shift
	if "$@" >/dev/null; then ok "$desc"; else bad "$desc"; fi
}

# txtar_extract FILE PREFIX DEST: write every section named PREFIX/<path> to DEST/<path>.
txtar_extract() {
	awk -v pre="$2/" -v dest="$3" '
		/^-- .+ --$/ {
			if (out != "") close(out)
			name = substr($0, 4, length($0) - 6)
			out = ""
			if (index(name, pre) == 1) {
				out = dest "/" substr(name, length(pre) + 1)
				dir = out
				sub(/\/[^\/]*$/, "", dir)
				system("mkdir -p \"" dir "\"")
				printf "" > out
			}
			next
		}
		out != "" { print > out }
	' "$1"
}

# txtar_section FILE NAME: print the section named exactly NAME.
txtar_section() {
	awk -v want="$2" '
		/^-- .+ --$/ { on = (substr($0, 4, length($0) - 6) == want); next }
		on { print }
	' "$1"
}

# new_repo: a fresh git repository at $REPO holding the base tree of $SAMPLE on branch main (not committed yet).
new_repo() {
	TAG=$(basename "$SAMPLE" .txtar)
	REPO=$WORK/$TAG/repo STATE=$WORK/$TAG/state OUT=$WORK/$TAG/out
	rm -rf "${WORK:?}/$TAG"
	mkdir -p "$REPO" "$STATE" "$OUT"
	git init -q -b main "$REPO"
	git -C "$REPO" config core.autocrlf false
	txtar_extract "$SAMPLE" base "$REPO"
}

commit_base() {
	git -C "$REPO" add -A
	git -C "$REPO" commit -q -m base
	git -C "$REPO" status --porcelain >"$OUT/dirty"
	if [ -s "$OUT/dirty" ]; then
		bad "working tree not clean after the base commit: $(tr '\n' ' ' <"$OUT/dirty")"
	fi
}

# apply SCENARIO: reset the working tree to the base commit (keeping ignored build output) and write the overlay.
apply() {
	git -C "$REPO" checkout -q -- .
	git -C "$REPO" clean -fdq
	# Build tools that judge staleness by mtime in whole seconds (mix 1.15 in the Elixir job) would miss an edit made in the second of
	# the previous run's compile and run the stale build: write the scenario's files in a later second.
	sleep 1
	txtar_extract "$SAMPLE" "$1" "$REPO"
	echo "changed files for $1:"
	git -C "$REPO" status --porcelain
}

# select_json NAME [bgraph flags...]: write $OUT/NAME.sel.json (affected) and $OUT/NAME.plan.json (command).
select_json() {
	local name=$1
	shift
	"$BGRAPH" affected --root "$REPO" --state-dir "$STATE" --base main --json "$@" >"$OUT/$name.sel.json"
	"$BGRAPH" command --root "$REPO" --state-dir "$STATE" --base main --json "$@" >"$OUT/$name.plan.json"
	echo "--- affected"
	jq -c '{scope, changed, tests: [.tests[]? | {unit, runner, widened, dynamic, class_filter, classes}], widening: [.widening[]? | {reason, path}], warnings: [.warnings[]? | {reason, detail}], narrowed: [.narrowed[]? | {unit, reason}]}' "$OUT/$name.sel.json"
	echo "--- commands"
	jq -r '.commands[]?.shell' "$OUT/$name.plan.json"
}

# want NAME SCENARIO: check $OUT/NAME.{sel,plan}.json against the SCENARIO.want section of $SAMPLE.
want() {
	local name=$1 sc=$2 sel="$OUT/$1.sel.json" plan="$OUT/$1.plan.json" kw arg rest
	local lines
	lines=$(txtar_section "$SAMPLE" "$sc.want")
	if [ -z "$lines" ]; then
		bad "$sc: no $sc.want section in $(basename "$SAMPLE")"
		return
	fi
	while read -r kw arg rest; do
		case "$kw" in
		'' | '#'*) continue ;;
		scope) check "$sc: scope $arg" jq -e --arg a "$arg" '.scope == $a' "$sel" ;;
		select) check "$sc: select $arg" jq -e --arg a "$arg" '[.tests[]?.unit] | index($a) != null' "$sel" ;;
		noselect) check "$sc: noselect $arg" jq -e --arg a "$arg" '[.tests[]?.unit] | index($a) == null' "$sel" ;;
		narrowed) check "$sc: narrowed $arg" jq -e --arg a "$arg" '[.narrowed[]?.unit] | index($a) != null' "$sel" ;;
		nonarrowed) check "$sc: nonarrowed $arg" jq -e --arg a "$arg" '[.narrowed[]?.unit] | index($a) == null' "$sel" ;;
		kept) check "$sc: kept $arg $rest" jq -e --arg a "$arg" --arg n "$rest" \
			'[.tests[]? | select(.unit == $a and .class_filter == true) | .classes[]?] | index($n) != null' "$sel" ;;
		nowiden) check "$sc: nowiden" jq -e '(.widening // []) | length == 0' "$sel" ;;
		command) check "$sc: command ~ '$arg${rest:+ $rest}'" jq -e --arg a "$arg${rest:+ $rest}" \
			'[.commands[]?.shell | contains($a)] | any' "$plan" ;;
		commands) check "$sc: $arg commands" jq -e --argjson a "$arg" '(.commands // []) | length == $a' "$plan" ;;
		*) bad "$sc: unknown want line: $kw $arg $rest" ;;
		esac
	done <<<"$lines"
}

# with_timeout CMD...: run CMD under `timeout` ($VERIFY_CMD_TIMEOUT seconds, default 900) when the platform has one, so a
# command stuck on a download or a prompt fails its check instead of running into the job timeout.
with_timeout() {
	local t=${VERIFY_CMD_TIMEOUT:-900}
	if command -v timeout >/dev/null 2>&1; then
		timeout "$t" "$@"
	elif command -v gtimeout >/dev/null 2>&1; then
		gtimeout "$t" "$@"
	else
		"$@"
	fi
}

# warm_up LABEL CMD...: run CMD in $REPO until it succeeds (5 attempts, growing pauses) so that toolchain and dependency
# downloads, which public repositories sometimes rate-limit (HTTP 429), happen before the checked commands run.
warm_up() {
	local label=$1 i
	shift
	for i in 1 2 3 4 5; do
		if (cd "$REPO" && with_timeout "$@" </dev/null); then
			return 0
		fi
		echo "::warning::$label: warm-up attempt $i failed; retrying in $((i * 30))s"
		sleep $((i * 30))
	done
	bad "$label: warm-up failed after 5 attempts (toolchain or dependency download)"
	return 1
}

# run_plan NAME pass|fail: run every command of $OUT/NAME.plan.json from the repository root. pass: all must succeed;
# fail: at least one must fail (fault injection).
run_plan() {
	local name=$1 expect=$2 n=0 failed=0 line
	local -a shells=()
	while IFS= read -r line; do shells+=("$line"); done < <(jq -r '.commands[]?.shell' "$OUT/$name.plan.json")
	if [ "${#shells[@]}" -eq 0 ]; then
		bad "$name: no command to run"
		return
	fi
	for line in "${shells[@]}"; do
		n=$((n + 1))
		group "$name: run [$n/${#shells[@]}] $line"
		if (cd "$REPO" && with_timeout bash -c "$line" </dev/null); then
			echo "exit 0"
		else
			echo "exit $?"
			failed=$((failed + 1))
		fi
		endgroup
	done
	case "$expect" in
	pass) if [ "$failed" -eq 0 ]; then ok "$name: ${#shells[@]} command(s) pass"; else bad "$name: $failed of ${#shells[@]} command(s) failed"; fi ;;
	fail) if [ "$failed" -gt 0 ]; then ok "$name: the injected fault fails $failed command(s)"; else bad "$name: the injected fault was not caught by the selected commands"; fi ;;
	esac
}

# scenario SC [bgraph flags...]: apply SC, check SC.want, run the commands (they must pass).
scenario() {
	local sc=$1
	shift
	group "scenario $sc: select"
	apply "$sc"
	select_json "$sc" "$@"
	endgroup
	want "$sc" "$sc"
	run_plan "$sc" pass
}

# fault SC [bgraph flags...]: apply SC (a fault in code the kept tests execute), check SC.want, run the commands: one must fail.
fault() {
	local sc=$1
	shift
	group "fault $sc: select"
	apply "$sc"
	select_json "$sc" "$@"
	endgroup
	want "$sc" "$sc"
	run_plan "$sc" fail
}

# record_dyn ECO [flags...]: record ECO at the base commit; every unit must be recorded complete and passing, and every record
# usable at HEAD.
record_dyn() {
	local eco=$1
	shift
	apply none
	group "record --eco $eco"
	if "$BGRAPH" record --root "$REPO" --state-dir "$STATE" --eco "$eco" --json "$@" >"$OUT/record.json"; then
		ok "record --eco $eco exits 0"
	else
		bad "record --eco $eco exited $?"
	fi
	jq . "$OUT/record.json" || true
	endgroup
	check "record: units recorded" jq -e '.recorded > 0' "$OUT/record.json"
	check "record: every record complete and passing" jq -e '.incomplete == 0 and .failed == 0 and .complete == .recorded' "$OUT/record.json"
	group "dynamic status --eco $eco"
	"$BGRAPH" dynamic status --root "$REPO" --state-dir "$STATE" --eco "$eco" --json "$@" >"$OUT/status.json" || true
	jq . "$OUT/status.json" || true
	endgroup
	check "dynamic status: every record usable at HEAD" \
		jq -e '(.usable_unknown | not) and .records > 0 and .usable == .records' "$OUT/status.json"
}

# finish: write the job summary and exit non-zero on any failed check.
finish() {
	local status="pass" icon="✅"
	if [ "$FAILS" -gt 0 ]; then status="FAIL"; icon="❌"; fi
	echo "$ECO: $status ($((CHECKS - FAILS))/$CHECKS checks)"
	if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
		{
			echo "### $icon $ECO: $status ($((CHECKS - FAILS))/$CHECKS checks)"
			if [ -n "${TOOLCHAIN:-}" ]; then echo "Toolchain: \`$TOOLCHAIN\`"; fi
			local n
			for n in "${NOTES[@]+"${NOTES[@]}"}"; do echo "- $n"; done
		} >>"$GITHUB_STEP_SUMMARY"
	fi
	[ "$FAILS" -eq 0 ]
}

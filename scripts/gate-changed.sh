#!/usr/bin/env bash
# Delivery check for one change: vet and race-test every package the change can affect, in all
# modules of go.work, plus every test that reads files outside its own package.
#
#   HIVE_GATE_BASE=<commit>      compare the working tree with this commit (default: merge base with origin/main)
#
# Scope: a changed file selects the package that contains it, and every package whose code or tests
# depend on that package. A change to go.mod, go.sum or go.work selects everything. Any change selects
# the root package: its tests check the documents and the public API against the whole module, and
# their inputs (other packages' sources, README, docs) are not in the import graph. Results may come
# from the Go test cache, so a rerun of unchanged code is cheap; `make test` is the uncached run. The
# timeout is `make test`'s: package postgres takes 1-3 minutes with -race, more on a busy machine.
set -euo pipefail
cd "$(dirname "$0")/.."

# In a Claude session the whole check takes one test slot, like azex-server's make targets; the go
# commands below then run inside it. The delivery gate and wt integrate already hold one.
if [ "${CLAUDECODE:-}" = 1 ] && [ -z "${TEST_SLOT_HELD:-}" ]; then
	exec test-slot run --label "ledger gate-changed" -- bash scripts/gate-changed.sh "$@"
fi

MODULE=github.com/azex-ai/ledger
PATTERNS=(./... ./chains/evm/... ./anchors/r2/... ./anchors/r2/internal/s3test/...)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/ledger-gate.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

base=${HIVE_GATE_BASE:-$(git merge-base origin/main HEAD)}

# "<package> <dependency> <dependency> ..." for every package and test binary.
go list -e -test -deps -f '{{if .Module}}{{if .Module.Main}}{{.ImportPath}} {{join .Deps " "}}{{end}}{{end}}' \
	"${PATTERNS[@]}" >"$tmp/deps"
go list -e -f '{{.ImportPath}}' "${PATTERNS[@]}" | sort -u >"$tmp/packages"

# scope <commit> <out file>: packages affected by the changes since <commit>, uncommitted ones included.
scope() {
	local file dir
	: >"$tmp/seeds"
	git diff --no-renames --name-only "$1" -- >"$tmp/files"
	git ls-files --others --exclude-standard >>"$tmp/files"
	while IFS= read -r file; do
		case $file in
		go.mod | go.sum | go.work | go.work.sum | */go.mod | */go.sum)
			cp "$tmp/packages" "$2"
			return
			;;
		*/testdata/*) dir=${file%%/testdata/*} ;;
		*/*) dir=${file%/*} ;;
		*) dir=. ;;
		esac
		if [[ $file == *.go && $file != */testdata/* ]]; then
			# also when the package is gone: whatever still imports it is selected below
			[ "$dir" = . ] && echo "$MODULE" || echo "$MODULE/$dir"
			continue
		fi
		while [ "$dir" != . ] && ! grep -qxF "$MODULE/$dir" "$tmp/packages"; do
			[[ $dir == */* ]] && dir=${dir%/*} || dir=.
		done
		[ "$dir" = . ] || echo "$MODULE/$dir"
	done <"$tmp/files" >"$tmp/seeds"
	[ -s "$tmp/files" ] && echo "$MODULE" >>"$tmp/seeds"
	awk 'NR == FNR { seed[$1]; next }
		{ for (i = 1; i <= NF; i++) if ($i in seed) { sub(/\.test$/, "", $1); print $1; next } }' \
		"$tmp/seeds" "$tmp/deps" | sort -u | comm -12 - "$tmp/packages" >"$2"
}

scope "$base" "$tmp/run"
packages=()
while IFS= read -r p; do packages+=("$p"); done <"$tmp/run"

# In the other packages, tests that read files outside their package (documents, workflows, other
# packages' sources) do not follow the import graph either. They are found here rather than listed:
# every test file that names a parent directory or walks a tree, and every test file of the same
# directory that calls a helper declared in one of those. "<package directory> <test name>"; a file
# without tests selects its whole package.
git ls-files -z --cached --others --exclude-standard -- '*/*_test.go' |
	while IFS= read -r -d '' file; do
		# a deleted file may still be in the index
		if [ -e "$file" ]; then echo "$file"; fi
	done >"$tmp/testfiles"
while IFS= read -r file; do
	if grep -qE '"\.\.[/"]|WalkDir\(|filepath\.(Glob|Walk)\(|os\.(Getwd|DirFS)\(|runtime\.Caller\(' "$file"; then echo "$file"; fi
done <"$tmp/testfiles" >"$tmp/reading"
while :; do
	while IFS= read -r file; do
		sed -nE "s#^func ([a-z][A-Za-z0-9_]*)[[(].*#${file%/*} \1#p" "$file"
	done <"$tmp/reading" | sort -u >"$tmp/helpers"
	while IFS= read -r file; do
		calls=$(awk -v d="${file%/*}" '$1 == d { printf "%s%s", sep, $2; sep = "|" }' "$tmp/helpers")
		if [ -n "$calls" ] && grep -qE "(^|[^A-Za-z0-9_.])($calls)[[(]" "$file"; then echo "$file"; fi
	done <"$tmp/testfiles" | sort -u - "$tmp/reading" >"$tmp/more"
	cmp -s <(sort -u "$tmp/reading") "$tmp/more" && break
	cp "$tmp/more" "$tmp/reading"
done
while IFS= read -r file; do
	names=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*/\1/p' "$file")
	for name in ${names:-Test}; do echo "${file%/*} $name"; done
done <"$tmp/reading" | sort -u >"$tmp/readers"

status=0
echo "gate-changed: base ${base:0:12}, ${#packages[@]} package(s)" >&2
echo "gate-budget: 1800" # read by the delivery gate, whose default limit is 600 s, too short on a busy machine
if [ ${#packages[@]} -gt 0 ]; then
	printf '  %s\n' "${packages[@]}" >&2
	go vet "${packages[@]}"
	go test -race -timeout=15m "${packages[@]}" || status=1
fi
while IFS= read -r dir; do
	p=$MODULE/$dir
	grep -qxF "$p" "$tmp/run" && continue # the whole package ran above
	run=$(awk -v d="$dir" '$1 == d { printf "%s%s", sep, ($2 == "Test" ? ".*" : $2); sep = "|" }' "$tmp/readers")
	go test -timeout=15m -run "^($run)\$" "$p" || status=1
done < <(cut -d' ' -f1 "$tmp/readers" | sort -u)

# Tests that ask git (last release tag, sources at a commit) get an answer the test cache cannot see.
# They run once more with that state in the environment; gitCommand (root package) reads the variable,
# which puts it into the cache key.
if [ ${#packages[@]} -gt 0 ]; then
	tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null) || tag=
	LEDGER_TEST_GIT_STATE="$(git rev-parse HEAD) $tag $(git rev-parse -q --verify "$tag^{commit}" || true) $(git merge-base HEAD origin/main 2>/dev/null || true)" \
		go test -race -timeout=15m -run '^(TestAPISurface_BreakingChangesAreDocumented|TestChangelogListsBreakingGoAPIChanges)$' "$MODULE" || status=1
fi

# Same cleanup and exit rule as `make test`.
go run ./internal/pgtestenv/pgtestclean || status=1
exit $status

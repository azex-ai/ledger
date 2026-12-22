#!/usr/bin/env bash
# Delivery check for one change: vet and race-test every package the change can affect, in all
# modules of go.work, plus every test that reads files outside its own package.
#
#   HIVE_GATE_BASE=<commit>      compare the working tree with this commit (default: merge base with origin/main)
#
# Scope: a changed file selects the package that contains it, and every package whose code or tests
# depend on that package. A change to go.mod, go.sum or go.work selects everything. Results may come
# from the Go test cache, so the flags are the ones of a hand-typed `go test -race <package>` (the
# timeout comes from GOFLAGS); `make test` is the uncached run.
set -euo pipefail
cd "$(dirname "$0")/.."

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
	awk 'NR == FNR { seed[$1]; next }
		{ for (i = 1; i <= NF; i++) if ($i in seed) { sub(/\.test$/, "", $1); print $1; next } }' \
		"$tmp/seeds" "$tmp/deps" | sort -u | comm -12 - "$tmp/packages" >"$2"
}

scope "$base" "$tmp/run"
packages=()
while IFS= read -r p; do packages+=("$p"); done <"$tmp/run"

# Tests that read files outside their package (documents, workflows, other packages' sources) do not
# follow the import graph. They are found here rather than listed, so a new one cannot be forgotten.
# "<package directory> <test name>"; a helper file without tests selects its whole package.
git ls-files -z -- '*_test.go' |
	xargs -0 grep -lE '"\.\./|WalkDir\(|filepath\.Glob\(|os\.ReadFile\("[A-Z]' |
	while IFS= read -r file; do
		[[ $file == */* ]] && dir=${file%/*} || dir=.
		names=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*/\1/p' "$file")
		for name in ${names:-Test}; do echo "$dir $name"; done
	done | sort -u >"$tmp/readers"

status=0
echo "gate-changed: base ${base:0:12}, ${#packages[@]} package(s)" >&2
if [ ${#packages[@]} -gt 0 ]; then
	printf '  %s\n' "${packages[@]}" >&2
	go vet "${packages[@]}"
	go test -race "${packages[@]}" || status=1
fi
while IFS= read -r dir; do
	[ "$dir" = . ] && p=$MODULE || p=$MODULE/$dir
	grep -qxF "$p" "$tmp/run" && continue # the whole package ran above
	run=$(awk -v d="$dir" '$1 == d { printf "%s%s", sep, ($2 == "Test" ? ".*" : $2); sep = "|" }' "$tmp/readers")
	go test -run "^($run)\$" "$p" || status=1
done < <(cut -d' ' -f1 "$tmp/readers" | sort -u)

# Same cleanup and exit rule as `make test`.
go run ./internal/pgtestenv/pgtestclean || status=1
exit $status

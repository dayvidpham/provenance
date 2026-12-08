#!/bin/sh
# Run complete tagged suites for packages whose file set changes under provenance_testhooks.
set -eu

tmp=$(mktemp -d "${TMPDIR:-/tmp}/provenance-testhooks.XXXXXXXX")
cleanup() {
	rm -f "$tmp/default.log" "$tmp/tagged.log" \
		"$tmp/default.files.raw" "$tmp/tagged.files.raw" \
		"$tmp/default.files" "$tmp/tagged.files" \
		"$tmp/added.files" "$tmp/excluded.files" "$tmp/packages"
	rmdir "$tmp"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

export CGO_ENABLED=1
format='{{ $p := .ImportPath }}{{ range .GoFiles }}{{ printf "%s\tgo\t%s\n" $p . }}{{ end }}{{ range .TestGoFiles }}{{ printf "%s\ttest\t%s\n" $p . }}{{ end }}{{ range .XTestGoFiles }}{{ printf "%s\txtest\t%s\n" $p . }}{{ end }}'
if ! go list -f "$format" ./... >"$tmp/default.log" 2>&1; then
	cat "$tmp/default.log" >&2
	echo "Failed to list default package files; tagged gate did not run." >&2
	exit 1
fi
if ! go list -tags provenance_testhooks -f "$format" ./... >"$tmp/tagged.log" 2>&1; then
	cat "$tmp/tagged.log" >&2
	echo "Failed to list tagged package files; tagged gate did not run." >&2
	exit 1
fi

parse_files() {
	if ! awk -F '\t' '
		NF != 3 || $1 == "" || ($2 != "go" && $2 != "test" && $2 != "xtest") || $3 == "" {
			exit 1
		}
		{ print }
	' "$1" >"$2.raw"; then
		return 1
	fi
	if [ ! -s "$2.raw" ]; then
		return 1
	fi
	LC_ALL=C sort -u "$2.raw" >"$2"
}

if ! parse_files "$tmp/default.log" "$tmp/default.files"; then
	echo "Default package-file listing could not be parsed; tagged gate did not run." >&2
	exit 1
fi
if ! parse_files "$tmp/tagged.log" "$tmp/tagged.files"; then
	echo "Tagged package-file listing could not be parsed; tagged gate did not run." >&2
	exit 1
fi

# Compare package and file pairs in both directions across GoFiles, TestGoFiles,
# and XTestGoFiles: a tagged build can add or exclude production or test files,
# altering existing tests or subtests without introducing a new top-level name.
LC_ALL=C comm -13 "$tmp/default.files" "$tmp/tagged.files" >"$tmp/added.files"
LC_ALL=C comm -23 "$tmp/default.files" "$tmp/tagged.files" >"$tmp/excluded.files"
if [ ! -s "$tmp/added.files" ] && [ ! -s "$tmp/excluded.files" ]; then
	echo "No packages affected by provenance_testhooks were discovered; tagged gate cannot succeed." >&2
	exit 1
fi

if [ -s "$tmp/added.files" ]; then
	echo "Discovered files added by provenance_testhooks:"
	cat "$tmp/added.files"
fi
if [ -s "$tmp/excluded.files" ]; then
	echo "Discovered files excluded by provenance_testhooks:"
	cat "$tmp/excluded.files"
fi

{
	cut -f 1 "$tmp/added.files"
	cut -f 1 "$tmp/excluded.files"
} | LC_ALL=C sort -u >"$tmp/packages"
if [ ! -s "$tmp/packages" ]; then
	echo "No affected packages could be extracted; tagged gate did not run." >&2
	exit 1
fi

echo "Running complete tagged race suites for:"
cat "$tmp/packages"
while IFS= read -r package; do
	go test -race -shuffle=on -fullpath -timeout=20m -tags provenance_testhooks \
		"$package"
done <"$tmp/packages"

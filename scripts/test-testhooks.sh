#!/bin/sh
# Run only tests added by the provenance_testhooks build tag, per package.
set -eu

tmp=$(mktemp -d "${TMPDIR:-/tmp}/provenance-testhooks.XXXXXXXX")
cleanup() {
	rm -f "$tmp/default.log" "$tmp/tagged.log" "$tmp/default.tests" \
		"$tmp/tagged.tests" "$tmp/only.tests" "$tmp/packages"
	rmdir "$tmp"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

export CGO_ENABLED=1
if ! go test -race -shuffle=on -fullpath -timeout=20m -list '^Test' ./... >"$tmp/default.log" 2>&1; then
	cat "$tmp/default.log" >&2
	echo "Failed to list default tests; tagged gate did not run." >&2
	exit 1
fi
if ! go test -race -shuffle=on -fullpath -timeout=20m -tags provenance_testhooks -list '^Test' ./... >"$tmp/tagged.log" 2>&1; then
	cat "$tmp/tagged.log" >&2
	echo "Failed to list tagged tests; tagged gate did not run." >&2
	exit 1
fi

# go test prints each package's test names immediately before its "ok" line.
# Associate names with that package before comparing, so identical test names
# in different packages cannot hide one another.
list_tests() {
	awk '
		/^Test[[:alnum:]_]*$/ { tests[++n] = $0; next }
		/^ok[[:space:]]/ {
			for (i = 1; i <= n; i++) print $2 "\t" tests[i]
			n = 0
		}
	' "$1" | LC_ALL=C sort -u >"$2"
}
list_tests "$tmp/default.log" "$tmp/default.tests"
list_tests "$tmp/tagged.log" "$tmp/tagged.tests"
if [ ! -s "$tmp/default.tests" ] || [ ! -s "$tmp/tagged.tests" ]; then
	echo "Test listing could not be parsed; tagged gate did not run." >&2
	exit 1
fi
LC_ALL=C comm -13 "$tmp/default.tests" "$tmp/tagged.tests" >"$tmp/only.tests"
if [ ! -s "$tmp/only.tests" ]; then
	echo "No tag-only tests were discovered; tagged gate cannot succeed." >&2
	exit 1
fi

echo "Discovered provenance_testhooks-only tests:"
cat "$tmp/only.tests"
awk -F '\t' '
	$1 != package {
		if (package != "") print package, names
		package = $1; names = $2; next
	}
	{ names = names "|" $2 }
	END { if (package != "") print package, names }
' "$tmp/only.tests" >"$tmp/packages"
while read -r package names; do
	go test -race -shuffle=on -fullpath -timeout=20m -tags provenance_testhooks \
		-v -run "^($names)$" "$package"
done <"$tmp/packages"

.PHONY: build fmt lint test test-testhooks test-local test-id-format-builder clean

build: fmt lint test
	CGO_ENABLED=0 go build ./...

fmt:
	gofmt -w .

lint:
	go vet ./...
	ast-grep scan --config sgconfig.yml --globs '!vendor/**' --globs '!worktree/**' .

# One authoritative race suite, matching flake.nix and TESTING.md. There is no
# non-race wave: running the suite twice covers no extra configuration. No
# invocation specifies -count, -p, or -parallel. CGO_ENABLED=0 is build-only.
test: test-testhooks
	CGO_ENABLED=1 go test -race -shuffle=on -fullpath -timeout=20m ./...

# These public test-hook regressions are excluded from the default build.
# Keep the explicit set in sync with the provenance_testhooks-tagged tests.
test-testhooks:
	CGO_ENABLED=1 go test -race -shuffle=on -fullpath -timeout=20m -tags provenance_testhooks -run '^(TestBorrowedActivationPublicCancelDuringContendedAttempt|TestFusedFenceAfterAdmission)$$' .

# Focused local iteration under the same race-only policy. Narrow with PKG/RUN
# rather than by dropping -race, e.g.
#   make test-local PKG=./internal/sqlite RUN='^TestPool'
# A focused diagnostic does not replace `make test`.
PKG ?= ./...
RUN ?= .
test-local:
	CGO_ENABLED=1 go test -race -shuffle=on -fullpath -timeout=20m -run '$(RUN)' $(PKG)

# The previous-writer builder is a deliberately separate module. URI migration
# release evidence requires this additional gate; root ./... cannot discover it.
test-id-format-builder:
	cd testdata/id-format/builder && go mod verify
	cd testdata/id-format/builder && CGO_ENABLED=1 go test -race -shuffle=on -fullpath -timeout=20m ./...

clean:
	rm -rf bin/

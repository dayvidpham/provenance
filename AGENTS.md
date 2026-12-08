# Agent Instructions

This project uses **bd** (beads) for issue tracking. Run `bd onboard` to get started.

For the domain model and PROV-O/PROV-DM alignment, see [CONCEPTS.md](CONCEPTS.md).
For test architecture, fixture rules, SQLite lifecycle rules, and performance
measurement, see [TESTING.md](TESTING.md).
Before changing test fixtures, scheduling, or CI flags, read the measured
[test-performance regression traps](docs/test-performance.md#regression-traps-what-made-the-suite-roughly-four-times-slower).

## Worktrees

Develop every change in a dedicated worktree and branch, never directly on a
long-lived checkout. Naming and placement follow the shared
[`../AGENTS.md`](../AGENTS.md): `<repo>-<issue>--<type>--<description>` under the
repository's `worktree/` directory.

A worktree is temporary. Once its branch is merged into upstream, clean it up in
the same session that verifies the merge, from the repository that owns it:

```bash
git fetch origin
# merged: either the branch is an ancestor of the integration branch, or (for a
# squash/rebase merge) its commits are only patch-equivalent to it.
git merge-base --is-ancestor "$BRANCH" origin/main

# Any output here is unlanded work: stop and report it.
git -C "$WORKTREE" status --porcelain

git worktree remove "$WORKTREE"
git branch -d "$BRANCH"
git push origin --delete "$BRANCH"   # merged remote branches only
git worktree prune                    # drop registrations whose dirs are gone
```

Rules:

- Remove only merged, clean worktrees. Uncommitted or untracked changes are
  work: report them.
- Never force-delete a worktree or branch. Do not use
  `git worktree remove --force` and do not use `git branch -D`. Let the
  non-forcing command refuse instead.
- If any removal or deletion fails — dirty checkout, unmerged branch, detached
  `HEAD`, submodule, protected ref, permissions — stop and raise the exact
  command and error to the user. Do not escalate to a force variant, a
  different deletion mechanism, or a filesystem delete.
- `git branch -d` compares against the current `HEAD`. In a base checkout that
  is detached at an older release, it may refuse a branch that is in fact
  merged. Confirm with `git branch --merged <integration>`, then report the
  failure and wait for the user to approve a forced delete; do not run it
  yourself.
- Never delete an unmerged branch without explicit user approval. When an
  abandoned branch is approved for deletion, record its tip SHA in tracker
  evidence first; the branch may be the only reference.
- Delete a remote branch under the same approval rule as any push. A merged
  branch is safe to delete; an unmerged one is not, regardless of age.
- A worktree whose git metadata is gone cannot be removed with
  `git worktree remove`, and must not be removed with `rm -rf`. Move it aside or
  ask.
- Leave long-lived checkouts (`main`, `develop`) and any worktree that hosts
  unmerged nested worktrees in place.
- Cleanup does not replace landing evidence: record the merge and cleanup in the
  tracker before the worktree is gone.

## Quality Gates

- Every test invocation — local, focused, CI-readiness, and landing — uses the
  race detector under `CGO_ENABLED=1`. There is no separate non-race wave.
- The authoritative full-suite gate is
  `CGO_ENABLED=1 go test -race -shuffle=on -fullpath -timeout=20m ./...`.
- Run `make test-testhooks` as well to discover packages whose file set
  (`GoFiles`, `TestGoFiles`, `XTestGoFiles`) differs under
  `provenance_testhooks` (files added or excluded) and run their full tagged
  race suites. These package suites intentionally run twice across the two
  gates (accepted duplicate-suite cost).
- Use `-run` to narrow scope during iteration; the flags above are otherwise
  unchanged.
- Synchronization primitives are permitted. Each new production primitive must
  justify the invariant it protects, why explicit pool ownership, a SQLite
  transaction, a channel, an atomic, or another primitive is insufficient, and
  any hot-path performance claim must have evidence and race-detector coverage.
  Process-local synchronization must not replace SQLite transaction ownership
  for persistent invariants.
- Never pass `-count`. Repeated execution is not evidence of correctness:
  determinism must be argued from synchronization structure, not sampled by
  re-running. Equivalently, never wrap a test in a shell loop to hunt flakes.
- `-cpu` selects `GOMAXPROCS` values and reruns once per listed value; `-p`
  limits concurrently built/tested packages; `-parallel` limits tests that call
  `t.Parallel`.
- CI intentionally leaves `-cpu`, `-p`, and `-parallel` unset so Go uses the
  runner's available processors and default concurrency.
- Verify pure-Go/static compatibility with `CGO_ENABLED=0 go build ./...`.
  **CGO-disabled mode is build-only:** a CGO0 test run is redundant and is not a
  supported gate. Never run any `go test` command with `CGO_ENABLED=0`, with or
  without `-race`.
- Run `go vet ./...` and `ast-grep scan --config sgconfig.yml --globs '!vendor/**' --globs '!worktree/**' .`; the latter
  rejects production `time.Sleep`, keeping local contention waits in SQLite's
  `busy_timeout=5000` and durable retries in DBOS.
  The single sanctioned exception is `internal/sqlite` schema activation, which
  bounds one operation in a 30s outer budget whose per-attempt wait is still
  `busy_timeout` (it must, because `BEGIN IMMEDIATE` now holds the write lock
  across the O(journal) integrity and replay probes, so concurrent openers
  serialise past one 5s window). Do not extend it to storage operations; DBOS
  step options own durable retry. See TESTING.md, "Waiting and retries".
- Run `nix flake check --no-build` for the Nix evaluation gate.
- There is no supported CGO-disabled test or race mode. Do not interpret the
  CGO-disabled build gate as permission to run a package, focused, full, or
  race test with `CGO_ENABLED=0`.

## Quick Reference

```bash
bd ready              # Find available work
bd show <id>          # View issue details
bd update <id> --claim  # Claim work atomically
bd close <id>         # Complete work
bd sync               # Sync with git
```

## Non-Interactive Shell Commands

**ALWAYS use non-interactive flags** with file operations to avoid hanging on confirmation prompts.

Shell commands like `cp`, `mv`, and `rm` may be aliased to include `-i` (interactive) mode on some systems, causing the agent to hang indefinitely waiting for y/n input.

**Use these forms instead:**
```bash
# Force overwrite without prompting
cp -f source dest           # NOT: cp source dest
mv -f source dest           # NOT: mv source dest
rm -f file                  # NOT: rm file

# For recursive operations
rm -rf directory            # NOT: rm -r directory
cp -rf source dest          # NOT: cp -r source dest
```

**Other commands that may prompt:**
- `scp` - use `-o BatchMode=yes` for non-interactive
- `ssh` - use `-o BatchMode=yes` to fail instead of prompting
- `apt-get` - use `-y` flag
- `brew` - use `HOMEBREW_NO_AUTO_UPDATE=1` env var

<!-- BEGIN BEADS INTEGRATION -->
## Issue Tracking with bd (beads)

**IMPORTANT**: This project uses **bd (beads)** for ALL issue tracking. Do NOT use markdown TODOs, task lists, or other tracking methods.

### Why bd?

- Dependency-aware: Track blockers and relationships between issues
- Git-friendly: Auto-syncs to JSONL for version control
- Agent-optimized: JSON output, ready work detection, discovered-from links
- Prevents duplicate tracking systems and confusion

### Quick Start

**Check for ready work:**

```bash
bd ready --json
```

**Create new issues:**

```bash
bd create "Issue title" --description="Detailed context" -t bug|feature|task -p 0-4 --json
bd create "Issue title" --description="What this issue is about" -p 1 --deps discovered-from:bd-123 --json
```

**Claim and update:**

```bash
bd update <id> --claim --json
bd update bd-42 --priority 1 --json
```

**Complete work:**

```bash
bd close bd-42 --reason "Completed" --json
```

### Issue Types

- `bug` - Something broken
- `feature` - New functionality
- `task` - Work item (tests, docs, refactoring)
- `epic` - Large feature with subtasks
- `chore` - Maintenance (dependencies, tooling)

### Priorities

- `0` - Critical (security, data loss, broken builds)
- `1` - High (major features, important bugs)
- `2` - Medium (default, nice-to-have)
- `3` - Low (polish, optimization)
- `4` - Backlog (future ideas)

### Workflow for AI Agents

1. **Check ready work**: `bd ready` shows unblocked issues
2. **Claim your task atomically**: `bd update <id> --claim`
3. **Work on it**: Implement, test, document
4. **Discover new work?** Create linked issue:
   - `bd create "Found bug" --description="Details about what was found" -p 1 --deps discovered-from:<parent-id>`
5. **Complete**: `bd close <id> --reason "Done"`

### Auto-Sync

bd automatically syncs with git:

- Exports to `.beads/issues.jsonl` after changes (5s debounce)
- Imports from JSONL when newer (e.g., after `git pull`)
- No manual export/import needed!

### Important Rules

- ✅ Use bd for ALL task tracking
- ✅ Always use `--json` flag for programmatic use
- ✅ Link discovered work with `discovered-from` dependencies
- ✅ Check `bd ready` before asking "what should I work on?"
- ❌ Do NOT create markdown TODO lists
- ❌ Do NOT use external issue trackers
- ❌ Do NOT duplicate tracking systems

For more details, see README.md and docs/QUICKSTART.md.

<!-- END BEADS INTEGRATION -->

## Landing the Plane (Session Completion)

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create issues for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **PUSH TO REMOTE** - This is MANDATORY:
   ```bash
   git pull --rebase
   bd sync
   git push
   git status  # MUST show "up to date with origin"
   ```
5. **Clean up** - Clear stashes, prune remote branches
6. **Verify** - All changes committed AND pushed
7. **Hand off** - Provide context for next session

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds
- NEVER stop before pushing - that leaves work stranded locally
- NEVER say "ready to push when you are" - YOU must push
- If push fails, resolve and retry until it succeeds

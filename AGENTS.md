# AGENTS.md — LXD Agent Instructions

LXD is a modern, secure system container and virtual machine manager written in Go.
Module: `github.com/canonical/lxd`.

## Prerequisites

LXD requires the Go version listed in `doc/requirements.md` or higher and is only tested with the Golang compiler.
- CGO native dependencies (dqlite, liblxc). Fetch them once with:

  ```bash
  make deps
  ```

  This builds the native libraries under `$(go env GOPATH)/deps` (or `vendor/` in a
  release tarball). Set the environment variables printed by `make env` if you build
  outside of `make`.

- The `client` (lxc CLI) and some test binaries build without CGO and have no native deps.

## Repository layout

```
.githooks/      Git hooks (enable: git config core.hooksPath .githooks)
lxd/            Main daemon
lxc/            Client CLI
lxd-agent/      VM guest agent
client/         Go client library
shared/         Code shared across components
test/
  suites/       Integration test suites (bash)
  snap/         Snap integration test scripts (run directly)
  local-snap.sh Snap integration test runner (sourced by test/snap/* scripts)
  lint/         Lint scripts
  includes/
    snap-helpers.sh  Shared snap integration test helpers
doc/            Sphinx documentation
```

### Auto-generated files — do not edit manually

Update these via the listed `make` target instead of editing by hand:

| File | Command |
|------|---------|
| `lxd/metadata/configuration.json`, `doc/metadata.txt` | `make update-metadata` |
| `lxd/auth/entitlements_generated.go`, `lxd/auth/drivers/openfga_model.openfga` | `make update-auth` |
| `go.mod`, `go.sum`, `tools/go.mod`, `tools/go.sum` | `make update-gomod` |
| `doc/rest-api.yaml` | `make update-api` |

## Build

```bash
# CGO-free client only (no native deps needed)
make client

# Full daemon (requires CGO deps)
make lxd

# Everything
make
```

## Validate before committing

Run these in order. Each must pass before moving to the next.

```bash
# 1. Static analysis (golangci-lint, errortype, zerolint, generated-file checks)
make static-analysis

# 2. Unit tests
make check-unit

# 3. Full build
make
```

`make static-analysis` may regenerate output (e.g. `doc/rest-api.yaml`, generated DB code,
auth entitlements, metadata docs) and errors out if that leaves an uncommitted diff; it
never prompts or commits on its own (stdin is closed for the checks it runs), so it's safe
to run from an agent session. If it reports drift, re-run `make update-api`,
`make update-auth`, `make update-metadata`, or `make update-schema` (whichever produced the
file in question) to regenerate it, then stop and leave the diff for a human to review and
commit, unless it fixes an earlier commit (see Commit format); these four targets never
call git themselves. Do not run an individual `check-*` target (e.g. `make check-api`) or
`scripts/check-and-commit.sh` directly, and do not run other `update-*` targets like
`update-gomod`, `update-golangci`, or `update-godeps` as a substitute; unlike the four
above, those call `check-and-commit.sh` directly and will prompt interactively to commit,
which hangs an agent session with no one to answer.

`make static-analysis` requires network access (it installs/updates golangci-lint,
errortype, zerolint, goimports, and go-swagger at versions pinned in `tools/go.mod`).
If you don't have network access, skip it and rely on the style rules below plus
`make check-unit` and `make` — a maintainer or CI will run the full
`make static-analysis` before merge.

## Integration tests

Integration tests require root, a running LXD daemon, and (for some suites) MicroCeph /
MicroOVN. See `test/README.md` for full setup instructions.

```bash
# Run a specific suite
sudo ./test/main.sh <suite-name>

# Run a snap integration suite
sudo -E ./test/snap/cgroup latest/edge
```

## Backporting from `main`

Check the affected caller at the target revision, even when the cherry-pick applies cleanly. Read the target's `go.mod`, `Makefile`, and `snap/snapcraft.yaml` for dependency versions.

- **Command cancellation.** On 5.x, `shared.RunCommandContext` accepts the caller's context. When adapting `shared.RunCommand(ctx, ...)`, preserve that context so cancellation reaches the child process.
- **Authorization scope.** In `lxd/instances_get.go`, 5.21 and later can filter individual instances. The 5.0 and 4.0 all-projects handlers filter projects. Check which object the caller is authorized to see.
- **Filesystem confinement.** For an `os.Root` change on 4.0, check whether `shared/osroot` exists at the target revision and supports the operation. Preserve the caller's symlink behavior and keep the directory handle open through the operation.
- **Migration protocols.** Check which messages both peers exchange under the negotiated features. For example, 4.0 supports Btrfs migration headers but lacks the refresh reply gated by `BTRFSFeatureSubvolumeUUIDs` in `lxd/storage/drivers/driver_btrfs_volumes.go`. Assess header and reply changes separately.
- **One-time upgrade patches.** Match the stage in `lxd/patches.go` to its `patchesApply` call in `lxd/daemon.go`. The 5.0 backport that repaired mounts on running containers needed `patchPostInstancesLoaded` so the repair ran after the daemon loaded the instances.
- **Regression test registration.** Register new shell suite functions where the target's default run will execute them. On 4.0, 5.0, and 5.21, follow the `run_test` entries in `test/main.sh`. On 6 and `main`, use `test/includes/test-groups.sh`.

## Key conventions

### Commit format

See [`COMMITS.md`](COMMITS.md) for the full commit prefix table, message wrapping, and signing requirements.

- Never add a `Signed-off-by` line or sign a commit.
- At the start of a session, ask the user whether to commit changes as you go. Commit only if the user says yes. Otherwise leave changes uncommitted for a human to review.
- When committing, make logical commits with meaningful messages that follow the prefix table and wrapping rules in `COMMITS.md`. Commit with `git commit --no-gpg-sign`.
- While committing, when a later change completes or fixes an earlier commit, fold it in with `git commit --fixup=<sha>` followed by `GIT_SEQUENCE_EDITOR=true git rebase --no-gpg-sign -i --autosquash <base>`, where `<base>` is for example `upstream/main`. If the approach changed, reword the affected messages so they describe the final diff.
- You may rewrite a commit a human has adopted, including one already on a pull request, but only if the rewrite drops its `gpgsig` and `Signed-off-by` lines. Every commit the rewrite recreates, including commits after the one you edited, must end up with neither header. A human then adopts and signs the rewritten commits and sends them with a forced push (`git push --force-with-lease`).
- A forced push is the expected way to fix a commit already sent to a PR. Do not avoid a rewrite because the commit was pushed, and do not add a commit on top to correct it.
- Generated-file drift from `make static-analysis` stays uncommitted for a human, as described under Validate before committing, unless it fixes an issue in an earlier commit. In that case, fold it into that commit with the fixup and autosquash steps above, even if the user did not say yes at session start.
- Never run `git push`, pushing is reserved for a human, after review.
- The `pre-push` hook (`.githooks/pre-push`, enabled with `git config core.hooksPath .githooks`) rejects pushes with unsigned commits, missing sign-offs or leftover `fixup!`, `squash!` and `amend!` commits. Do not work around it. Leave commits unsigned and without sign-off so a human can review, adopt, and sign them.

### Error messages

- Use gerund form: `"Failed connecting to target"` not `"Failed to connect to target"`.
- Use `"cannot"` not `"unable to"` and not contractions (`"does not"` not `"doesn't"`).
- US English spelling throughout (`behavior`, `color`, `initialize`).

### Go code style

- No inline variable declarations inside `if` conditions — assign on a separate line first.
- Prefer early returns to reduce nesting.
- Check `shared/` for existing helpers before implementing utilities from scratch.
  Common helpers include `shared.ParseCert([]byte)` for PEM parsing,
  `shared.CertFingerprint(cert)` for SHA-256 fingerprints, and
  `shared.SplitNTrimSpace(s, sep, n, trim)` for splitting and trimming.

### Additional Go style rules (enforced by `make static-analysis`)

- Use `shared.IsFalse(x)` / `shared.IsTrue(x)` directly — do not write
  `!shared.IsTrue(x)` or `!shared.IsFalse(x)`.
- Always use the parenthesized `import (...)` block, even for a single import
  (except `import "C"` for cgo).
- Do not alias `github.com/canonical/lxd/client` as `lxd` — this collides
  conceptually with the LXD daemon package name.
- Prefer structured logging: `logger.Error("message", logger.Ctx{"key": val})` over
  `logger.Errorf("message: %v", val)` — use the `f`-suffixed variants (`Debugf`,
  `Infof`, `Warnf`, `Errorf`) only when the format string actually contains a `%` verb.
- Add a blank line after a closing `}` of a block before the next statement, unless
  the next line continues the same construct (e.g. `} else {` or another `case`).

### Shell test style

- Use `jq --exit-status` (`jq -e`) when asserting field presence or values.
- For expected command failure: `if cmd_should_fail; then echo "ERROR: ..."; exit 1; fi`
- Avoid `grep -c` for presence/absence checks; use `grep -wF` or exact CSV output instead.
- Use `sub_test "..."` labels to mark meaningful test phases.

## Code review

Use these checks alongside `make static-analysis`, `make check-unit`, and
`make`; `COMMITS.md` remains the source for commit prefixes, wrapping, and signing rules.
Report only findings that require human action. Do not repeat issues already
enforced by static analysis or lint checks; run the relevant check and report
its output instead.

### Go and test quality

- Capitalize the first word of error messages. Preserve the gerund form,
  `cannot`, and US English conventions listed above.
- Prefer short variable declarations when a separate declaration and assignment
  are unnecessary.
- Document exported functions and types, and end doc comments with a period.
- Prefer table-driven unit tests for homogeneous cases. Consider whether new
  tests add enough value to justify their complexity and runtime.
- Read each changed function in full before commenting. Flag added branching in
  already long functions and repeated logic that should be factored out.

### Cluster and network correctness

- Check whether state is local or cluster-wide, and whether operations need
  member targeting or notifications to other members.
- Consider partial failure across members, leader-only assumptions, partitions,
  retries and idempotency, timeouts, TLS or authentication errors, and
  validation of untrusted network input.
- Avoid repeated database queries inside loops or transactions. A write
  transaction holds dqlite's cluster-wide write lock and can block other
  writes.

### API and generated files

- Follow existing API conventions. A database entity with its own ID should
  have its own URL; avoid APIs that recursively create or update multiple
  entities without a strong justification.
- Changes to `shared/api/` may also require updates to `doc/rest-api.yaml` and
  `doc/api-extensions.md`. New configuration keys require `make update-metadata`.
- Never edit generated files directly. Use the `make` targets in the generated
  files table above.

### Choosing integration tests

| Changed area | Suggested test |
|---|---|
| `lxd/cluster/` | `group:cluster` or a `clustering_*` test |
| `lxd/network/` | `group:network` |
| `lxd/storage/` | `group:standalone_storage` or `group:cluster_storage` |
| `lxd/storage/replicator/` | `group:cluster_storage` or `clustering_replicator_*` |
| `lxd/instance/` | `group:instance` |
| `lxd/auth/`, `lxd/identity/` | `auth` |
| `lxc/` | `basic` or the matching subcommand test |
| `shared/` | Search the suites for the affected consumer |

Integration tests require a live environment; report them as follow-ups when
they cannot be run. Do not clean up state after a failed test: preserve it for
inspection and debugging.

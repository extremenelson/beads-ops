# Contributing

Thanks for looking. Three kinds of contribution are especially welcome, in this order. Changes to the `bops` Go code follow the extra rules in §4.

## 1. Harness bindings

A binding is how one coding agent / orchestrator meets `docs/PROCESS.md`. The contract is four points, documented in [`bindings/README.md`](bindings/README.md): session start, claim, handoff note, stop. A new binding is a directory under `bindings/<harness>/` with a `README.md` that says which of the four it covers and how, plus whatever config files the harness needs. Mark anything you haven't run.

## 2. Lint rules

`scripts/bd-lint-claim.sh` is numbered against the workability table in `PROCESS.md` §3.6. A new rule should cite its row (or add one, with the "why it matters" column filled in). Rules that need judgment are `WARN`; rules bd or a regex can decide are `FAIL`. Add a case to the stub test in `scripts/test/` so the row is exercised without a live `bd`.

## 3. Process changes

Open a PR that names the failure the change prevents. "We lost a day because X" is the bar; "it would be cleaner if" usually isn't. Changes that make the process *stricter* need a worked example of the bead that would now be rejected.

## 4. `bops` code

[`SPEC.md`](SPEC.md) is the source of truth; the Go code in [`bops/`](bops/) conforms to it. A change in behavior, output shape or exit semantics changes the SPEC in the same PR. Contract 1 is frozen from the `bops/v0.1.0` tag: removing or renaming a command, argument, output field or outcome needs a new contract number (SPEC §1.9, §11). Adding is fine.

Before you open a PR, from `bops/`:

```bash
gofmt -l .        # must print nothing
go vet ./...
bash ../scripts/test-bops.sh   # unit + golden tests, fake bd, no Dolt needed; go test ./... runs the same tests, slower
go run ./cmd/bops gen docs | diff - ../docs/COMMANDS.md   # CI fails on any diff
sh ../scripts/check-bindings.sh                           # same, for the generated Claude Code and Codex bindings
```

If you use gstack, `/verify` runs the tests for you: [`.gstack/pregate.json`](.gstack/pregate.json) maps every file under `bops/` to the module's packages and runs them through [`scripts/pregate-test.sh`](scripts/pregate-test.sh). Its guards run the gofmt, vet, `COMMANDS.md` and binding checks, and `scripts/test/run.sh` when `scripts/bd-lint-claim.sh` changes. It never runs the real-`bd` suites below, so `/verify` reports CI's `replicas` job as not covered.

- **Changing a command's arguments or outputs** means editing `bops/commands.json`, then regenerating `docs/COMMANDS.md` with `go run ./cmd/bops gen docs > ../docs/COMMANDS.md` and the agent bindings with `go run ./cmd/bops gen cc --out ../bindings/claude-code` `go run ./cmd/bops gen codex --out ../bindings/codex` and `go run ./cmd/bops gen clj --out ../bindings/clojure` (copy each `skills/bops/SKILL.md` to `.claude/skills/bops/` and `.agents/skills/bops/` too; `scripts/check-bindings.sh` has the exact commands). The skill's prose lives in `bops/internal/gen/templates/`; edit it there, never in the generated files. A changed golden file (`go test ./internal/gen -update`) is a contract change and gets reviewed as one.
- **Touching the claim lock, `sync` or `claim`** means running the real-`bd` suites too: `BOPS_INTEGRATION=1 go test -count=1 -timeout 40m ./cmd/bops ./internal/intent` with `bd` 1.3.x on `PATH`. CI runs them on every PR that touches `bops/`, once with raw JSON and once with bd's JSON envelope (`BD_JSON_ENVELOPE=1`, bd 2.0's default). Set that variable locally to run the envelope mode.
- **After your PR merges, rebuild the `bops` you run** with `go install ./cmd/bops` from `bops/` on main, before the sweep or any other command. Nothing rebuilds it for you. `bops version` prints the commit it was built from, and `bops doctor` warns when that predates the last change to `bops/`.
- **Every shipped bug gets a test that fails without the fix** (SPEC §9).
- **Standard library only.** A new module dependency must be justified here, in this section, in the same PR (SPEC §11a). There are none today.
- **A change adds a changelog fragment, not a line in `CHANGELOG.md`.** Write `changelog.d/<bead-id>.md` holding the entry exactly as it should read in the changelog (a `- Fix: ...`, `- Docs: ...` or `- Change: ...` bullet) and leave `CHANGELOG.md` alone: two pull requests that both edit the top of `## Unreleased` conflict, and two that each add a file do not. A second entry from the same bead goes in `changelog.d/<bead-id>-2.md` (or `-<word>`); fragments are assembled sorted by file name, byte by byte, so `<bead-id>-2.md` comes before `<bead-id>.md`. A fragment is LF text with no line starting `#`; the assemble script refuses any other file name, CRLF line endings, a heading line, or a `CHANGELOG.md` with two `## Unreleased` sections, and changes nothing. There is no CI check yet that fragments are assembled before a release. `CHANGELOG.md`'s existing `## Unreleased` entries stay where they are.
- **Releasing.** First run `sh scripts/changelog-assemble.sh` on main. It appends every fragment in `changelog.d/`, sorted by file name, after the entries already under `## Unreleased` in `CHANGELOG.md`, and deletes the fragments; with none it changes nothing, so it is safe to run twice. Commit the result. Then rename `## Unreleased` in `CHANGELOG.md` to `## bops X.Y.Z (contract N) — <date>` on main, then push the tag `bops/vX.Y.Z` (the module is under `bops/`, so the tag carries that prefix). `.github/workflows/bops-release.yml` runs `scripts/release-build.sh` for linux, darwin and windows on amd64 and arm64 and android/arm64, checks that the tag is on main, that `bops version` prints it and that `govulncheck` finds nothing in the binary, attests the archives, and publishes the archives and `checksums.txt` as a GitHub release with that CHANGELOG section as its notes. Both changes to `CHANGELOG.md` go through a pull request like any other. A pushed `bops/v*` tag and a published release cannot be moved, edited or deleted, so fix a bad one with a new version. CI runs the same script on every PR. Run it yourself with `sh scripts/release-build.sh v0.0.0-dev` (writes `dist/`).
- Package boundaries are deliberate: only `internal/bdx` runs `bd`, only `internal/lock` knows refnames, only `internal/forge` knows what a PR is, only `internal/ledger` knows `bd`'s JSON field names. [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) explains why.

## Things that won't be merged

- Copies of `bd` CLI documentation. `bd prime` and `bd --help` are canonical; this repo points at them.
- Edits inside `vendor/`. That tree is upstream's; refresh it by copy and update `SOURCE.md`.
- Harness-specific policy that contradicts `PROCESS.md` without a change to `PROCESS.md`.

## Conventions

- Shell: `bash`, `set -u`, POSIX-friendly where cheap. `shellcheck` clean.
- Docs: Markdown, one sentence per claim, cite the upstream doc or `bd` command a mechanical claim rests on.
- Commits: work tracked by a bead starts the subject with its id (`bops-0g6: refuse release --reason done with no land record`). Other commits use a short prefix: `docs:`, `lint:`, `binding(kestrel):`, `process:`, `chore:`, and `beads:` for a ledger export.
- Branches: `work/<bead-id>` for bead work, `docs/…` or `chore/…` otherwise. Changes land through a PR to `main`.
- Track your own work on this repo in beads, naturally. `bd init` is set up; `bops next` (or `bd ready`) shows what's open.

## License

By contributing you agree your contribution is licensed under the repo's MIT license.

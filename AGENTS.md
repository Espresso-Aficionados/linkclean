# AGENTS.md

What agents and contributors need to know before changing or reviewing code here. The
[README](README.md) and [CONTRIBUTING.md](CONTRIBUTING.md) have the full detail.

## What this is

A Go module, `github.com/Espresso-Aficionados/linkclean`, that removes tracking parameters from
http(s) URLs and unwraps known redirect wrappers. The root package is a pure, offline string
transform. Its rules are Brave's three lists, embedded unmodified from one pinned commit, plus an
overlay maintained here; rules never change at runtime.

| Path | What is in it |
|---|---|
| `.`, `internal/` | The public API (`Clean`, `Explain`, `New`), the embedded rule data, the list compilers, the engine |
| `discordlink` | Finds links in Discord message content by Discord's client grammar; renders cleaned replies |
| `unshorten` | Opt-in short-link resolution: the only package that makes network requests |
| `cmd/linkclean` | The command line. It never uses the network |
| `tools/` | A nested module with no requirements: `rulegen`, `discordharness`, `discordref` (a Node script) |

## Build, test, run

```sh
gofmt -l .                                              # must print nothing
go vet ./... && go test -race ./...                     # root module
go -C tools vet ./... && go -C tools test ./...         # tools module
go run ./cmd/linkclean -check < testdata/golden/negative.txt
go test -run '^TestRules$' -v .                         # the rule gates
go test -run '^$' -fuzz '^FuzzClean$' -fuzztime 2m .    # one fuzz target, as fuzz.yml runs it
go -C tools run ./rulegen <command> -h                  # rulegen, from the repository root
```

- `go.mod` says `go 1.26.0`; CI tests `1.26.x` and `stable`. `rulegen` needs git 2.38 or later.
- Without `LINKCLEAN_BASE_DIR`, the base-relative parts of `TestRules` are skipped with one log line
  each. CONTRIBUTING.md ("Running rulegen locally") has the commands that run every gate as CI does.

## CI and release

`.github/workflows/ci.yml` runs on pull requests and on pushes to `main`:

- `go`: sadbox/ci's `go.yml` on both modules. Per its comment in `ci.yml`: gofmt, go vet,
  `go test -race`, golangci-lint and govulncheck, per Go version, on linux/amd64 and linux/arm64.
- `test (1.26.x)`, `test (stable)`: gofmt, the `-check` run above, the tools module's vet and tests,
  `go vet -tags livenet ./unshorten/...`, and `unshorten`'s attestation tests with inlining off.
- `rules-provenance`, `-schema`, `-compile`, `-counts`, `-risky`, `-golden`: one `TestRules` subtest
  each, against base data written by `rulegen basedir`. Each job fails if its subtest did not run.
- `lint`: sadbox/ci's `lint.yml`. Per its comment: actionlint, zizmor, `gh actions-lock --verify`.

`tools/rulegen/ROUTINE.md` names the two `test` jobs and the six `rules-*` jobs as the eight checks
the review routine reads, and `TestRoutineRequiredChecks` pins that list: a renamed job has to be
renamed there too. `fuzz.yml` is informational, never a required check; its matrix names each fuzz
target with its package. `dep-review.yaml` is the merge gate for Dependabot's pull requests; it
ignores the submodule ones, which `ROUTINE.md` gives to the review routine.

The library is consumed as an ordinary Go module, so a rule update reaches users as a new version.
Tags are `vX.Y.Z` and the release tool has no major bump. Both kinds of release go through
`rulegen release`, which requires a green `ci` push run on the commit it tags:

- **Data release** (`-pr <n>`): always a patch, not listed in `CHANGELOG.md`. It refuses any change
  since the last tag that is not rule data, release-inert, or a `require`-only dependency bump.
- **Manual release** (`-manual -bump minor|patch`): everything else, with a `## vX.Y.Z` section in
  `CHANGELOG.md`. A non-test `.go` file outside `tools/`, an overlay change (other than a
  classification-only one) or a change under `testdata/golden/` forces at least a minor, and the
  section must list each changed golden row ID as its own word (`N1, N2`, not `N1-N2`).

## Conventions

- **Offline stays offline.** `TestNoNetworkImports` fails any non-test file of the root module
  outside `unshorten/` that imports a network package, `os/exec`, `syscall` or `unshorten`.
- **Imports are allowlisted.** `discordlink`, `cmd/linkclean` and `unshorten` each have an
  `allowedImports` list in their `imports_test.go`. A new import is a change to that list.
- **Package docs are contracts.** `doc.go` states the fuzz-tested guarantees, and the "Network
  behaviour" section of `unshorten/doc.go` is normative. Each deliberate difference from brave-core
  is a `DV-n` entry in `doc.go`, pinned by a `TestDeviation_DVn` test.
- **`unshorten` tests never reach the real network.** `TestMain` seals the test binary and fails it
  on any real lookup or dial. Never add a test that contacts a shortener or any outside host. The
  `livenet` suite is run only by the maintainer.
- **Short links are capability URLs.** `unshorten` keeps their paths and queries out of errors, logs
  and `RequestInfo`; recorded fixtures carry synthetic `TOKENn` tokens only.
- **Fixed texts and field names.** `ROUTINE.md` and the CI logs rely on the exact messages in
  `tools/rulegen/internal/data/messages.go`: change one only together with every reader. `tools/`
  cannot import the engine, so `rulegen summary` runs the root module's `TestSummaryData`, whose
  JSON field names are mirrored in `tools/rulegen/internal/data`.

## Easy to get wrong

- **Vendored rule data is never edited by hand.** Only `rulegen sync` writes `rules/brave/*` and
  `rules.lock.json`, and CI checks the vendored files byte for byte against the lock. To change how
  an upstream rule is treated, add an overlay entry or change its debounce classification.
- **The submodule is only a pointer.** Nothing builds from `tools/upstream/adblock-lists` or reads
  its worktree, CI does not check it out, and `git submodule update` is never needed.
- **Rules pull requests have owners.** Never push to a `dependabot/**` branch or ask Dependabot to
  rebase or recreate its submodule pull request. A commit pushed to a `rules-sync/<n>` branch makes
  that pull request yours to settle. `rules/acks.json` and some test inputs are human-owned.
- **Overlay entries need independent evidence**: a non-empty `ref`, a case in
  `testdata/golden/positive.txtar` naming the rule, and nothing copied from the other URL cleaners
  CONTRIBUTING.md names. Every include pattern of `rules/brave/debounce.json` needs exactly one
  entry in `rules/overlay/debounce-classes.json`.
- **The embedded set is pinned** by `TestEmbedSet`. `TestReleaseInertNotEmbedded` fails if a
  non-test file embeds a release-inert path (any `testdata` directory, `*.md`, `tools/`).
- **`discordlink` goldens are never edited to match code.** The header of
  `discordlink/testdata/find.txtar` says so, and `oracle.txtar` is generated by
  `tools/discordref/ref.mjs`, which CI never runs. `TestNetworkGolden` pins the section IDs of
  `testdata/golden/network.txtar`.
- **Workflows are scanned by a test.** `TestWorkflowSecrets` (`tools/rulegen/workflows_test.go`)
  allows the `secrets` context only in `rules-alert.yml`'s step-level `env` and `dep-review.yaml`'s
  pinned gate call, limits `${{ }}` in `run:` text, forbids `pull_request_target` and shell tracing,
  and reports any YAML form it cannot read. `actions.lock` is generated by `gh actions-lock`.
- **Three docs are tested.** `tools/rulegen/ROUTINE.md` is written to be followed from its copy on
  `main`. `tools/rulegen/routine_test.go` checks every `gh` command in it, in `CONTRIBUTING.md` and
  in `README.md` against a REST-only allowlist.
- **Coupled settings.** The liveness check in `tools/rulegen/cmd_liveness.go` assumes the Monday
  run of the `gitsubmodule` entry in `.github/dependabot.yml`, and its `liveCooldown` changes
  together with that entry's 3-day cooldown. Dependabot holds `code.dny.dev/ssrf` to v0.3.x: a
  minor or major release can change which addresses the dial guard denies.
- **Some files stay out of the repository.** The harness's `run.json` and `payloads.json` are never
  committed, and the live suite's links file, deny list and output directories stay outside every
  git work tree. Committed harness results hold no Discord IDs, names, tokens or local paths.

## Code Review Rules

For whoever reviews a change here: Codex on a pull request, `codex-review`
before a push, or a person. The rest of this file is context for a review
too.

- **Findings only.** Do not change code, push commits or open pull requests.
- **Correctness first.** Wrong behaviour, an unhandled failure path, a race,
  a change that does not do what its description says. Style belongs to the
  linters.
- **Read past the diff:** the callers of what changed, the tests that cover
  it and the docs that describe it. A doc the change leaves wrong is a
  finding.
- **Check what the change assumes about an external API, tool or
  dependency** against its documentation or source, and say when you could
  not.
- **A behaviour change needs a test that fails without it.** Say when there
  is none.
- **What this file calls deliberate is not a defect.** If the decision
  itself looks wrong, raise it as a question.

### Dependabot pull requests

Addressed to Codex's review on GitHub, and to nobody else.

- Do not review a pull request that Dependabot opened: author
  `dependabot[bot]`, branch `dependabot/...`. The dependency gate
  (`sadbox/dep-review`, called from `.github/workflows/dep-review.yaml`)
  reads those updates and decides on them. Report no findings, and say in
  one line that the pull request is left to the gate.
- This goes by who opened the pull request, not by what it changes. A
  dependency update that a person or another agent opened is reviewed like
  any other change. If you cannot tell who opened it, review it.

## Where the detail lives

- [README.md](README.md): usage, the command line, unshortening, how rule updates arrive, licenses.
- [CONTRIBUTING.md](CONTRIBUTING.md): rule data owners, overlay evidence, human-owned test inputs,
  the golden-row grammar, the rules pull request life cycle, acks and holds, `rulegen`, releases.
- [CHANGELOG.md](CHANGELOG.md): manual releases. [NOTICE.md](NOTICE.md): MPL and other notices.
- Package docs: [linkclean](doc.go), [discordlink](discordlink/doc.go), [unshorten](unshorten/doc.go).
- `tools/`: the [review routine's instructions](tools/rulegen/ROUTINE.md), and the Discord grammar
  [harness](tools/discordharness/README.md) and [oracle](tools/discordref/README.md).
- Test data: the [evaluation corpus](testdata/corpus/eval-2026-10/README.md) and the `unshorten`
  [live checks](unshorten/testdata/livenet/README.md).

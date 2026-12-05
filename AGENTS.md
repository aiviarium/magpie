# Working on Magpie

Magpie is the platform layer on Sparrow: application primitives (collections, entities, jobs, schedules, hooks, connections, blobs, events, settings and sealing) and the first-party apps built on them (documents, issues and messages).

## Layout

One Go module, `github.com/aiviarium/magpie`, at the root.

| Path | What |
| --- | --- |
| `api/`, `api/apitest/` | The facilities contract the primitives and apps program against, and its conformance helpers |
| `apps/`, `data/`, `entities/`, `settings/`, `blobs/`, `jobs/`, `events/`, `seal/`, `filter/`, `parts/` | The primitives |
| `documents/`, `issues/`, `messages/`, `sources/` | The first-party apps on them |
| `cmd/magpie/`, `cli/` | The `magpie` program and its commands |
| `config/`, `serve/`, `slicectl/` | `server.json`; `magpie serve`, which opens everything and serves the local socket; the controller of Magpie's slice of the hub's document, which dials in as node magpie |
| `signin/` | Magpie's own sign-in: the OpenID Connect issuer on `zitadel/oidc`, accounts, invites, passwords, sessions, rate limits and lockout, its TLS, and the pages in `signin/web/` |
| `pg/` | The Postgres backend, the only code that reaches Postgres: the facilities (`pg/store`), each part's `Storage` (`pg/<part>`), the migrations (`pg/migrations`), transactions (`pg/dbtx`), and `pg/pgtest`, a database per test cloned from a migrated template. `internal/deprule` keeps `pgx` inside it |
| `facets/` | The Sparrow facets that serve it all |
| `interfaces/` | The interface definitions (`idl`, `conform`), and `cmd/gen`, which writes `vectors/`, `docs/` and `packages/api/src/index.ts` from them |
| `packages/api/` | The generated TypeScript package for clients |
| `packages/replica/`, `replica/` | The live documents' Yjs replica in TypeScript, and the Go side that runs its embedded bundle (`replica/bundle`, `make replica-bundle`) on Bun over a stdio pipe |
| `internal/` | Helpers: ids, names, ranks, signals, and `hubtest`, a Sparrow hub in memory for tests |

## Specs first

What Magpie does is specified in [aiviarium/specs](https://github.com/aiviarium/specs), `magpie/spec/`. This repository imports that spec as a sealed package in `index.heron`, at the commit `heron.lock` pins, and `scripts/spec-check.sh` installs it and checks the tree with `heron`, as CI does.

- A new feature, or a change in behaviour, starts as a spec change, merged in aiviarium/specs (or in its planning tree while questions are open), and is implemented after.
- Before writing code, find the spec sections the change touches. When they don't say what the change does, change the spec first.
- Before opening a pull request, check the implementation against those sections, and name them in the pull request, as `magpie.<section>.<rule>`.
- A pull request that changes behaviour without a matching spec change is incomplete.
- Once the spec change is merged, move the pin with `heron run setup --update` (the heron `scripts/spec-check.sh` pins) and commit `heron.lock` with the code.

## Building and testing

```bash
make go-check            # build, vet, golangci-lint, gofmt, the generated files and the unit tests
make test                # the tests that need no Postgres
make pg-up               # a local Postgres for the tests; export what it prints
make test-pg             # every test, on Postgres
make replica-check       # the replica: biome, tsc, bun test (Bun 1.4.3), and that replica/bundle is current
make gen                 # after changing interfaces/: vectors, docs and packages/api
make dist                # the release's files in dist/: magpie for each system, install.sh, release.json, SHA256SUMS
```

The tests that need Postgres take it from `MAGPIE_TEST_POSTGRES` and skip without it, except in CI. `make pg-up PG_NAME=… PG_PORT=…` runs a container of your own on a shared machine.

## CI

`.github/workflows/ci.yml` runs `check`, `test` and `test-pg` side by side, chosen by the paths a change touches, and `ci` sums them up for branch protection. `.github/workflows/release.yml` builds `make dist` and installs from it with `install.sh`; a tag `vX.Y.Z` publishes release X.Y.Z (a tag with `-` is a pre-release). `release/` writes the manifest that `magpie version --json` prints. A pull request's run finishes within 5 minutes of the push; a change to the workflow or the Makefile keeps to that budget.

## Architecture rules

- Magpie depends only on Sparrow. It never depends on the other Aiviarium projects built on Sparrow, nor names them anywhere in the repository; `internal/deprule` checks both, and its test holds the list.
- Apps never see the database: no raw SQL and no backend-specific types outside the storage backends.
- Every storage primitive sits behind an interface covered by a shared conformance suite across Postgres and SQLite (and filesystem/S3 for blobs).

## Conventions

- No plan files here. What a change decides goes into the spec in aiviarium/specs, or its planning tree while open, and open work into an issue. CI fails on files such as `plans/`, `PLAN.md` or `STATUS.md`.
- Commit subjects are short, plain and specific.
- Commits and pull requests carry no attribution trailers or links to sessions.
- Tests and fixtures use made-up names, keys and addresses. Secrets never go into argv, logs or the repository.

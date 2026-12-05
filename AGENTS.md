# Working on Magpie

Magpie is the platform layer on Sparrow: application primitives (collections, entities, jobs, schedules, hooks, connections, blobs, events, settings and sealing) and the first-party apps built on them (documents, issues and messages).

## Architecture rules

- Magpie depends only on Sparrow. It must never depend on Rookery, Crow or Parrot, nor name them in code, config, interfaces, tests or comments.
- Apps never see the database: no raw SQL and no backend-specific types outside the storage backends.
- Every storage primitive sits behind an interface covered by a shared conformance suite across Postgres and SQLite (and filesystem/S3 for blobs).

## Conventions

- No plan files here. What a change decides goes into the spec in aiviarium/specs, or its planning tree while open, and open work into an issue. CI fails on files such as `plans/`, `PLAN.md` or `STATUS.md`.
- Commit subjects are short, plain and specific.
- Commits and pull requests carry no attribution trailers or links to sessions.
- Tests and fixtures use made-up names, keys and addresses. Secrets never go into argv, logs or the repository.

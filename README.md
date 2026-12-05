# Magpie

Magpie is a private, internal PaaS on [Sparrow](https://github.com/aiviarium/sparrow). It provides application primitives—collections, entities, jobs, schedules, hooks, connections, blobs, events, settings and sealing—behind clean storage interfaces, with Postgres and SQLite backends and filesystem or S3-compatible blob storage.

Magpie depends only on Sparrow. It can be installed and run on its own with its own CLI/installer, attached to any local or remote Sparrow hub, and used by standalone apps or integrated into Crow—without depending on Rookery or Crow.

**Status: early.** The platform's code is here with its history; it doesn't run as its own node yet.

Dual-licensed under MIT (`LICENSE-MIT`) or Apache-2.0 (`LICENSE-APACHE`), at your option.

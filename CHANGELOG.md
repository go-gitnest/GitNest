# Changelog

All notable changes to GitNest are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

Phases 3 and 4 are complete, and phase 5's minimal slice has landed. Phase 6
(releases first, then packages) has not started.

### Added

- Pull requests (phase 3, W3.1–W3.19): branch and fork comparison, bounded
  diffs with unified/split rendering and large-diff paging, the full
  lifecycle (draft, ready, close, reopen, convert to draft), reviews and
  review threads with outdated-comment marking, suggested changes, required
  reviewers, dismissal of stale approvals, merge-commit, squash, and rebase
  merge methods, concurrent-push safety, check runs with a mergeability
  evaluator, merge queue and auto-merge, conflict detection, linked issues
  with closing keywords, and the `/api/v1` pull-request surface.
- API and extensibility (phase 4, W4.1–W4.15): REST plumbing with
  pagination, ETags, rate limits, stable errors, and versioning/deprecation
  headers; a generated OpenAPI 3.1 document; a GraphQL endpoint with cursor
  connections and depth/complexity limits; classic and fine-grained personal
  access tokens; OAuth apps and GitHub Apps with installation tokens and a
  shared permission model; webhooks with signed, durable, retried delivery
  and redelivery; machine users and repository deploy keys; and API
  documentation under `docs/api/`.
- Issue assignees (W2.5b) under the strict explicit-access rule: only
  accounts with explicit access can be assigned, and revoking access removes
  the assignment.
- Actions minimal slice (phase 5: W5.1–W5.6, W5.11, W5.14, W5.16): workflow
  discovery and strict validation, push/pull-request/schedule/dispatch
  triggers, the job scheduler, the expression language with secret masking,
  matrix expansion, `run` step execution in the isolated runner process
  (`gitnest actions-worker`), per-step job logs with live streaming and
  search, repository/organization/environment secrets and variables with a
  per-run workflow token, and check reporting keyed by head SHA. `uses`
  steps, containers, caching and artifacts, concurrency groups,
  environments, and the full runner protocol with OIDC and quotas are not
  yet implemented.

### Notes for operators

- Run `gitnest worker` beside `gitnest serve`: mergeability recomputation,
  auto-merge and merge-queue evaluation, webhook delivery, and notification
  email are durable worker jobs and do not act without it. Actions
  additionally need `gitnest actions-worker`, and Actions secrets require
  `GITNEST_SECRET_KEY` to be set.

## [0.1.0] - unreleased

The first release: phases 0–2, a self-hosted forge a team can run for real
repository hosting and issue collaboration. Pull requests arrive in phase 3.

### Added

- Accounts, sessions, invitations, and personal access tokens.
- Repository hosting: bare storage, the repository browser, Git over HTTPS
  (clone, fetch, push) and Git over SSH with registered keys, Git LFS,
  collaborators, archiving, visibility changes, transfer between owners with
  target acceptance, repository templates, and forks.
- Issues with Markdown, comments and edit history, labels, milestones,
  assignees (strict explicit-access eligibility), reactions, task lists,
  mentions and cross-references with timelines, and issue transfer.
- Organizations, membership, teams (including nested teams), and outside
  collaborators, with inherited repository permissions.
- Notification inbox grouped by thread, per-thread subscriptions and mute,
  and email delivery through a durable outbox with retry, digest, and signed
  unsubscribe links.
- Audit and activity events with repository and organization feeds.
- The `/api/v1` stability contract (`docs/reference/api.md`).
- One-command deployment: `docker compose up -d --build` runs the server and
  PostgreSQL, applies migrations, and serves on port 8080.
- Backup and restore as a verifiable recovery set (database dump, repository
  storage including LFS objects, manifest).

### Notes for operators

- PostgreSQL 15 or newer is required.
- Set `GITNEST_PUBLIC_URL` and a random `GITNEST_SECRET_KEY` before exposing
  an instance; see `deploy/gitnest.env.example`.
- The server does not run migrations automatically outside the Compose quick
  start: run `gitnest migrate` before `gitnest serve` on upgrade, with a
  coordinated backup first.

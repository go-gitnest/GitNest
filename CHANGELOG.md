# Changelog

All notable changes to GitNest are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

Phase 3 (pull requests) is in progress. Implemented as services so far, with
API and web exposure still to come in W3.19:

- Branch comparison and bounded diff computation with truncation caps.
- Unified and split diff rendering with large-diff paging and lazy patches.
- Pull-request lifecycle: create, draft/ready, close/reopen, base change.
- Reviews, review threads with outdated-comment marking, suggested changes.
- Required reviewers and dismissal of stale reviews on head change.
- Merge-commit, squash, and rebase merge methods with per-repository
  allowed-method settings.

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
  reactions, task lists, mentions and cross-references with timelines, and
  issue transfer. Assignees are the one phase 2 surface held back, pending a
  maintainer decision on when read access is checked.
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

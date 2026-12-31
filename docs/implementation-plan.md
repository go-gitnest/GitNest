# Implementation plan

This plan turns the product goals into ordered phases with reviewable workstreams. It is written to be worked continuously, one workstream at a time: read this file, read the roadmap file for the active phase, pick the next unblocked workstream, implement it, verify it, update the status, repeat. Each round leaves the tree in a state a reviewer can read.

Every phase must leave the main branch buildable, and every change that alters commands, configuration, or upgrade behaviour must update the README in the same change.

## Related documents

- [product-goals.md](product-goals.md) — positioning, parity definition, decided exclusions, definition of done.
- [architecture.md](architecture.md) — module boundaries, storage, security model, runtime topology.
- `roadmap/*.md` — per-phase workstreams, acceptance criteria, and out-of-scope notes.
- Cross-cutting design that every phase must honour:
  - [architecture/configuration.md](architecture/configuration.md) — where each setting lives and how it changes
  - [architecture/secrets.md](architecture/secrets.md) — password hashing, token digests, encrypted secrets, key management
  - [architecture/data-model.md](architecture/data-model.md) — naming, typing, indexing, concurrency, migration rules
  - [architecture/frontend.md](architecture/frontend.md) — server rendering, accessibility, internationalization, browser support
  - [architecture/urls-and-identifiers.md](architecture/urls-and-identifiers.md) — route and identifier contract
  - [architecture/testing.md](architecture/testing.md) — test tiers, gates, and obligations
  - [architecture/performance.md](architecture/performance.md) — budgets and limits
  - [architecture/administration.md](architecture/administration.md) — operator console and CLI surfaces
  - [architecture/packaging.md](architecture/packaging.md) — build, release, upgrade, and how assets ship
  - [reference/events.md](reference/events.md) — audit and webhook event catalogues
  - [reference/api.md](reference/api.md) — API naming, error, pagination, and deprecation contract
  - [security/threat-model.md](security/threat-model.md) — per-surface threats and required mitigations
  - [glossary.md](glossary.md) — shared vocabulary
  - [parity-checklist.md](parity-checklist.md) — the auditable inventory behind the 1:1 promise

## Current status

**Phases 2, 3, and 4 are complete. Phase 5 is in progress: its minimal slice is
complete** (W5.1–W5.6, W5.11, W5.14, W5.16), with W5.7–W5.10, W5.12, W5.13, and
the full W5.15 runner protocol, OIDC, and quotas remaining. **Phase 6 has not
started**; releases (W6.1–W6.3) come before packages when it does. The v0.1.0
release is prepared (Compose quick start, changelog) but not yet tagged —
tagging it is a maintainer action.

The plan is written so that the first phase produces a running, configurable, testable service with no product features, and each later phase adds one security boundary or one product area.

| Phase | Status | Notes |
| --- | --- | --- |
| 0 Service foundation | **All workstreams implemented** | W0.1–W0.10 implemented. Exit criteria verified locally; the hosted CI run is the one item still unconfirmed |
| 1 Identity and repository hosting | **Implemented** | W1.1–W1.14 implemented, including the LFS object store and batch API, single-node backup and restore, the deployment skeleton, and personal access tokens (W1.14, completed by the phase 4 credential model in W4.8). |
| 2 Collaboration | **Complete** | W2.1–W2.17 implemented, including W2.5b assignees under the strict explicit-access eligibility rule (only accounts with explicit access can be assigned; revocation removes the assignment). v0.1.0 is prepared (Compose quick start, changelog) but not yet tagged. |
| 3 Pull requests | **Complete** | W3.1–W3.19 implemented: comparison and bounded diffs, unified/split rendering with large-diff paging, lifecycle, reviews and review threads, outdated-comment marking, suggested changes, required reviewers, stale-review dismissal, merge-commit/squash/rebase methods, concurrent-push safety, checks, merge queue and auto-merge, conflict detection, linked issues, and the API and web surface. |
| 4 API and extensibility | **Complete** | W4.1–W4.15 implemented: REST plumbing (pagination, ETags, rate limits, stable errors, versioning and deprecation), OpenAPI generation, GraphQL, classic and fine-grained personal access tokens, OAuth apps, GitHub Apps and the shared permission model, webhooks with durable delivery, machine users, deploy keys, and API documentation. |
| 5 Actions | **In progress — minimal slice complete** | W5.1–W5.6, W5.11, W5.14, and W5.16 implemented: workflow discovery and validation, triggers with push/pull-request producer hooks, scheduler, expression language with masking, matrix expansion, step execution in the isolated runner, job logs, secrets/variables and the workflow token, and check reporting. Remaining: W5.7–W5.10 (JavaScript/Docker and composite actions, reusable workflows, job/service containers, caching and artifacts), W5.12 concurrency groups, W5.13 environments, and W5.15 (full runner protocol, self-hosted runners, OIDC, quotas). |
| 6 Packages and releases | Not started | Releases (W6.1–W6.3) first, then package registries |
| 7 Discovery and surfaces | Not started | Search, topics, stars, wiki, Pages, discussions, projects, insights |
| 8 Governance and enterprise | Not started | Branch protection, rulesets, 2FA, SSO/SAML, SCIM, audit, moderation |
| 9 Cloud development | Not started | Workspaces: lifecycle, IDE and terminal, port forwarding, quotas |
| 10 Operations and scale | Not started | Multi-node, object storage, search service, observability, upgrades |

## Cross-cutting requirements

These apply to every phase and are enforced in review, not deferred to the phase that happens to depend on them. Each links to the document that owns the detail.

| Requirement | Owner document |
| --- | --- |
| A setting lives in exactly one configuration layer; policy is database-backed and validated | [architecture/configuration.md](architecture/configuration.md) |
| A value that is only compared is hashed; a value that is replayed is encrypted; keys are never in a backup with their ciphertext | [architecture/secrets.md](architecture/secrets.md) |
| Conventions for identifiers, naming, typing, indexing, concurrency, pagination, retention, and migration compatibility | [architecture/data-model.md](architecture/data-model.md) |
| Read surfaces are server-rendered; interactive surfaces are React; accessibility and i18n rules apply from the first frontend workstream | [architecture/frontend.md](architecture/frontend.md) |
| Routes and identifiers follow one contract, including redirects on rename | [architecture/urls-and-identifiers.md](architecture/urls-and-identifiers.md) |
| Tests follow the tier and gate rules, including container, client-conformance, and isolation tests | [architecture/testing.md](architecture/testing.md) |
| Budgets and limits are set before the surface that needs them | [architecture/performance.md](architecture/performance.md) |
| Operator-facing capability ships with a console or CLI surface and an audit event | [architecture/administration.md](architecture/administration.md) |
| Every phase leaves a buildable, releasable instance with a documented upgrade path | [architecture/packaging.md](architecture/packaging.md) |
| Consequential changes emit the catalogued audit events; deliverable events follow the webhook catalogue and payload versioning | [reference/events.md](reference/events.md) |
| Each untrusted surface ships with its threat model, mitigations, and both allowed and denied tests | [security/threat-model.md](security/threat-model.md) |
| Terminology stays consistent with the glossary; the parity checklist is updated when a capability lands or is deliberately excluded | [glossary.md](glossary.md), [parity-checklist.md](parity-checklist.md) |

## Phase index

Estimates are continuous focused work by one implementer including tests and documentation, and assume no major rework. They are for planning, not commitments.

| Phase | Theme | Roadmap | Estimate |
| --- | --- | --- | --- |
| 0 | Service foundation | [00](roadmap/00-service-foundation.md) | 10–15 h |
| 1 | Identity, accounts, repository hosting, Git over HTTPS, backup | [01](roadmap/01-identity-and-repository-hosting.md) | 50–75 h |
| 2 | Issues, organizations, teams, notifications, SSH | [02](roadmap/02-collaboration.md) | 45–65 h |
| 3 | Pull requests, review, merge | [03](roadmap/03-pull-requests.md) | 30–45 h |
| 4 | REST, GraphQL, tokens, OAuth and GitHub Apps, webhooks | [04](roadmap/04-api-and-extensibility.md) | 60–90 h |
| 5 | Actions (minimal version first; matrix and caches later) | [05](roadmap/05-actions.md) | 120–200 h |
| 6 | Releases first, then packages | [06](roadmap/06-packages-and-releases.md) | 70–120 h |
| 7 | Discovery and content surfaces (basic code search pulled forward to just after phase 4) | [07](roadmap/07-discovery-and-surfaces.md) | 80–130 h |
| 8 | Governance and enterprise | [08](roadmap/08-governance-and-enterprise.md) | 120–200 h |
| 9 | Cloud development (long-term vision) | [09](roadmap/09-cloud-development.md) | 250–450 h |
| 10 | Operations and scale (long-term vision) | [10](roadmap/10-operations-and-scale.md) | 70–120 h |

Total for the full parity surface: roughly 905–1510 hours of focused work, before rework. The largest single item by far is phase 9: a Codespaces-class subsystem is an orchestration product in its own right and needs its own isolation, scheduling, storage, and lifecycle design.

Sequencing notes (phase numbers are unchanged): phase 2 ends with a **v0.1.0 release and a quick-start deployment path**, so a self-hoster can run the instance before the later phases land. Phase 4 (API and webhooks) follows phase 3 directly, because external integration builds on the pull-request surface. Basic code search is pulled forward from phase 7 to just after phase 4; the rest of discovery stays in phase 7. Phase 5 ships a minimal Actions first — run a workflow, stream logs, report status checks — with matrix builds and caches afterwards. Phase 6 splits releases (first, small) from packages (later). Phases 9 and 10 are long-term vision and do not occupy near-term scheduling.

## Phase 0: service foundation

**Purpose:** Make the process predictable to configure, start, inspect, and stop.

**Detail:** [roadmap/00-service-foundation.md](roadmap/00-service-foundation.md)

| Workstream | Status |
| --- | --- |
| W0.1 Module scaffolding and command entry point | Implemented |
| W0.2 Configuration loading and validation | Implemented |
| W0.3 PostgreSQL connectivity | Implemented |
| W0.4 Migration runner | Implemented |
| W0.5 Health and readiness endpoints | Implemented |
| W0.6 Structured logging | Implemented |
| W0.7 Bounded shutdown | Implemented |
| W0.8 Local development database recipe | Implemented |
| W0.9 Integration test harness | Implemented |
| W0.10 CI pipeline | Implemented |

**Exit criteria:** A contributor can follow the README on a clean machine, start PostgreSQL without installing it globally, apply migrations twice with the second run a no-op, force a failing migration and see both its schema work and ledger row roll back, start the service, observe `/api/health` and `/api/ready`, stop it with an interrupt, and see it exit within the configured deadline. CI runs formatting, vet, build, and race tests against a real database. No product feature exists yet, and no placeholder package has been created for one.

**Verified locally (each with the command output in the round that did it):**

| Criterion | Evidence |
| --- | --- |
| Migrations apply, a second run is a no-op, a failure rolls back schema and ledger | `gitnest migrate` against a fresh database reported `applied 1, skipped 0` then `applied 0, skipped 1`; the `postgres` suite covers the rollback case, the edited-migration case, and two concurrent runners |
| Probes behave | `/api/health` returned `200` while PostgreSQL was stopped, `/api/ready` returned `503` with a body of `{"status":"unavailable","version","commit"}` and no dependency detail, then returned to `200` when the database came back |
| A delivered interrupt exits within the deadline and closes the listener | a console interrupt produced exit status `0` in `0.01s` against a `5s` deadline, and the port stopped answering; an in-flight request is drained, and one that outlives the deadline forces the shutdown and reports it |
| Formatting, vet, build, and race tests pass | all four gates pass on the tree; each was also verified to fail on an injected defect |
| No product feature, no placeholder package | the tree holds `cmd/gitnest` and the phase 0 support packages only |

**Remaining before this phase is closed:**

1. Confirm the first hosted CI run. The workflow exists and its gates were verified locally, but it has never run on a runner.
2. Start the development database with `docker compose up -d postgres` once on a machine with a Docker daemon. The recipe validates and its credentials were exercised against a real server, but the container itself has not been started here.

## Phase 1: identity and repository hosting

**Purpose:** Make GitNest useful for a developer with one account and one repository.

**Detail:** [roadmap/01-identity-and-repository-hosting.md](roadmap/01-identity-and-repository-hosting.md)

| Workstream | Status |
| --- | --- |
| W1.1 Configuration and public URL | Implemented (by W0.2 and W0.6) |
| W1.2 Administrator bootstrap | Implemented |
| W1.3 Accounts, invitations, sessions (domain and persistence) | Implemented |
| W1.4 Browser and API session surface (cookies, CSRF, throttling) | Implemented |
| W1.5 Repository metadata and permission service | Implemented |
| W1.6 Bare repository storage and Git command runner | Implemented |
| W1.7 Git over HTTPS: clone and fetch | Implemented |
| W1.8 Git over HTTPS: push | Implemented |
| W1.9 Repository browser and API | Split into W1.9a/b/c |
| W1.9a Repository read API | Implemented |
| W1.9b Repository read pages | Implemented |
| W1.9c Interactive repository surfaces | Split into W1.9c-1/c-2 |
| W1.9c-1 Build pipeline and the interactive shell | Implemented |
| W1.9c-2 CSRF over a page load and the settings surface | Implemented |
| W1.10 Collaborator management and repository settings | Split into W1.10a/b |
| W1.10a Audit ledger and repository settings | Implemented |
| W1.10b Repository settings HTTP surface | Implemented |
| W1.11 Git LFS | Split into W1.11a/b |
| W1.11a Content-addressed LFS object store | Implemented |
| W1.11b LFS batch API and HTTP surface | Implemented |
| W1.12 Backup and recovery | Implemented |
| W1.13 Deployment skeleton and operator documentation | Implemented |
| W1.14 Personal access tokens | Implemented |

**Exit criteria:** A fresh instance can be bootstrapped by an operator. An invited contributor can sign in, create a private repository, push a local branch, browse the result, and clone it from a second working copy. The owner can grant and revoke collaborator access. Anonymous users can read public repositories but cannot read private ones. Tests exercise denied access through every implemented transport. A tested backup restores the instance.

Do not start organizations, issues, or pull requests until these checks pass. Git transport and repository authorization are the security boundary of the product.

## Phase 2: collaboration

**Purpose:** Let people coordinate changes against hosted repositories, and let organizations own them.

**Detail:** [roadmap/02-collaboration.md](roadmap/02-collaboration.md)

| Workstream | Status |
| --- | --- |
| W2.1–W2.17 (Markdown, issues, comments, labels, milestones, assignees and templates, mentions/references/timeline, reactions, task lists, issue transfer, organizations, teams, repository transfer and templates, notifications, email outbox, audit/activity events, SSH transport, API stability contract) | Implemented |

**Exit criteria:** A team can grant repository access through organization membership and teams, file and discuss an issue with labels and milestones, clone and push through both HTTPS and SSH, receive an in-app notification for activity relevant to them, and see who made each change in an audit trail. Phase 2 closes with a **v0.1.0 release and a quick-start deployment path** (one documented command from a clean machine to a running instance), rather than waiting for the later phases.

## Phase 3: pull requests

**Purpose:** Support a reviewed change from branch comparison to merge.

**Detail:** [roadmap/03-pull-requests.md](roadmap/03-pull-requests.md)

**Status:** Complete. All workstreams W3.1–W3.19 are implemented.

**Exit criteria:** A reviewer can inspect a change, leave line comments, submit a review, and merge an allowed pull request. Stale refs, changed heads, and denied permissions return clear errors without changing repository refs. Merge-queue and auto-merge behaviour is defined and tested.

## Phase 4: API and extensibility

**Purpose:** Make the platform drivable and extensible by external software, with GitHub-compatible contracts. Phase 4 follows phase 3 directly: the API and webhook surface is what external integration builds on once pull requests exist.

**Detail:** [roadmap/04-api-and-extensibility.md](roadmap/04-api-and-extensibility.md)

**Status:** Complete. All workstreams W4.1–W4.15 are implemented.

**Exit criteria:** A GitHub API client can authenticate with a personal access token, paginate, use conditional requests, and receive rate-limit headers and stable error bodies. Webhooks are signed, delivered durably, retried, and inspectable. OAuth apps and GitHub Apps can be installed and act with scoped installation tokens. GraphQL serves the same authorization decisions as REST.

## Phase 5: Actions

**Purpose:** Run CI/CD for user repositories without ever trusting user code with platform credentials. Phase 5 ships in two steps: a minimal version first, then the full surface.

**Detail:** [roadmap/05-actions.md](roadmap/05-actions.md)

**Status:** In progress. The minimal slice is complete (W5.1–W5.6, W5.11,
W5.14, W5.16, including matrix expansion and secrets, which landed with it).
Remaining: W5.7–W5.10, W5.12, W5.13, and the full W5.15 runner protocol,
OIDC, and quotas. `uses` steps are not yet supported and fail with a clear
not-yet-supported conclusion until W5.7 lands.

**Minimal version first:** A repository with a checked-in workflow runs on push and on pull request, streams job and step logs, and reports status checks back to the pull request. Untrusted jobs run outside the web process, with a scoped token, resource limits, and deterministic cleanup.

**Exit criteria (full phase):** The minimal version, plus artifacts, secrets without leaking them into logs, concurrency groups, cancel and rerun. Matrix builds and caches come last, after the minimal version is proven.

## Phase 6: releases first, then packages

**Purpose:** Host release artifacts and package registries. Releases land first — small and immediately useful — and package registries follow.

**Detail:** [roadmap/06-packages-and-releases.md](roadmap/06-packages-and-releases.md)

**Status:** Not started. Releases (W6.1–W6.3) land before package registries.

**Exit criteria:** Releases carry assets with retention limits. Afterwards, a repository can publish and consume a container image and at least an npm package with authenticated access control, and package permissions follow repository permissions.

## Phase 7: discovery and content surfaces

**Purpose:** Make content findable and host the surfaces teams expect: search, wiki, pages, discussions, projects, insights. Basic code search is pulled forward to just after phase 4 — finding code is a daily need, not a discovery extra — while the rest of this phase keeps its place.

**Detail:** [roadmap/07-discovery-and-surfaces.md](roadmap/07-discovery-and-surfaces.md)

**Exit criteria:** Search returns results for repositories, code, issues, and users with qualifiers, and never returns private content to an unauthorized caller. A repository wiki is Git-backed and versioned. Pages serves a built site over HTTPS. Discussions and Projects are usable with permissions consistent with issues.

## Phase 8: governance and enterprise

**Purpose:** Let an organization enforce policy and meet administrative obligations.

**Detail:** [roadmap/08-governance-and-enterprise.md](roadmap/08-governance-and-enterprise.md)

**Exit criteria:** Branch protection and rulesets block disallowed pushes, required status checks gate merges, CODEOWNERS requests the right reviewers, two-factor authentication can be enforced organization-wide, SAML SSO and SCIM provisioning work against a test identity provider, and the audit log records every consequential change. Advanced Security products remain out of scope.

## Phase 9: cloud development (long-term vision)

**Purpose:** Provide hosted development environments, replacing both Codespaces and Gist-style scratch spaces. This is long-term vision — effectively a second product — and does not occupy near-term scheduling.

**Detail:** [roadmap/09-cloud-development.md](roadmap/09-cloud-development.md)

**Exit criteria:** A user can start a workspace from a repository or a blank scratch space, get a browser IDE and terminal authenticated by their GitNest identity, reach a forwarded port over an access-controlled preview URL, stop and resume with a persistent volume, and have the workspace reaped when idle. Workspaces cannot reach GitNest's database or another tenant's data, and quotas are enforced.

## Phase 10: operations and scale (long-term vision)

**Purpose:** Make installation, upgrade, troubleshooting, and recovery practical beyond a single small node. Multi-node scale is long-term vision and does not occupy near-term scheduling; the single-node install and upgrade path is covered earlier, starting with the v0.1.0 quick start after phase 2.

**Detail:** [roadmap/10-operations-and-scale.md](roadmap/10-operations-and-scale.md)

**Exit criteria:** A release can be installed and upgraded from documented steps with migration locking. Multiple web nodes can run against shared storage with the documented single-writer rules. A maintainer can restore a tested backup, identify a failed Git operation or job without seeing private content, rotate credentials without editing the database by hand, and read metrics for database, Git, job, runner, and workspace health.

## Dependency order

```text
Phase 0: configuration, PostgreSQL, migrations, health, logging, shutdown, CI    [start here]
  -> W1.1 configuration and public URL
  -> W1.2 administrator bootstrap
  -> W1.3 account, session, and invitation model
  -> W1.4 browser/API session surface (cookies, CSRF, throttling)
  -> W1.5 repository metadata and shared permission service
  -> W1.6 bare repository storage and bounded Git command runner
  -> W1.7 Git over HTTPS: clone and fetch
  -> W1.8 Git over HTTPS: push
  -> W1.9 repository browser and API            (brings the frontend, forcing the rendering and i18n decisions)
  -> W1.10 collaborators and repository settings
  -> W1.11 Git LFS
  -> W1.12 backup and restore drill
  -> W1.13 deployment skeleton and operator documentation
  -> phase 2 issues, organizations, teams, notifications, SSH
  -> v0.1.0 release + quick-start deployment
  -> phase 3 pull requests, review, merge
  -> phase 4 REST, GraphQL, tokens, OAuth apps, GitHub Apps, webhooks (directly after phase 3)
  -> basic code search (pulled forward from phase 7)
  -> phase 5 Actions, minimal first: run workflow, logs, status checks (needs 1.6 storage, 3 checks reporting, 4 tokens); matrix and caches later
  -> phase 6 releases first, then packages (needs 4 registry auth)
  -> phase 7 discovery, wiki, pages, discussions, projects
  -> phase 8 governance, SSO, audit
  -> phase 9 cloud development  (long-term vision; needs 1.6 storage, 5 isolation primitives, 8 identity policy)
  -> phase 10 operations and scale (long-term vision)
```

Work inside a phase may proceed in parallel once its contracts are stable. For example, documentation can be drafted alongside implementation, and the operator console surfaces for a capability can land in the same change as the capability. Authorization, Git storage, and transport work must keep the order above, because each builds on the previous security boundary.

## Immediate next work

Phases 0–4 are complete. Phase 5's minimal slice is complete: a repository
with a checked-in workflow runs on push and on pull request (and on
`workflow_dispatch`, `schedule`, and `repository_dispatch`), streams job and
step logs, and reports check status back to the pull request, with matrix
expansion, secrets and variables, and the per-run workflow token included.
Step execution happens in the separate `gitnest-runner` process dispatched by
`gitnest actions-worker`, never in the web process; `uses` steps fail with a
clear not-yet-supported conclusion until W5.7 lands.

The remaining phase 5 workstreams, in roadmap order, are W5.7 (JavaScript and
Docker action execution), W5.8 (composite actions and reusable workflows),
W5.9 (job and service containers), W5.10 (caching, artifacts, retention),
W5.12 (concurrency groups, cancel, rerun), W5.13 (environments and protection
rules), and W5.15 (the full runner protocol, self-hosted runners, OIDC, and
quotas). Phase 6 has not started; when it does, releases (W6.1–W6.3) land
before package registries. Basic code search remains pulled forward to just
after phase 4 in the sequencing notes above and is not yet implemented.

Two operator-facing facts belong with this status. First, a deployment must
run `gitnest worker` alongside `gitnest serve`: mergeability recomputation,
auto-merge and merge-queue evaluation, webhook delivery, and notification
email are durable worker jobs, and without the worker mergeability stays
unknown and those deliveries do not act. Actions additionally need
`gitnest actions-worker`. Second, v0.1.0 (phases 0–2, Compose quick start,
changelog) is prepared but not yet tagged; tagging and publishing it is a
maintainer action, and the changelog's Unreleased section records what has
landed since.

## Progress tracking

Three records must agree at the end of every round of work:

1. The phase table in "Current status" and the workstream statuses for the active phase in this file.
2. The `- [x]` state of [parity-checklist.md](parity-checklist.md).
3. The code in the working tree.

A phase is marked implemented only when its exit criteria are met and verified; a phase with a working subset is "in progress" or "partly implemented", never "implemented".

**A parity box is ticked only by the change that finishes the capability**, once its roadmap acceptance criteria pass with evidence. Never tick ahead of the work, never tick a partly finished item, never tick without evidence to show, and never leave a finished item unticked. If a ticked capability regresses, untick it in the change that reveals the regression.

When a decision changes, update [product-goals.md](product-goals.md) and [architecture.md](architecture.md) together with this plan and the affected design document under `docs/architecture/`. Keep implemented work distinct from planned work in every document.

## Re-plan checkpoint

At the end of each phase, before starting the next:

1. Compare the phase's actual duration against the estimate above and record the difference; adjust later estimates only with a stated reason.
2. Re-read the next phase's roadmap against the code that now exists and correct any workstream that assumed an interface that changed.
3. Confirm the parity checklist reflects what landed and what was deliberately excluded.
4. Confirm every cross-cutting requirement still holds for the code that was added.

## Working agreements

- Keep a change focused on one user-visible behaviour or one operational capability.
- Add a migration with every schema change, following the expand-and-contract rules in [architecture/data-model.md](architecture/data-model.md). Never edit a migration that may already have been applied.
- Treat Git processes, Git data, Markdown, diffs, uploaded files, package uploads, workflow definitions, and untrusted job output as hostile input.
- Add tests at permission and storage boundaries, not only around HTTP status codes. Every permission-bearing feature tests allowed and denied paths.
- Prefer the Go standard library and established libraries at real protocol or infrastructure boundaries. Avoid adding a framework for a single route or helper.
- Do not create empty packages for future phases. Add domain code when its phase starts.
- Keep parity gaps visible: a deliberately unimplemented GitHub behaviour is recorded in the relevant roadmap file's "Out of scope" section and in [parity-checklist.md](parity-checklist.md).
- Never let a transport answer an authorization question itself.
- Never let untrusted code run in the web process or receive platform credentials.
- Update the README when commands, configuration, or upgrade behaviour change.

## Long-term design constraints

- Preserve normal Git repository formats and provide export paths for metadata and repository data.
- Keep stable internal IDs separate from names, URLs, and filesystem paths.
- Keep authorization in shared application services so new transports and integrations cannot bypass it.
- Version public APIs and event payloads before external users depend on them.
- Make background jobs durable and idempotent before adding work that cannot finish in a request.
- Treat optional infrastructure as optional: a small self-hosted installation must not need a broker, a search cluster, or a container orchestrator.
- Document upgrade, restore, and downgrade limits for every schema or storage change.

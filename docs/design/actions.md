# Actions design note

Written before W5.1 lands, per the phase 5 roadmap. Scope and acceptance
criteria live in [../roadmap/05-actions.md](../roadmap/05-actions.md); this
note only records the three decisions that roadmap asks for up front: the
runner protocol version, the queue schema, and the worker-to-database role.

## Runner protocol version

The runner protocol is JSON over HTTP under `/api/v1/runner/*`, versioned by
an explicit protocol major in the registration request rather than by the
URL. Within a major version, changes are additive only: new verbs, new
optional fields, new enum values a runner may ignore. A runner older than
the supported minimum major is refused at registration with a
distinguishable error, so an operator can tell "upgrade the runner" apart
from "bad token" without reading logs.

The alternative — versioning in the URL path like the REST API — was
rejected because a runner is a long-lived enrolled process, not a client
that picks a version per request. It negotiates once, at registration, and
the server either accepts that major for the whole session or refuses it.

## Queue schema

Triggered work is persisted before it is created. An event first lands as a
durable run request (`workflow_run_requests`, migration 0044) carrying an
idempotency key derived from the event, so a duplicate delivery or a
restart between receipt and run creation cannot produce a second run. Run
creation then expands the request into `workflow_runs` and, from W5.3,
`workflow_jobs` rows (migration 0045) that carry their own lease columns
(state, runner ID, attempt, lease expiry, heartbeat). The scheduler claims
jobs with a single transactional update, so two workers cannot claim the
same job; an expired lease retries or fails the job deterministically.

Reusing the notifications outbox was considered and rejected: notifications
are fire-and-forget deliveries, while a run request is the source of truth
for a run that may be cancelled, rerun, and inspected. They share the
durability idea, not the table.

## Worker-to-database role

Job execution never runs in the web process and never receives database
credentials. The executor is a separate process that talks to the runner
protocol with a run-scoped token; only the scheduler side of the server
touches PostgreSQL. Where a deployment splits workers onto their own hosts,
the worker-facing database role — if one is granted at all — is limited to
the run, job, log, lease, and cache tables, and never to identity, session,
or secret tables. The default single-node deployment needs no such role:
the built-in executor uses the same protocol as a self-hosted runner.

This is deliberately stricter than handing the worker the application's
database connection. User code runs one step away from the executor, and a
compromised executor should yield a run's logs, not the instance's
credentials.

## Consequence

W5.1-W5.4 land without a runner: workflow files are discovered and
validated at the triggering ref, events become durable run requests, runs
expand into leased job rows, and expressions evaluate against an allowlisted
context with secret masking. Nothing executes until W5.6 (step execution)
arrives; it consumes the job table and the protocol above rather than
inventing its own.

## Matrix, secrets, and the workflow token (W5.5, W5.14)

Matrix expansion happens once, at run creation: exclusions apply before
includes, standalone includes stay separate combinations, and a hard
workflow-wide cap on generated jobs fails the run before anything is
scheduled. Matrix values may not reference the `secrets` context, so a
secret can never fan out into job names or payloads.

Secrets and variables exist at repository, organization, and environment
scope. Organization secrets reach a repository only when that repository
opts in. Secret values are encrypted at rest under the instance key
(`GITNEST_SECRET_KEY`, AES-GCM envelope) and are write-only: creation and
rotation accept a value, and no endpoint or service method returns one.
Writing a secret fails closed when the instance key is missing or invalid.

Each run mints a workflow token scoped to its repository. The token is
read-only by default and widens only through the workflow's `permissions`
block; it expires when the run ends and can be revoked earlier. Runs from
fork pull requests get a read-only token and no secrets at all, regardless
of what the workflow asks for. Credential delivery to the runner and
environment-approval gating of environment secrets arrive with the
executor (W5.6/W5.15).

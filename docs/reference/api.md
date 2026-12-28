# API stability contract

This document is the contract every collaboration endpoint follows, and the one later phases
build on: phase 3 pull requests use the same naming, error, and pagination rules, and phase 7
surfaces rely on the deprecation policy below. It describes the API as implemented; where a rule
is a commitment rather than a description, it says so.

## Versioning

- All resource endpoints live under `/api/v1`. The version is in the path, never in a header or
  a query parameter, so a client pins a version by the URL it calls.
- `/api/health` and `/api/ready` are operational probes, not part of the versioned API. Their
  body is a fixed small shape (`status`, `version`, `commit`) and carries no dependency detail.
- Within `/api/v1`, changes are additive: new endpoints, new optional request fields, and new
  response fields may appear at any time. Removing or renaming a field, changing a field's type
  or meaning, tightening validation on previously accepted input, or changing a status code for
  an existing outcome is a breaking change and requires a new version prefix.
- Clients must ignore unknown response fields. The server is stricter than the client: unknown
  request fields are rejected, so a misspelled field fails loudly instead of being silently
  dropped.

## Naming

- Paths are lowercase, hyphenated, and plural for collections: `/api/v1/repos/{owner}/{repo}`,
  `/api/v1/orgs/{org}/teams`, `/api/v1/user/keys`. The authenticated user's own resources live
  under `/api/v1/user/...` and `/api/v1/me`; there is no `/users/{username}` write surface.
- JSON field names are `snake_case`. Timestamps are RFC 3339 in UTC. Identifiers in paths are the
  human names (owner, repository, team, label) or the per-repository number (issues, milestones);
  opaque public IDs appear only where no human name exists, such as notification threads and SSH
  keys.
- Methods carry their usual meaning: `GET` reads, `POST` creates or triggers, `PUT` replaces a
  membership or setting wholesale, `PATCH` updates named fields, `DELETE` removes. A `POST` that
  creates a resource returns `201` with the resource; other successful writes return the updated
  resource or `204` when there is nothing to return.

## Authentication and authorization

- A request authenticates with the browser session cookie or the same session token as an
  `Authorization: Bearer` value; one handler set serves both. Personal access tokens are the
  phase 4 credential and will use the same bearer slot.
- State-changing requests made with the cookie must carry the session-bound `X-CSRF-Token`
  header; it is verified before the handler runs.
- Authorization is decided in the shared application services, not in handlers, so the API, the
  web pages, Git over HTTPS, and Git over SSH reach the same decision for the same principal.
- A resource the caller cannot see answers `404`, not `403`: the API does not confirm the
  existence of private repositories, organizations, or issues to callers without access.

## Errors

Every error response is one JSON shape:

```json
{
  "message": "validation failed",
  "errors": [
    { "resource": "Issue", "field": "title", "code": "missing_field", "message": "title is required" }
  ]
}
```

- `message` is always present and human-readable. `errors` is present only for field-level
  validation failures; each entry names the `resource`, `field`, a machine-readable `code`, and a
  `message`. Clients branch on the HTTP status and, within validation failures, on `code` —
  never on message text.
- Status codes: `400` malformed JSON or unknown field, `401` not authenticated, `403`
  authenticated but not permitted (where existence is not secret), `404` not found or not
  visible, `409` conflict such as a duplicate name or fingerprint, `422` validation failure with
  field errors, `503` readiness only.
- Error bodies never contain database errors, tokens, filesystem paths, or stack traces, and a
  credential failure does not vary its message with the reason.
- Request bodies are capped at 64 KiB; a larger body is refused rather than truncated.

## Pagination

- List endpoints accept `page` (1-based, default 1) and `per_page` (default 30, maximum 100).
  A non-integer or below-1 value is a validation error; a `per_page` above the maximum is
  clamped, not rejected.
- Responses carry a `Link` header with `first`, `prev`, and `next` relations when those pages
  exist. Clients follow the header rather than constructing page URLs.
- Conversation-shaped lists (issue comments) page by keyset cursor instead: the response links
  to the next slice with a `before` cursor, because a page number would have to be translated by
  walking from the start. The parameter name and the `Link` header convention are the same.

## Caching

- API responses are `Cache-Control: no-store`. An authenticated response must not be stored by a
  shared cache, and an error can reveal whether a resource exists. Conditional-request support
  (ETags) is phase 4 work and will be additive.

## Deprecation

- Nothing in `/api/v1` is removed without a replacement in the same version or a new version
  prefix. When an endpoint or field is deprecated, it keeps working, the deprecation is recorded
  here with the replacement, and removal happens only in the next version.
- The event type strings in [events.md](events.md) are part of this contract: audit and webhook
  consumers may branch on them, so a type string is never renamed in place.

## Current surface

The versioned surface covers: the current user and their repositories and SSH keys;
organizations, memberships, teams, nested teams, and outside collaborators; repositories,
collaborators and their permission, commits, contents, forks, and transfer; issues, comments
and their history, labels, milestones, task lists, reactions, timeline, and transfer;
notification inbox, thread subscriptions, and email settings; organization and repository
activity events; and invitations. Signed email reply and unsubscribe links live outside
`/api/v1` at `/email/reply` and `/email/unsubscribe`, because they are capability URLs for mail
clients, not API resources.

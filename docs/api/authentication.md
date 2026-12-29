# Authentication

API requests may use `Authorization: Bearer <token>` or `Authorization: token <token>`. Personal access tokens are returned once when created and are never returned by metadata endpoints. A session cookie is accepted for same-origin browser requests. Public repository reads may omit credentials. A request for a private resource returns the same not-found response as an unknown resource.

```sh
curl -sS -H 'Authorization: Bearer YOUR_TOKEN' \
  https://gitnest.example/api/v1/user
```

State-changing browser requests also carry the session-bound `X-CSRF-Token`. Personal access tokens, OAuth access tokens, and installation tokens are API credentials and do not use browser CSRF.


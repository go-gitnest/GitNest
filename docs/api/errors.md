# Errors

Errors use one JSON envelope. `message` is always present. Validation responses add `errors` entries containing `resource`, `field`, `code`, and `message`. `documentation_url` points to this API reference. Internal identifiers, SQL text, stack traces, credentials, and repository contents are never included.

The documented status classes are `401` for missing or invalid authentication, `403` for an authenticated refusal, `404` for an absent or undiscoverable resource, `409` for a state conflict, `422` for validation, and `429` for a throttled request.

```sh
curl -sS -H 'Accept: application/json' \
  https://gitnest.example/api/v1/repos/acme/missing
```


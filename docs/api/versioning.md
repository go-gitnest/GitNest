# Versioning

The public REST prefix is `/api/v1`. Clients may send `X-GitHub-Api-Version: 2022-11-28`, which negotiates the same `v1` shape. A client that cannot set headers may use a supported date-style path prefix. An unknown version is rejected before the handler runs with a `400` error envelope. Within a supported version, JSON fields are additive and clients must ignore fields they do not know.

JSON-to-struct fidelity is guaranteed for every supported version. JSON keys use the documented `snake_case` spelling, timestamps are UTC RFC 3339 values, and explicit nullable fields remain JSON `null` rather than being silently converted to an empty value.

```sh
curl -sS -H 'X-GitHub-Api-Version: 2022-11-28' \
  https://gitnest.example/api/v1/user
```


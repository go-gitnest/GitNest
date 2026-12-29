# Conditional requests

Resource reads carry a strong `ETag` derived from the resource version and content. Repeating a read with `If-None-Match` returns `304` with an empty body while the representation is unchanged. Mutations that require an edit precondition accept `If-Match` and return `412` when the value is stale. Collection reads also honor `If-Modified-Since`.

```sh
curl -i -H 'If-None-Match: "resource-etag"' \
  https://gitnest.example/api/v1/repos/acme/widgets
```


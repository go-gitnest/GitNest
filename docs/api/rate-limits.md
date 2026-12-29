# Rate limits

Every API response carries `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset`, `X-RateLimit-Used`, and `X-RateLimit-Resource`. Authenticated credentials, app installations, and anonymous source addresses use separate persisted buckets. A request that cannot proceed before the reset returns `403` with `Retry-After`.

```sh
curl -i -H 'Authorization: Bearer YOUR_TOKEN' \
  https://gitnest.example/api/v1/notifications
```


# Pagination

REST collections accept `page` starting at 1 and `per_page`. The default is 30 and a value above 100 is clamped to 100. A collection that has another page returns a `Link` header with `rel="next"`. `first` and `prev` are included when they apply. An empty page is a valid response.

GraphQL collections use `first` and opaque `after` cursors. Connections expose `nodes`, `edges`, and `pageInfo`. Cursors are implementation values and must be treated as opaque.

```sh
curl -sS 'https://gitnest.example/api/v1/repos/acme/widgets/issues?page=2&per_page=30'
```


# GitNest API reference

This page is generated from [openapi.json](openapi.json). The supported JSON versions preserve field names and types. Clients must ignore additive unknown fields. Read the topic pages for [authentication](authentication.md), [pagination](pagination.md), [conditional requests](conditional-requests.md), [rate limits](rate-limits.md), [errors](errors.md), [versioning](versioning.md), [deprecation](deprecation.md), [webhook verification](webhook-verification.md), and [app authentication](app-authentication.md).

## app

### GET `/api/v1/app`

GET /api/v1/app

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/app"
```

### GET `/api/v1/app/installations`

GET /api/v1/app/installations

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/app/installations"
```

### DELETE `/api/v1/app/installations/{installation}`

DELETE /api/v1/app/installations/{installation}

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' -X DELETE "http://localhost:8080/api/v1/app/installations/${installation}"
```

### GET `/api/v1/app/installations/{installation}`

GET /api/v1/app/installations/{installation}

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/app/installations/${installation}"
```

### POST `/api/v1/app/installations/{installation}/access_tokens`

POST /api/v1/app/installations/{installation}/access_tokens

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' -X POST -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/app/installations/${installation}/access_tokens"
```

### PATCH `/api/v1/app/installations/{installation}/repositories`

PATCH /api/v1/app/installations/{installation}/repositories

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' -X PATCH -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/app/installations/${installation}/repositories"
```

### DELETE `/api/v1/app/installations/{installation}/suspended`

DELETE /api/v1/app/installations/{installation}/suspended

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' -X DELETE "http://localhost:8080/api/v1/app/installations/${installation}/suspended"
```

### PUT `/api/v1/app/installations/{installation}/suspended`

PUT /api/v1/app/installations/{installation}/suspended

```sh
installation='INSTALLATION'; curl -sS -H 'Accept: application/json' -X PUT -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/app/installations/${installation}/suspended"
```


## apps

### POST `/api/v1/apps`

POST /api/v1/apps

```sh
curl -sS -H 'Accept: application/json' -X POST -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/apps"
```

### GET `/api/v1/apps/{app}`

GET /api/v1/apps/{app}

```sh
app='APP'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/apps/${app}"
```

### POST `/api/v1/apps/{app}/installations`

POST /api/v1/apps/{app}/installations

```sh
app='APP'; curl -sS -H 'Accept: application/json' -X POST -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/apps/${app}/installations"
```


## installation

### GET `/api/v1/installation/repositories`

GET /api/v1/installation/repositories

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/installation/repositories"
```

### DELETE `/api/v1/installation/token`

DELETE /api/v1/installation/token

```sh
curl -sS -H 'Accept: application/json' -X DELETE "http://localhost:8080/api/v1/installation/token"
```


## notifications

### GET `/api/v1/notifications`

GET /api/v1/notifications

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/notifications"
```


## orgs

### GET `/api/v1/orgs/{org}`

GET /api/v1/orgs/{org}

```sh
org='acme'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/orgs/${org}"
```

### GET `/api/v1/orgs/{org}/oauth-authorizations`

GET /api/v1/orgs/{org}/oauth-authorizations

```sh
org='acme'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/orgs/${org}/oauth-authorizations"
```

### GET `/api/v1/orgs/{org}/teams`

GET /api/v1/orgs/{org}/teams

```sh
org='acme'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/orgs/${org}/teams"
```


## repos

### GET `/api/v1/repos/{owner}/{repo}`

GET /api/v1/repos/{owner}/{repo}

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}"
```

### GET `/api/v1/repos/{owner}/{repo}/branches/{branch}`

GET /api/v1/repos/{owner}/{repo}/branches/{branch}

```sh
owner='acme'; repo='widgets'; branch='main'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/branches/${branch}"
```

### GET `/api/v1/repos/{owner}/{repo}/collaborators`

GET /api/v1/repos/{owner}/{repo}/collaborators

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/collaborators"
```

### GET `/api/v1/repos/{owner}/{repo}/commits/{sha}`

GET /api/v1/repos/{owner}/{repo}/commits/{sha}

```sh
owner='acme'; repo='widgets'; sha='HEAD'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/commits/${sha}"
```

### GET `/api/v1/repos/{owner}/{repo}/git/blobs/{sha}`

GET /api/v1/repos/{owner}/{repo}/git/blobs/{sha}

```sh
owner='acme'; repo='widgets'; sha='HEAD'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/git/blobs/${sha}"
```

### GET `/api/v1/repos/{owner}/{repo}/git/trees/{sha}`

GET /api/v1/repos/{owner}/{repo}/git/trees/{sha}

```sh
owner='acme'; repo='widgets'; sha='HEAD'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/git/trees/${sha}"
```

### GET `/api/v1/repos/{owner}/{repo}/issues`

GET /api/v1/repos/{owner}/{repo}/issues

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/issues"
```

### GET `/api/v1/repos/{owner}/{repo}/issues/{number}/comments`

GET /api/v1/repos/{owner}/{repo}/issues/{number}/comments

```sh
owner='acme'; repo='widgets'; number='1'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/issues/${number}/comments"
```

### GET `/api/v1/repos/{owner}/{repo}/labels`

GET /api/v1/repos/{owner}/{repo}/labels

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/labels"
```

### GET `/api/v1/repos/{owner}/{repo}/milestones`

GET /api/v1/repos/{owner}/{repo}/milestones

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/milestones"
```

### GET `/api/v1/repos/{owner}/{repo}/pulls`

GET /api/v1/repos/{owner}/{repo}/pulls

```sh
owner='acme'; repo='widgets'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/pulls"
```

### GET `/api/v1/repos/{owner}/{repo}/pulls/{number}/comments`

GET /api/v1/repos/{owner}/{repo}/pulls/{number}/comments

```sh
owner='acme'; repo='widgets'; number='1'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/pulls/${number}/comments"
```

### GET `/api/v1/repos/{owner}/{repo}/pulls/{number}/reviews`

GET /api/v1/repos/{owner}/{repo}/pulls/{number}/reviews

```sh
owner='acme'; repo='widgets'; number='1'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/pulls/${number}/reviews"
```

### GET `/api/v1/repos/{owner}/{repo}/tags/{tag}`

GET /api/v1/repos/{owner}/{repo}/tags/{tag}

```sh
owner='acme'; repo='widgets'; tag='TAG'; curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/repos/${owner}/${repo}/tags/${tag}"
```


## user

### GET `/api/v1/user`

GET /api/v1/user

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/user"
```

### GET `/api/v1/user/authorized-apps`

GET /api/v1/user/authorized-apps

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/user/authorized-apps"
```

### DELETE `/api/v1/user/authorized-apps/{client_id}`

DELETE /api/v1/user/authorized-apps/{client_id}

```sh
client_id='CLIENT_ID'; curl -sS -H 'Accept: application/json' -X DELETE "http://localhost:8080/api/v1/user/authorized-apps/${client_id}"
```

### POST `/api/v1/user/oauth-apps`

POST /api/v1/user/oauth-apps

```sh
curl -sS -H 'Accept: application/json' -X POST -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/user/oauth-apps"
```

### GET `/api/v1/user/tokens`

GET /api/v1/user/tokens

```sh
curl -sS -H 'Accept: application/json' "http://localhost:8080/api/v1/user/tokens"
```

### POST `/api/v1/user/tokens`

POST /api/v1/user/tokens

```sh
curl -sS -H 'Accept: application/json' -X POST -H 'Content-Type: application/json' -d '{}' "http://localhost:8080/api/v1/user/tokens"
```

### DELETE `/api/v1/user/tokens/{token}`

DELETE /api/v1/user/tokens/{token}

```sh
token='TOKEN'; curl -sS -H 'Accept: application/json' -X DELETE "http://localhost:8080/api/v1/user/tokens/${token}"
```


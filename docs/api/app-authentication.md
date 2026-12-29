# App authentication

GitHub App-style integrations authenticate with a short-lived RS256 JWT signed by the registered private key. The JWT authenticates the app, not a user. An installation access token is then minted for the selected repositories and permissions, expires within one hour, and can be revoked independently. Installation tokens use the same repository authorization service as sessions and personal access tokens.

```sh
curl -sS -X POST \
  -H 'Authorization: Bearer APP_JWT' \
  https://gitnest.example/api/v1/app/installations/INSTALLATION_ID/access_tokens
```

Private keys, client secrets, installation tokens, and webhook secrets are never included in logs or metadata responses.


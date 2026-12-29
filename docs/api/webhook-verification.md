# Webhook verification

Webhook receivers verify `X-Hub-Signature-256` as `sha256=` followed by an HMAC-SHA256 digest over the exact bytes received. Compare the digest with a constant-time operation before parsing the JSON. HMAC-SHA1 is a compatibility option and may be disabled. Never re-serialize the payload before checking its signature.

```go
mac := hmac.New(sha256.New, secret)
mac.Write(rawBody)
expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
valid := hmac.Equal([]byte(expected), []byte(request.Header.Get("X-Hub-Signature-256")))
```


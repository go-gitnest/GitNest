package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/config"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
	"golang.org/x/crypto/ssh"
)

func TestRunSSHRequiresAnOperatorHostKey(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing-key")} {
		if err := RunSSH(t.Context(), config.Config{SSHHostKeyPath: path}); err == nil || !strings.Contains(err.Error(), config.EnvSSHHostKeyPath) {
			t.Fatalf("RunSSH for host key %q = %v", path, err)
		}
	}
	path := filepath.Join(t.TempDir(), "bad-key")
	if err := os.WriteFile(path, []byte("malformed host key"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RunSSH(t.Context(), config.Config{SSHHostKeyPath: path}); err == nil || !strings.Contains(err.Error(), config.EnvSSHHostKeyPath) {
		t.Fatalf("RunSSH with invalid host key = %v", err)
	}
}

func TestSSHKeySettingsAndAPI(t *testing.T) {
	base, _, _ := runningInstance(t)
	const collection = "/api/v1/user/keys"
	const settings = "/settings/ssh"
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	request := func(method, path, contentType, body string, session *accountSession, csrf string) (int, string, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if session != nil {
			r.AddCookie(&http.Cookie{Name: api.SessionCookie, Value: session.cookie})
		}
		if csrf != "" {
			r.Header.Set(api.CSRFTokenHeader, csrf)
		}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(payload), response.Header.Get("Cache-Control")
	}
	if status, _, _ := request(http.MethodGet, collection, "", "", nil, ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API list = %d", status)
	}
	if status, _, _ := request(http.MethodGet, settings, "", "", nil, ""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated settings page = %d", status)
	}
	session, response, _ := signIn(t, base, "root", endToEndPassword)
	if response.StatusCode != http.StatusOK || session.csrf == "" {
		t.Fatalf("sign in = %d", response.StatusCode)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	keyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	keyJSON, err := json.Marshal(map[string]string{"title": "workstation", "key": keyLine})
	if err != nil {
		t.Fatal(err)
	}
	if status, _, _ := request(http.MethodPost, collection, "application/json", string(keyJSON), session, ""); status != http.StatusForbidden {
		t.Fatalf("API register without CSRF = %d", status)
	}
	if status, _, _ := request(http.MethodPost, collection, "application/json", `{"title":"workstation","key":"bad key"}`, session, session.csrf); status != http.StatusUnprocessableEntity {
		t.Fatalf("API register malformed key = %d", status)
	}
	status, body, _ := request(http.MethodPost, collection, "application/json", string(keyJSON), session, session.csrf)
	var created struct {
		ID          string `json:"id"`
		Key         string `json:"key"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || status != http.StatusCreated || created.ID == "" ||
		created.Key != keyLine || created.Fingerprint != ssh.FingerprintSHA256(key) {
		t.Fatalf("API register = %d, %s (%v)", status, body, err)
	}
	if status, _, _ := request(http.MethodPost, collection, "application/json", string(keyJSON), session, session.csrf); status != http.StatusConflict {
		t.Fatalf("API register duplicate = %d", status)
	}
	if status, body, _ := request(http.MethodGet, collection, "", "", session, ""); status != http.StatusOK || !strings.Contains(body, created.ID) {
		t.Fatalf("API list = %d, %s", status, body)
	}
	status, html, cache := request(http.MethodGet, settings, "", "", session, "")
	// html/template escapes "+" in the base64 fingerprint as &#43;, so accept
	// either rendering of the same fingerprint.
	visible := strings.Contains(html, created.Fingerprint) ||
		strings.Contains(html, strings.ReplaceAll(created.Fingerprint, "+", "&#43;"))
	if status != http.StatusOK || cache != "private, no-store" || !strings.Contains(html, "workstation") || !visible {
		t.Fatalf("settings list = %d, cache %q, visible key %t", status, cache, visible)
	}
	match := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(html)
	if len(match) != 2 {
		t.Fatal("settings did not render a CSRF token")
	}
	form := url.Values{"action": {"revoke"}, "key_id": {created.ID}}
	if status, _, _ := request(http.MethodPost, settings, "application/x-www-form-urlencoded", form.Encode(), session, ""); status != http.StatusForbidden {
		t.Fatalf("form revoke without CSRF = %d", status)
	}
	form.Set("csrf_token", match[1])
	if status, _, _ := request(http.MethodPost, settings, "application/x-www-form-urlencoded", form.Encode(), session, ""); status != http.StatusSeeOther {
		t.Fatalf("form revoke = %d", status)
	}
	status, html, _ = request(http.MethodGet, settings, "", "", session, "")
	if status != http.StatusOK || !strings.Contains(html, "Revoked") || strings.Contains(html, `value="revoke"`) {
		t.Fatalf("revoked settings list = %d, revoked %t", status, strings.Contains(html, "Revoked"))
	}
}

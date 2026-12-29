package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
)

func TestActionSecretsRoutesNeverReturnValuesAndKeepCallerIdentity(t *testing.T) {
	f := newAppCredentialFixture(t)
	actor := repository.User(f.actor.ID, false)
	repo, err := f.repos.Create(t.Context(), repository.CreateInput{
		Actor: actor, OwnerID: actor.UserID, Name: "public-actions", Visibility: repository.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := actions.NewMemoryActionSecretStore()
	service := actions.NewSecretServiceWithInstanceKey(store, strings.Repeat("k", 32)).WithRepositoryAuthorization(f.repos)
	api.RegisterActionSecrets(f.mux, f.accounts, f.accounts, f.repos, service)
	path := "/api/v1/repos/" + f.actor.Username + "/" + repo.Name + "/actions"
	const oldValue = "fixture-value-before-rotation"
	const newValue = "fixture-value-after-rotation"

	created := f.request(t, http.MethodPost, path+"/secrets", `{"name":"API_TOKEN","value":"`+oldValue+`"}`, "", true, http.StatusCreated)
	rotated := f.request(t, http.MethodPut, path+"/secrets/API_TOKEN", `{"value":"`+newValue+`"}`, "", true, http.StatusCreated)
	listed := f.request(t, http.MethodGet, path+"/secrets", "", "", true, http.StatusOK)
	f.request(t, http.MethodGet, path+"/secrets/API_TOKEN", "", "", true, http.StatusMethodNotAllowed)
	f.request(t, http.MethodGet, path+"/secrets", "", "", false, http.StatusNotFound)
	f.request(t, http.MethodPut, path+"/secrets/API_TOKEN", `{"value":"unauthorized"}`, "", false, http.StatusNotFound)
	f.request(t, http.MethodPost, path+"/secrets", `{"name":"API_TOKEN","value":"unauthorized"}`, "", false, http.StatusNotFound)
	f.request(t, http.MethodPut, path+"/variables/REGION", `{"value":"west"}`, "", false, http.StatusNotFound)
	f.request(t, http.MethodPut, path+"/variables/REGION", `{"value":"west"}`, "", true, http.StatusCreated)
	variables := f.request(t, http.MethodGet, path+"/variables", "", "", true, http.StatusOK)
	if !strings.Contains(variables.Body.String(), `"value":"west"`) {
		t.Fatal("variable list omitted its value")
	}
	for _, response := range []*httptest.ResponseRecorder{created, rotated, listed, variables} {
		body := response.Body.String()
		if strings.Contains(body, oldValue) || strings.Contains(body, newValue) || strings.Contains(body, "encrypted_value") {
			t.Fatal("an Actions response exposed a secret")
		}
	}
	var first, updated actions.SecretMetadata
	decodeInto(t, created, &first)
	decodeInto(t, rotated, &updated)
	if first.ID == "" || first.ID != updated.ID || !strings.Contains(listed.Body.String(), `"API_TOKEN"`) {
		t.Fatal("rotation did not preserve the write-only secret's identity")
	}
	resolved, err := service.ResolveForJob(t.Context(), repo.ID, "", "", false)
	if err != nil || resolved.Values["API_TOKEN"] != newValue {
		t.Fatalf("the rotated value was not stored, err=%v", err)
	}
}

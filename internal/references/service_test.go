package references

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/markdown"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestClosingKeywordsInProse(t *testing.T) {
	for _, word := range strings.Fields("close closes closed fix fixes fixed resolve resolves resolved") {
		refs := Extract("See #1, " + strings.ToUpper(word) + ": Owner/re_po#2 and #3")
		if len(refs) != 3 || refs[0].Closing || !refs[1].Closing || refs[2].Closing {
			t.Errorf("%s yielded %+v", word, refs)
		}
	}
	for _, text := range []string{
		"prefixes #1, discloses #2, unresolve #3",
		"> Fixes #1\ncloses #2\n> > resolved #3",
		"- > closes #4",
		"She wrote \"please fix #1\" and 'resolve #2'.",
		"~~~md\ncloses #1\n~~~",
		"    closes #1\n    resolves #2",
		"- ```\n  fixes #1\n  ```",
		"Here is `a sample\ncloses #1`.",
		"[fixes #1](/other) and ![close #2](image)",
	} {
		for _, ref := range Extract(text) {
			if ref.Closing {
				t.Errorf("%q would close %s", text, ref.String())
			}
		}
	}
	refs := Extract("> Fixes #1\n\nFixes #2")
	if len(refs) != 2 || refs[0].Closing || !refs[1].Closing {
		t.Fatalf("a quote is a link only, prose after it can close: %+v", refs)
	}
}

type directory map[string]identity.User

func (d directory) OwnerByUsername(_ context.Context, name string) (identity.User, error) {
	if user, ok := d[identity.FoldName(name)]; ok {
		return user, nil
	}
	return identity.User{}, identity.ErrInvalidCredentials
}

type grants map[string]string

func (g grants) Require(_ context.Context, actor repository.Principal, id string, level repository.Level) (repository.Repository, repository.Level, error) {
	if g[actor.UserID] != id || level != repository.LevelRead {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	return repository.Repository{ID: id, Name: id}, repository.LevelRead, nil
}

func (g grants) Resolve(ctx context.Context, actor repository.Principal, owner, name string) (repository.Repository, repository.Level, error) {
	return g.Require(ctx, actor, name, repository.LevelRead)
}

func TestMentionsAndReferencesRespectCurrentAccess(t *testing.T) {
	ctx := context.Background()
	users := directory{
		"ann-2":    {ID: "a", Username: "Ann-2", Status: identity.StatusActive},
		"bob":      {ID: "b", Username: "Bob", Status: identity.StatusActive},
		"disabled": {ID: "d", Username: "Disabled", Status: identity.StatusDisabled},
	}
	access := grants{"a": "local", "d": "local", "viewer": "secret"}
	service := NewService(users, access)
	local := Local{RepositoryID: "local", OwnerName: "Bob", RepositoryName: "local", IssueNumber: 5, BasePath: "/git"}
	actor := repository.User("viewer", false)
	body := "@ann-2 @ANN-2 @bob @absent @disabled #1 #5 Bob/secret#7\n\n" +
		"me@ann-2.example @ann-2/team \\@ann-2 @ann-2_bad @ann-2--bad `@ann-2 #2` [@ann-2 #3](/x)\n\n" +
		"~~~\n@ann-2 #4\n~~~"
	links, err := service.Prepare(ctx, actor, local.RepositoryID, body)
	if err != nil || !slices.Equal(links.MentionIDs, []string{"a"}) || len(links.References) != 3 ||
		links.References[0].TargetRepositoryID != "local" || links.References[2].TargetRepositoryID != "secret" {
		t.Fatalf("resolved links = %+v, %v", links, err)
	}
	renderer := markdown.NewEmbedded()
	render := func(actor repository.Principal) string {
		return string(renderer.Render(service.Linkify(ctx, actor, local, body)))
	}
	allowed := render(actor)
	if strings.Count(allowed, `href="/git/Ann-2"`) != 2 || !strings.Contains(allowed, `href="/git/Bob/secret/issues/7"`) ||
		!strings.Contains(allowed, `href="/git/Bob/local/issues/1"`) || strings.Contains(allowed, "/issues/5") ||
		!strings.Contains(allowed, "@bob @absent @disabled") {
		t.Fatalf("unexpected links: %s", allowed)
	}
	delete(access, "a")
	denied := render(repository.Anonymous())
	if strings.Contains(denied, "/git/Ann-2") || strings.Contains(denied, "/secret/issues/") ||
		!strings.Contains(denied, "Bob/secret#7") || !strings.Contains(denied, "@ann-2 @ANN-2") {
		t.Fatalf("links survived loss of access: %s", denied)
	}
	links, err = service.Prepare(ctx, repository.User("stranger", false), local.RepositoryID, body)
	if err != nil || len(links.MentionIDs) != 0 || len(links.References) != 2 {
		t.Fatalf("unreadable targets in recorded set: %+v, %v", links, err)
	}
}

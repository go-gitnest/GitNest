package app

import (
	"net/http"
	"strings"
	"testing"
)

func TestIssueAndCommentReactionsAndTasks(t *testing.T) {
	w := issueInstance(t)
	api := w.issuesPath()
	pagePath := "/alice/public-repo/issues/1"
	post := func(path, body string, want int, contains string) {
		t.Helper()
		status, _, payload := w.send(t, http.MethodPost, api+path, body)
		if status != want || !strings.Contains(string(payload), contains) {
			t.Fatalf("%s: %d %s", path, status, payload)
		}
	}
	post("", `{"title":"Checklists","body":"- [ ] issue"}`, 201, `"total":1`)
	post("/1/comments", `{"body":"- [ ] comment"}`, 201, `"total":1`)
	for _, path := range []string{"/1", "/1/comments/1"} {
		post(path+"/reactions", `{"emoji":"unknown"}`, 422, "")
		post(path+"/reactions", `{"emoji":"heart"}`, 200, `"reacted":true`)
		status, body, _ := getText(t, api+path+"/reactions")
		if status != 200 || !strings.Contains(body, `"count":1,"reacted":false`) {
			t.Fatalf("anonymous: %d %s", status, body)
		}
		post(path+"/tasks/0", `{"version":1}`, 200, `"completed":1`)
		post(path+"/tasks/0", `{"version":1}`, 409, "")
		post(path+"/tasks/1", `{"version":2}`, 422, "")
	}
	for _, action := range []string{"task", "reaction"} {
		for _, comment := range []string{"", "1"} {
			status, page, _ := getTextWithCookie(t, w.base+pagePath, w.cookie)
			if status != 200 || !strings.Contains(page, `name="action" value="`+action+`"`) {
				t.Fatalf("missing %s form: %d", action, status)
			}
			if action == "task" && comment == "" && (strings.Count(page, "Tasks 1/1 (100%)") != 2 || strings.Count(page, `aria-pressed="true"`) != 2) {
				t.Fatalf("missing progress or reactions: %s", page)
			}
			resp := w.postForm(t, pagePath, map[string]string{"csrf_token": csrfFromPage(t, page), "action": action, "version": "2", "task": "0", "emoji": "heart", "comment_number": comment})
			body := bodyOf(t, resp)
			if resp.StatusCode != 303 {
				t.Fatalf("form %s: %d %s", action, resp.StatusCode, body)
			}
		}
	}
	_, page, _ := getText(t, w.base+pagePath)
	if strings.Count(page, "Tasks 0/1 (0%)") != 2 || strings.Contains(page, "heart (1)") || !strings.Contains(page, "Earlier versions") {
		t.Fatalf("missing updates or history: %s", page)
	}
	w.cookie = ""
	post("/1/reactions", `{"emoji":"heart"}`, 401, "")
	post("/1/tasks/0", `{"version":3}`, 403, "")
}

func TestIssueTransferRedirects(t *testing.T) {
	w := issueInstance(t)
	public := "/alice/public-repo/issues/"
	private := "/alice/private-repo/issues/"
	api := "/api/v1/repos"
	for _, path := range []string{private, public} {
		if status, _, body := w.send(t, "POST", w.base+api+strings.TrimSuffix(path, "/"), `{"title":"Move me"}`); status != 201 {
			t.Fatalf("create: %d %s", status, body)
		}
	}
	status, headers, body := w.send(t, "POST", w.base+api+public+"1/transfer", `{"destination":"alice/private-repo"}`)
	if status != 200 || headers.Get("Location") != api+private+"2" || !strings.Contains(string(body), `"number":2`) {
		t.Fatalf("move: %d %s %s", status, headers.Get("Location"), body)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	check := func(path, cookie string, want int, location string) {
		t.Helper()
		req, err := http.NewRequest("GET", w.base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", cookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want || resp.Header.Get("Location") != location {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	check(public+"1", "", 404, "")
	check(api+public+"1", "", 404, "")
	check(public+"1", w.cookie, 301, private+"2?outcome=moved")
	check(api+public+"1", w.cookie, 301, api+private+"2")
	status, page, _ := getTextWithCookie(t, w.base+public+"1", w.cookie)
	if status != 200 || !strings.Contains(page, "This issue moved") || !strings.Contains(page, `name="destination"`) {
		t.Fatalf("moved notice: %d %s", status, page)
	}
	resp := w.postForm(t, private+"2", map[string]string{"action": "transfer", "destination": "alice/public-repo", "csrf_token": csrfFromPage(t, page)})
	defer resp.Body.Close()
	if resp.StatusCode != 303 || resp.Header.Get("Location") != public+"2?outcome=moved" {
		t.Fatalf("move back: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	check(public+"1", "", 301, public+"2?outcome=moved")
	check(private+"2", "", 404, "")
	check(api+private+"2", w.cookie, 301, api+public+"2")
}

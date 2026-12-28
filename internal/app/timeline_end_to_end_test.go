package app

import (
	"net/http"
	"strings"
	"testing"
)

func TestIssueTimelineRespectsBothRepositories(t *testing.T) {
	w := issueInstance(t)
	public := w.issuesPath()
	private := w.base + "/api/v1/repos/alice/private-repo/issues"
	for _, write := range []struct{ path, body string }{
		{public, `{"title":"Public target"}`},
		{private, `{"title":"Private source","body":"alice/public-repo#1"}`},
		{public, `{"title":"Public source","body":"@alice fixes #1 and alice/private-repo#1"}`},
		{public + "/2/comments", `{"body":"@alice see #1 and alice/private-repo#1"}`},
	} {
		if status, _, body := w.send(t, http.MethodPost, write.path, write.body); status != http.StatusCreated {
			t.Fatalf("create: %d %s", status, body)
		}
	}
	pageURL := w.base + "/alice/public-repo/issues/2"
	status, page, _ := getTextWithCookie(t, pageURL, w.cookie)
	if status != 200 || strings.Count(page, `href="/alice/private-repo/issues/1"`) != 4 ||
		strings.Count(page, `href="/alice">@alice</a>`) != 2 ||
		!strings.Contains(page, `href="/alice/public-repo/issues/1">#1</a>`) {
		t.Fatalf("missing body, comment or timeline links: %d %s", status, page)
	}
	// Exercise the Markdown cache with a second viewer and the very same text.
	status, page, _ = getText(t, pageURL)
	if status != 200 || strings.Contains(page, "/alice/private-repo/") || !strings.Contains(page, "alice/private-repo#1") {
		t.Fatalf("anonymous rendering: %d %s", status, page)
	}
	status, page, _ = getText(t, w.base+"/alice/public-repo/issues/1")
	if status != 200 || strings.Contains(page, "private-repo") || !strings.Contains(page, "Referenced by") ||
		!strings.Contains(page, `href="/alice/public-repo/issues/2#issuecomment-1"`) {
		t.Fatalf("incoming timeline: %d %s", status, page)
	}
	status, entries := getJSONList(t, public+"/1/timeline", w.cookie)
	if status != 200 || len(entries) != 4 || entries[0]["event"] != "opened" ||
		entries[1]["event"] != "cross-referenced" || entries[3]["comment_number"] != float64(1) {
		t.Fatalf("owner timeline: %d %+v", status, entries)
	}
	status, body, headers := getText(t, public+"/1/timeline?per_page=3")
	if status != 200 || strings.Contains(body, "private-repo") || headers.Get("Link") != "" ||
		strings.Count(body, "cross-referenced") != 2 || strings.Contains(body, w.public.row.ID) {
		t.Fatalf("anonymous timeline: %d %s %s", status, body, headers.Get("Link"))
	}
	status, entries = getJSONList(t, public+"/2/timeline", "")
	if status != 200 || len(entries) != 4 || entries[1]["event"] != "referenced" || entries[2]["event"] != "commented" {
		t.Fatalf("outgoing timeline: %d %+v", status, entries)
	}
	if status, _, _ := getText(t, private+"/1/timeline"); status != 404 {
		t.Fatalf("anonymous private timeline = %d", status)
	}
}

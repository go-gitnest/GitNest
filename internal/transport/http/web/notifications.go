package web

import (
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type subscriptionForm struct {
	notifications.Subscription
	Action string
	CSRF   string
	Back   string
}

type notificationThreadView struct {
	notifications.Thread
	IssueHref    string
	ThreadHref   string
	Subscription subscriptionForm
	Events       []notifications.Notification
}

type notificationsView struct {
	*page
	InboxHref string
	Rows      []notificationThreadView
	Detail    bool
	Unread    bool
	Back      string
	CSRF      string
	OlderHref string
	NewerHref string
}

func (h *Handler) WithNotifications(service *notifications.Service) *Handler {
	h.notifications = service
	return h
}

func (h *Handler) registerNotifications(mux *http.ServeMux) {
	mux.HandleFunc("GET /notifications", h.notificationInbox)
	mux.HandleFunc("GET /notifications/{thread_id}", h.notificationInbox)
	if h.csrf != nil {
		mux.HandleFunc("POST /notifications", h.notificationRead)
		mux.HandleFunc("POST /notifications/{thread_id}", h.notificationRead)
		mux.HandleFunc("POST /notifications/{thread_id}/subscription", h.notificationSubscription)
		if h.issues != nil {
			mux.HandleFunc("POST /{owner}/{repo}/issues/{number}/subscription", h.issueSubscription)
		}
	}
}

func (h *Handler) notificationInbox(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	w.Header().Set("Cache-Control", "private, no-store")
	actor := c.viewer()
	if actor.IsAnonymous() {
		notificationError(c, notifications.ErrSignInRequired)
		return
	}
	const size = 30
	pageNum, err := parsePage(r)
	if err != nil || pageNum-1 > math.MaxInt/size {
		notificationError(c, notifications.ErrInvalidChange)
		return
	}
	inbox := h.basePath + "/notifications"
	threadID := r.PathValue("thread_id")
	view := &notificationsView{
		page: &page{
			Title: c.catalogue().T(i18n.IDNotificationsHeading), Locale: c.catalogue().Locale(),
			NoIndex: true, StyleSheets: h.static.versioned(),
		},
		InboxHref: inbox, Detail: threadID != "", Unread: r.URL.Query().Get("unread") == "true",
	}
	base := inbox + "?page="
	if view.Unread {
		view.Back = "unread"
		base = inbox + "?unread=true&page="
	}

	var threads []notifications.Thread
	var events []notifications.Notification
	var hasMore bool
	if view.Detail {
		view.Back = "thread"
		base = inbox + "/" + threadID + "?page="
		result, err := h.notifications.GetThread(r.Context(), actor, threadID, size, (pageNum-1)*size)
		if err != nil {
			notificationError(c, err)
			return
		}
		threads, events, hasMore = []notifications.Thread{result.Thread}, result.Events, result.HasMore
	} else {
		result, err := h.notifications.List(r.Context(), actor, view.Unread, size, (pageNum-1)*size)
		if err != nil {
			notificationError(c, err)
			return
		}
		threads, hasMore = result.Threads, result.HasMore
	}
	form, _ := h.formFor(c)
	view.CSRF = form.CSRF
	for _, thread := range threads {
		threadHref := inbox + "/" + thread.ID
		view.Rows = append(view.Rows, notificationThreadView{
			Thread: thread, ThreadHref: threadHref, Events: events,
			IssueHref: h.basePath + "/" + thread.Owner + "/" + thread.Repository + "/issues/" + strconv.FormatInt(thread.Number, 10),
			Subscription: subscriptionForm{
				Action: threadHref + "/subscription", CSRF: view.CSRF, Back: view.Back, Subscription: thread.Subscription,
			},
		})
	}
	if pageNum > 1 {
		view.NewerHref = base + strconv.Itoa(pageNum-1)
	}
	if hasMore {
		view.OlderHref = base + strconv.Itoa(pageNum+1)
	}
	c.render("notifications.html", view)
}

func (h *Handler) notificationRead(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.notificationForm(c) {
		return
	}
	threadID := r.PathValue("thread_id")
	var err error
	switch r.PostFormValue(formFieldAction) {
	case "read":
		err = h.notifications.MarkRead(r.Context(), c.viewer(), threadID)
	case "read-all":
		if threadID != "" {
			err = notifications.ErrInvalidChange
		} else {
			err = h.notifications.MarkAllRead(r.Context(), c.viewer())
		}
	default:
		err = notifications.ErrInvalidChange
	}
	if err != nil {
		notificationError(c, err)
		return
	}
	h.redirectToInbox(w, r, threadID)
}

func (h *Handler) notificationSubscription(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.notificationForm(c) {
		return
	}
	threadID := r.PathValue("thread_id")
	if h.applySubscription(c, notifications.Target{ThreadID: threadID}) {
		h.redirectToInbox(w, r, threadID)
	}
}

func (h *Handler) issueSubscription(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.notificationForm(c) {
		return
	}
	view, ok := c.resolve(repository.LevelNone)
	if !ok {
		return
	}
	number, ok := formIssueNumber(c)
	if !ok {
		return
	}
	if h.applySubscription(c, notifications.Target{RepositoryID: view.row.ID, Number: number}) {
		http.Redirect(w, r, h.issueHref(view, number), http.StatusSeeOther)
	}
}

func (h *Handler) applySubscription(c requestContext, target notifications.Target) bool {
	var change notifications.Change
	var mode notifications.Mode
	switch c.request.PostFormValue(formFieldAction) {
	case "subscribe":
		mode = notifications.ModeAll
	case "unsubscribe":
		mode = notifications.ModeParticipating
	case "ignore":
		mode = notifications.ModeIgnore
	case "mute", "unmute":
		mute := c.request.PostFormValue(formFieldAction) == "mute"
		change.Muted = &mute
	}
	if mode != "" {
		change.Mode = &mode
	}
	if _, err := h.notifications.SetSubscription(c.request.Context(), c.viewer(), target, change); err != nil {
		notificationError(c, err)
		return false
	}
	return true
}

func (h *Handler) notificationForm(c requestContext) bool {
	c.writer.Header().Set("Cache-Control", "private, no-store")
	c.request.Body = http.MaxBytesReader(c.writer, c.request.Body, 4096)
	if err := c.request.ParseForm(); err != nil {
		notificationError(c, notifications.ErrInvalidChange)
		return false
	}
	return h.requireFormSession(c)
}

func (h *Handler) redirectToInbox(w http.ResponseWriter, r *http.Request, threadID string) {
	href := h.basePath + "/notifications"
	switch r.PostFormValue("back") {
	case "thread":
		if threadID != "" {
			href += "/" + r.PathValue("thread_id")
		}
	case "unread":
		href += "?unread=true"
	}
	http.Redirect(w, r, href, http.StatusSeeOther)
}

func notificationError(c requestContext, err error) {
	switch {
	case errors.Is(err, notifications.ErrNotFound):
		c.notFound()
	case errors.Is(err, notifications.ErrSignInRequired):
		c.renderError(http.StatusUnauthorized, i18n.IDIssuesSignInRequiredTitle, i18n.IDNotificationsSignIn)
	case errors.Is(err, notifications.ErrInvalidChange):
		c.renderError(http.StatusUnprocessableEntity, i18n.IDIssuesBadRequestTitle, i18n.IDNotificationsInvalid)
	default:
		c.unavailable()
	}
}

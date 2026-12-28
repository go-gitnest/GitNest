package web

import (
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/notifications"
)

type emailSettingsPage struct {
	*page
	Settings notifications.EmailSettings
	CSRF     string
	Error    string
}

func (h *Handler) registerEmailSettings(mux *http.ServeMux) {
	mux.HandleFunc("GET /settings/notifications", h.emailSettings)
	mux.HandleFunc("GET /settings/emails", h.emailSettings)
	if h.csrf != nil {
		mux.HandleFunc("POST /settings/notifications", h.emailSettingsPost)
		mux.HandleFunc("POST /settings/emails", h.emailSettingsPost)
	}
}

func (h *Handler) emailSettings(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !c.authenticated() {
		c.renderError(http.StatusUnauthorized, i18n.IDIssuesSignInRequiredTitle, i18n.IDIssuesSignInRequiredBody)
		return
	}
	settings, err := h.notifications.GetEmailSettings(r.Context(), c.viewer())
	if err != nil {
		c.unavailable()
		return
	}
	form, ok := h.formFor(c)
	if !ok {
		c.unavailable()
		return
	}
	c.render("email_settings.html", &emailSettingsPage{
		page:     &page{Title: c.catalogue().T(i18n.IDEmailSettingsHeading), Locale: c.catalogue().Locale(), NoIndex: true, StyleSheets: h.static.versioned()},
		Settings: settings, CSRF: form.CSRF,
	})
}

func (h *Handler) emailSettingsPost(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.requireFormSession(c) {
		return
	}
	digest := notifications.DigestMode(r.PostFormValue("digest_mode"))
	enabled := r.PostFormValue("enabled") != ""
	_, err := h.notifications.UpdateEmailSettings(r.Context(), c.viewer(), notifications.EmailSettingsChange{
		Enabled: &enabled, DigestMode: &digest,
	})
	if err != nil {
		if errors.Is(err, notifications.ErrInvalidEmailSettings) {
			c.renderError(http.StatusUnprocessableEntity, i18n.IDEmailSettingsHeading, i18n.IDEmailSettingsInvalid)
			return
		}
		c.unavailable()
		return
	}
	href := "/settings/notifications"
	http.Redirect(w, r, href, http.StatusSeeOther)
}

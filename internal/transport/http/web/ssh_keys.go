package web

import (
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/identity"
)

type sshKeysPage struct {
	*page
	Keys []identity.SSHKey
	CSRF string
}

func (h *Handler) WithSSHKeys(keys *identity.SSHKeyService) *Handler {
	h.sshKeys = keys
	return h
}

func (h *Handler) sshKeySettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	c := requestContext{handler: h, writer: w, request: r}
	actor := c.user()
	if actor.ID == "" {
		c.renderError(http.StatusUnauthorized, i18n.IDIssuesSignInRequiredTitle, i18n.IDIssuesSignInRequiredBody)
		return
	}
	keys, err := h.sshKeys.List(r.Context(), actor)
	if err != nil {
		c.unavailable()
		return
	}
	form, ok := h.formFor(c)
	if !ok {
		c.unavailable()
		return
	}
	c.render("ssh_keys.html", &sshKeysPage{
		page: &page{Title: c.catalogue().T(i18n.IDSSHKeysHeading), Locale: c.catalogue().Locale(), NoIndex: true, StyleSheets: h.static.versioned()},
		Keys: keys, CSRF: form.CSRF,
	})
}

func (h *Handler) sshKeySettingsPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	c := requestContext{handler: h, writer: w, request: r}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		c.renderError(http.StatusBadRequest, i18n.IDSSHKeysHeading, i18n.IDSSHKeysInvalidForm)
		return
	}
	if !h.requireFormSession(c) {
		return
	}
	actor := c.user()
	request := formRequestContext(r)
	var err error
	switch r.PostFormValue("action") {
	case "register":
		_, err = h.sshKeys.Register(r.Context(), actor, r.PostFormValue("title"), r.PostFormValue("key"), request)
	case "revoke":
		err = h.sshKeys.Revoke(r.Context(), actor, r.PostFormValue("key_id"), request)
	default:
		c.renderError(http.StatusBadRequest, i18n.IDSSHKeysHeading, i18n.IDSSHKeysInvalidForm)
		return
	}
	switch {
	case err == nil:
		http.Redirect(w, r, "/settings/ssh", http.StatusSeeOther)
	case errors.Is(err, identity.ErrInvalidSSHKey):
		c.renderError(http.StatusUnprocessableEntity, i18n.IDSSHKeysHeading, i18n.IDSSHKeysInvalidKey)
	case errors.Is(err, identity.ErrInvalidSSHKeyTitle):
		c.renderError(http.StatusUnprocessableEntity, i18n.IDSSHKeysHeading, i18n.IDSSHKeysInvalidTitle)
	case errors.Is(err, identity.ErrDuplicateSSHKey):
		c.renderError(http.StatusConflict, i18n.IDSSHKeysHeading, i18n.IDSSHKeysDuplicate)
	case errors.Is(err, identity.ErrSSHKeyNotFound):
		c.notFound()
	default:
		c.unavailable()
	}
}

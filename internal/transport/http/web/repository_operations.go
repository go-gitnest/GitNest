package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type repositorySettingsPage struct {
	*resolved
	formStatus
	CSRF          string
	Error         string
	Visibility    string
	DefaultBranch string
	Archived      bool
	IsTemplate    bool
	TransferID    string
	TransferState string
}

type transferPageData struct {
	*page
	formStatus
	CSRF   string
	ID     string
	Status string
	Error  string
}

func (h *Handler) repositorySettings(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	view, ok := c.resolve(repository.LevelAdmin)
	if !ok {
		return
	}
	form, _ := h.formFor(c)
	data := &repositorySettingsPage{resolved: view, CSRF: form.CSRF, Visibility: string(view.row.Visibility), DefaultBranch: view.row.DefaultBranch, Archived: view.row.Archived, IsTemplate: view.row.IsTemplate}
	if transferID := strings.TrimSpace(r.URL.Query().Get("transfer")); transferID != "" {
		if ops, found := h.repositories.(RepositoryOperationsService); found {
			if transfer, err := ops.ViewTransfer(r.Context(), c.viewer(), transferID); err == nil && transfer.RepositoryID == view.row.ID {
				data.TransferID, data.TransferState = transfer.ID, transfer.Status
			}
		}
	}
	c.render("settings.html", data)
}

func (h *Handler) repositorySettingsPost(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	view, ok := c.resolve(repository.LevelAdmin)
	if !ok || !h.requireFormSession(c) {
		return
	}
	if err := r.ParseForm(); err != nil {
		c.renderError(http.StatusRequestEntityTooLarge, i18n.IDIssuesTooLargeTitle, i18n.IDIssuesTooLargeBody)
		return
	}
	ops := h.repositories.(RepositoryOperationsService)
	action := strings.TrimSpace(r.FormValue("action"))
	if action == "transfer" {
		targetName := strings.TrimSpace(r.FormValue("target"))
		target, err := h.owners.OwnerByUsername(r.Context(), targetName)
		if err != nil {
			renderRepositoryOperationError(c, repository.ErrNotFound)
			return
		}
		input := repository.TransferInput{Actor: c.viewer(), RepoID: view.row.ID, Request: formRequestContext(r)}
		if target.IsOrganization {
			input.TargetOrganizationID = target.ID
		} else {
			input.TargetOwnerID = target.ID
		}
		if _, err := ops.InitiateTransfer(r.Context(), input); err != nil {
			renderRepositoryOperationError(c, err)
			return
		}
		http.Redirect(w, r, "/"+view.owner.Username+"/"+view.row.Name+"/settings/operations", http.StatusSeeOther)
		return
	}
	if action == "cancel-transfer" {
		if err := ops.CancelTransfer(r.Context(), repository.TransferActionInput{Actor: c.viewer(), TransferID: r.FormValue("transfer_id"), Request: formRequestContext(r)}); err != nil {
			renderRepositoryOperationError(c, err)
			return
		}
		http.Redirect(w, r, "/"+view.owner.Username+"/"+view.row.Name+"/settings/operations", http.StatusSeeOther)
		return
	}
	visibility := repository.Visibility(strings.TrimSpace(r.FormValue("visibility")))
	defaultBranch := r.FormValue("default_branch")
	archived := r.FormValue("archived") == "on" || r.FormValue("archived") == "true"
	isTemplate := r.FormValue("is_template") == "on" || r.FormValue("is_template") == "true"
	var defaultBranchValue *string
	if strings.TrimSpace(defaultBranch) != "" {
		defaultBranchValue = &defaultBranch
	}
	updated, err := ops.UpdateSettings(r.Context(), repository.UpdateSettingsInput{
		Actor: c.viewer(), RepoID: view.row.ID, Visibility: &visibility, DefaultBranch: defaultBranchValue,
		Archived: &archived, IsTemplate: &isTemplate, Confirmation: r.FormValue("confirmation"), Request: formRequestContext(r),
	})
	if err != nil {
		renderRepositoryOperationError(c, err)
		return
	}
	_ = updated
	http.Redirect(w, r, "/"+view.owner.Username+"/"+view.row.Name+"/settings/operations", http.StatusSeeOther)
}

func (h *Handler) transferPage(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	ops := h.repositories.(RepositoryOperationsService)
	if !c.authenticated() {
		c.renderError(http.StatusUnauthorized, i18n.IDIssuesSignInRequiredTitle, i18n.IDIssuesSignInRequiredBody)
		return
	}
	transfer, err := ops.ViewTransfer(r.Context(), c.viewer(), r.PathValue("transfer"))
	if err != nil {
		renderRepositoryOperationError(c, err)
		return
	}
	form, _ := h.formFor(c)
	data := &transferPageData{page: &page{Title: c.catalogue().T(i18n.IDAppTransferTitle), Locale: c.catalogue().Locale(), StyleSheets: h.static.versioned()}, CSRF: form.CSRF, ID: transfer.ID, Status: transfer.Status}
	c.render("transfer.html", data)
}

func (h *Handler) transferPost(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.requireFormSession(c) {
		return
	}
	if err := r.ParseForm(); err != nil {
		renderRepositoryOperationError(c, err)
		return
	}
	ops := h.repositories.(RepositoryOperationsService)
	input := repository.TransferActionInput{Actor: c.viewer(), TransferID: r.PathValue("transfer"), Request: formRequestContext(r)}
	switch strings.TrimSpace(r.FormValue("action")) {
	case "accept":
		if _, err := ops.AcceptTransfer(r.Context(), input); err != nil {
			renderRepositoryOperationError(c, err)
			return
		}
	case "decline":
		if err := ops.DeclineTransfer(r.Context(), input); err != nil {
			renderRepositoryOperationError(c, err)
			return
		}
	default:
		renderRepositoryOperationError(c, errors.New("the transfer action is not valid"))
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func renderRepositoryOperationError(c requestContext, err error) {
	status := http.StatusUnprocessableEntity
	switch {
	case errors.Is(err, repository.ErrNotFound), errors.Is(err, repository.ErrTransferNotFound):
		status = http.StatusNotFound
	case errors.Is(err, repository.ErrForbidden), errors.Is(err, repository.ErrTransferTargetOnly):
		status = http.StatusForbidden
	case errors.Is(err, repository.ErrNameTaken), errors.Is(err, repository.ErrTransferNotPending):
		status = http.StatusConflict
	}
	c.renderError(status, i18n.IDAppTransferTitle, err.Error())
}

// Package event defines the webhook event contract and transactional outbox.
package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

const (
	EventRepository               = "repository"
	EventPush                     = "push"
	EventBranch                   = "branch"
	EventTag                      = "tag"
	EventIssue                    = "issue"
	EventIssueComment             = "issue_comment"
	EventPullRequest              = "pull_request"
	EventPullRequestReview        = "pull_request_review"
	EventRelease                  = "release"
	EventPackage                  = "package"
	EventWorkflowRun              = "workflow_run"
	EventDeploymentStatus         = "deployment_status"
	EventMember                   = "member"
	EventTeam                     = "team"
	EventInstallation             = "installation"
	EventInstallationRepositories = "installation_repositories"
)

// EventDefinition is the stable, versioned public contract for one event.
// Schema is intentionally descriptive metadata. Domain packages own concrete
// payload builders and pass the validated JSON bytes to Enqueue.
type EventDefinition struct {
	Name    string
	Version int
	Actions []string
	Schema  map[string]string
}

var catalogue = []EventDefinition{
	{EventRepository, 1, []string{"created", "deleted", "archived", "unarchived", "publicized", "privatized", "renamed", "edited", "transferred"}, map[string]string{"repository": "object", "sender": "account"}},
	{EventPush, 1, nil, map[string]string{"ref": "string", "before": "sha", "after": "sha", "commits": "array", "repository": "object", "sender": "account"}},
	{EventBranch, 1, []string{"created", "deleted", "edited"}, map[string]string{"ref": "string", "repository": "object", "sender": "account"}},
	{EventTag, 1, []string{"created", "deleted"}, map[string]string{"ref": "string", "repository": "object", "sender": "account"}},
	{EventIssue, 1, []string{"opened", "edited", "closed", "reopened", "deleted", "transferred", "assigned", "unassigned", "labeled", "unlabeled"}, map[string]string{"action": "string", "issue": "object", "repository": "object", "sender": "account"}},
	{EventIssueComment, 1, []string{"created", "edited", "deleted"}, map[string]string{"action": "string", "issue": "object", "comment": "object", "repository": "object", "sender": "account"}},
	{EventPullRequest, 1, []string{"opened", "edited", "closed", "reopened", "synchronize", "assigned", "unassigned", "ready_for_review", "converted_to_draft"}, map[string]string{"action": "string", "pull_request": "object", "repository": "object", "sender": "account"}},
	{EventPullRequestReview, 1, []string{"submitted", "edited", "dismissed"}, map[string]string{"action": "string", "review": "object", "pull_request": "object", "repository": "object", "sender": "account"}},
	{EventRelease, 1, []string{"published", "unpublished", "created", "edited", "deleted", "prereleased", "released"}, map[string]string{"action": "string", "release": "object", "repository": "object", "sender": "account"}},
	{EventPackage, 1, []string{"published", "updated"}, map[string]string{"action": "string", "package": "object", "repository": "object", "sender": "account"}},
	{EventWorkflowRun, 1, []string{"requested", "in_progress", "completed"}, map[string]string{"action": "string", "workflow_run": "object", "repository": "object", "sender": "account"}},
	{EventDeploymentStatus, 1, []string{"created"}, map[string]string{"action": "string", "deployment_status": "object", "repository": "object", "sender": "account"}},
	{EventMember, 1, []string{"added", "edited", "removed"}, map[string]string{"action": "string", "member": "object", "organization": "object", "sender": "account"}},
	{EventTeam, 1, []string{"created", "deleted", "edited", "added_to_repository", "removed_from_repository"}, map[string]string{"action": "string", "team": "object", "organization": "object", "sender": "account"}},
	{EventInstallation, 1, []string{"created", "deleted", "suspend", "unsuspend", "new_permissions_accepted"}, map[string]string{"action": "string", "installation": "object", "sender": "account"}},
	{EventInstallationRepositories, 1, []string{"added", "removed"}, map[string]string{"action": "string", "installation": "object", "repositories_added": "array", "repositories_removed": "array", "sender": "account"}},
}

// Catalogue returns a copy so callers cannot mutate the public contract.
func Catalogue() []EventDefinition {
	result := make([]EventDefinition, len(catalogue))
	for i, entry := range catalogue {
		result[i] = entry
		result[i].Actions = slices.Clone(entry.Actions)
		result[i].Schema = maps.Clone(entry.Schema)
	}
	return result
}

func definition(name string) (EventDefinition, bool) {
	for _, entry := range catalogue {
		if entry.Name == name {
			return entry, true
		}
	}
	return EventDefinition{}, false
}

// DefinitionForInternal is used by the delivery service without exposing the
// mutable catalogue implementation.
func DefinitionForInternal(name string) (EventDefinition, bool) {
	entry, ok := definition(name)
	if !ok {
		return EventDefinition{}, false
	}
	entry.Actions = slices.Clone(entry.Actions)
	entry.Schema = maps.Clone(entry.Schema)
	return entry, true
}

func ValidateEventNames(names []string) error {
	if len(names) == 0 {
		return errors.New("a webhook subscription needs at least one event")
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := definition(name); !ok {
			return fmt.Errorf("unknown webhook event %q", name)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("webhook event %q is listed more than once", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// BuildPayload validates and serializes a typed payload owned by a domain
// package. The resulting bytes are the bytes stored and later signed.
func BuildPayload(name string, payload any) ([]byte, error) {
	if _, ok := definition(name); !ok {
		return nil, fmt.Errorf("unknown webhook event %q", name)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(body) < 2 || body[0] != '{' || !json.Valid(body) {
		return nil, errors.New("webhook payload must be a JSON object")
	}
	return body, nil
}

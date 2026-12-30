package pullrequest

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type CheckStatus string

const (
	CheckStatusQueued     CheckStatus = "queued"
	CheckStatusInProgress CheckStatus = "in_progress"
	CheckStatusCompleted  CheckStatus = "completed"
)

type CheckConclusion string

const (
	CheckConclusionSuccess        CheckConclusion = "success"
	CheckConclusionFailure        CheckConclusion = "failure"
	CheckConclusionNeutral        CheckConclusion = "neutral"
	CheckConclusionCancelled      CheckConclusion = "cancelled"
	CheckConclusionSkipped        CheckConclusion = "skipped"
	CheckConclusionTimedOut       CheckConclusion = "timed_out"
	CheckConclusionActionRequired CheckConclusion = "action_required"
	CheckConclusionStale          CheckConclusion = "stale"
)

var (
	ErrAnonymousCheckSubmitter = errors.New("submitting a check run requires a signed-in account")
	ErrInvalidCheckName        = errors.New("the check name must be between 1 and 256 characters and contain no control characters")
	ErrInvalidCheckHead        = errors.New("the check must name a full head object ID")
	ErrInvalidCheckStatus      = errors.New("the check status must be queued, in_progress, or completed")
	ErrInvalidCheckConclusion  = errors.New("a check must have a valid conclusion exactly when its status is completed")
	ErrInvalidCheckDetailsURL  = errors.New("the check details URL must be an HTTP or HTTPS URL without credentials and at most 2048 characters")
	errCheckRunStore           = errors.New("pull-request check run store is not configured")
)

// CheckRun is the latest report for one name at one pull-request head.
type CheckRun struct {
	ID            string
	PullRequestID string
	Name          string
	HeadOID       string
	Status        CheckStatus
	Conclusion    CheckConclusion // Empty until completed.
	DetailsURL    string
	Required      bool // This run declares the name required for the pull request.
	Summary       string
	Annotations   []CheckAnnotation
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CheckAnnotation is bounded untrusted text attached to a check report.
type CheckAnnotation struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Level     string `json:"level"`
	Message   string `json:"message"`
}

const (
	MaxCheckSummaryBytes    = 4096
	MaxCheckAnnotations     = 50
	MaxCheckAnnotationBytes = 32 << 10
	MaxCheckAnnotationText  = 2048
)

type SubmitCheckRunInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Name         string
	HeadOID      string
	Status       CheckStatus
	Conclusion   CheckConclusion
	DetailsURL   string
	// Required declares the name required for this pull request, including
	// after later pushes.
	Required bool
	Request  audit.RequestContext
}

// CheckRunService is the pull-request check reporting and read contract.
type CheckRunService interface {
	SubmitCheckRun(context.Context, SubmitCheckRunInput) (CheckRun, error)
	ListCheckRuns(context.Context, GetInput) ([]CheckRun, error)
}

type StoreCheckRun struct {
	Run   CheckRun
	Event audit.Event
}

// CheckRunStore persists check reports and lists runs for a specific head.
// UpsertCheckRun rechecks the head and serializes with merge publication.
type CheckRunStore interface {
	UpsertCheckRun(context.Context, StoreCheckRun) (CheckRun, error)
	ListCheckRuns(ctx context.Context, pullRequestID, headOID string) ([]CheckRun, error)
}

// SubmitCheckRun creates or updates a report for the current pull-request head.
// Repository administrators are trusted reporters until Actions supplies a
// scoped check producer credential.
func (s *LifecycleService) SubmitCheckRun(ctx context.Context, input SubmitCheckRunInput) (CheckRun, error) {
	if input.Actor.IsAnonymous() {
		return CheckRun{}, ErrAnonymousCheckSubmitter
	}
	repo, level, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelWrite)
	if err != nil {
		return CheckRun{}, err
	}
	if !level.Allows(repository.LevelAdmin) {
		return CheckRun{}, ErrForbidden
	}
	pr, err := s.store.Get(ctx, repo.ID, input.Number)
	if err != nil {
		return CheckRun{}, err
	}
	if _, err := requireMergeHeadRead(ctx, s.access, input.Actor, repo, pr.HeadRepositoryID); err != nil {
		return CheckRun{}, err
	}
	run := CheckRun{
		ID: newPullRequestIdentifier(), PullRequestID: pr.ID, Name: strings.TrimSpace(input.Name),
		HeadOID: strings.ToLower(input.HeadOID), Status: input.Status, Conclusion: input.Conclusion,
		DetailsURL: input.DetailsURL, Required: input.Required,
	}
	if err := validateCheckRun(run); err != nil {
		return CheckRun{}, err
	}
	if run.HeadOID != pr.ResolvedHeadOID {
		return CheckRun{}, ErrHeadRefMoved
	}
	store, ok := s.store.(CheckRunStore)
	if !ok {
		return CheckRun{}, errCheckRunStore
	}
	event := s.event(input.Actor, "pull_request.check_run_reported", input.Request, pr.ID)
	event.SubjectType = "check_run"
	event.Detail = map[string]any{
		"repository_id": pr.RepositoryID, "number": pr.Number, "head_oid": run.HeadOID,
		"status": string(run.Status), "conclusion": string(run.Conclusion), "declares_required": run.Required,
	}
	return store.UpsertCheckRun(ctx, StoreCheckRun{Run: run, Event: event})
}

// ListCheckRuns lists reports at the current head of a readable pull request.
func (s *LifecycleService) ListCheckRuns(ctx context.Context, input GetInput) ([]CheckRun, error) {
	pr, err := s.getForDiffHistory(ctx, input)
	if err != nil {
		return nil, err
	}
	store, ok := s.store.(CheckRunStore)
	if !ok {
		return nil, errCheckRunStore
	}
	return store.ListCheckRuns(ctx, pr.ID, pr.ResolvedHeadOID)
}

func validateCheckRun(run CheckRun) error {
	if run.Name == "" || !utf8.ValidString(run.Name) || utf8.RuneCountInString(run.Name) > 256 || strings.ContainsFunc(run.Name, unicode.IsControl) {
		return ErrInvalidCheckName
	}
	if !validObjectID(run.HeadOID) {
		return ErrInvalidCheckHead
	}
	switch run.Status {
	case CheckStatusQueued, CheckStatusInProgress:
		if run.Conclusion != "" {
			return ErrInvalidCheckConclusion
		}
	case CheckStatusCompleted:
		switch run.Conclusion {
		case CheckConclusionSuccess, CheckConclusionFailure, CheckConclusionNeutral, CheckConclusionCancelled,
			CheckConclusionSkipped, CheckConclusionTimedOut, CheckConclusionActionRequired, CheckConclusionStale:
		default:
			return ErrInvalidCheckConclusion
		}
	default:
		return ErrInvalidCheckStatus
	}
	if run.DetailsURL != "" {
		details, err := url.Parse(run.DetailsURL)
		if err != nil || (details.Scheme != "http" && details.Scheme != "https") || details.Hostname() == "" || details.User != nil ||
			!utf8.ValidString(run.DetailsURL) || utf8.RuneCountInString(run.DetailsURL) > 2048 {
			return ErrInvalidCheckDetailsURL
		}
	}
	return nil
}

func validatePublishedCheck(run CheckRun) error {
	if err := validateCheckRun(run); err != nil {
		return err
	}
	if len(run.Summary) > MaxCheckSummaryBytes || !utf8.ValidString(run.Summary) || strings.ContainsRune(run.Summary, 0) {
		return errors.New("check summary is too large")
	}
	if len(run.Annotations) > MaxCheckAnnotations {
		return errors.New("too many check annotations")
	}
	for _, annotation := range run.Annotations {
		if annotation.StartLine < 1 || annotation.EndLine < annotation.StartLine {
			return errors.New("check annotation line range is invalid")
		}
		if annotation.Level != "" && annotation.Level != "notice" && annotation.Level != "warning" && annotation.Level != "failure" {
			return errors.New("check annotation level is invalid")
		}
		if len(annotation.Path) > 1024 || len(annotation.Message) > MaxCheckAnnotationText ||
			strings.ContainsRune(annotation.Path, 0) || strings.ContainsRune(annotation.Message, 0) {
			return errors.New("check annotation text is too large")
		}
	}
	return nil
}

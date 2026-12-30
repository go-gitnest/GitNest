package actions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/gittransport"
	"github.com/google/uuid"
)

var errChangedPaths = errors.New("could not determine workflow event paths")

// Producer turns a committed Git or pull-request event into run requests at
// its immutable revision. Discovery errors are retained as event failures.
type Producer struct {
	service   *Service
	discovery workflow.FileDiscovery
	paths     func(context.Context, string, Event) ([]string, error)
}

func NewProducer(service *Service, discovery workflow.FileDiscovery) *Producer {
	return &Producer{service: service, discovery: discovery}
}

// WithPathResolver supplies the bounded diff operation used when a producer
// receives an event without its changed-path list.
func (p *Producer) WithPathResolver(resolve func(context.Context, string, Event) ([]string, error)) *Producer {
	p.paths = resolve
	return p
}

// Push admits a non-deletion push event at the new head.
func (p *Producer) Push(ctx context.Context, repositoryID, storageID string, event Event) ([]RunRequest, error) {
	if event.After == "" || gittransport.IsZeroObjectID(event.After) {
		return nil, nil
	}
	event.Name = EventPush
	return p.deliver(ctx, repositoryID, storageID, event)
}

// PullRequest admits one of the lifecycle actions supported by the minimal
// slice. Workflow files are read from the pull-request head repository at the
// exact head SHA. The base repository remains the run's repository, so a fork
// event is marked no-secrets by Ingest's existing fork policy.
func (p *Producer) PullRequest(ctx context.Context, repositoryID, storageID string, event Event) ([]RunRequest, error) {
	event.Name = EventPullRequest
	event.BaseRepositoryID = repositoryID
	return p.deliver(ctx, repositoryID, storageID, event)
}

func (p *Producer) deliver(ctx context.Context, repositoryID, storageID string, event Event) ([]RunRequest, error) {
	if p == nil || p.service == nil {
		return nil, errors.New("actions producer is not configured")
	}
	if event.RepositoryID == "" {
		event.RepositoryID = repositoryID
	} else if event.RepositoryID != repositoryID {
		return nil, ErrInvalidEvent
	}
	event.ID = EventIdempotencyKey(event)
	definitions, discoveryErr := p.discovery.Discover(ctx, storageID, event.After)
	if discoveryErr != nil {
		if err := p.handleDiscoveryFailure(ctx, repositoryID, event, discoveryErr); err != nil {
			return nil, err
		}
	}
	if len(definitions) == 0 {
		return nil, nil
	}
	// Annotated tags carry a tag object in the push payload. The check and
	// workflow definition are both keyed by the peeled commit.
	if strings.HasPrefix(event.Ref, "refs/tags/") {
		event.After = definitions[0].CommitSHA
	}
	if event.ChangedPaths == nil && p.paths != nil && slices.ContainsFunc(definitions, func(d workflow.Definition) bool {
		return !d.Disabled && d.On.HasPathFilters(event)
	}) {
		paths, err := p.paths(ctx, storageID, event)
		if err != nil {
			if err := p.handleDiscoveryFailure(ctx, repositoryID, event, errors.Join(errChangedPaths, err)); err != nil {
				return nil, err
			}
		} else {
			event.ChangedPaths = paths
		}
	}
	return p.service.ingest(ctx, repositoryID, definitions, event, true)
}

func (p *Producer) handleDiscoveryFailure(ctx context.Context, repositoryID string, event Event, err error) error {
	// The mutation has already committed. Retain the queue entry if the
	// worker is interrupted or cannot persist the diagnostic.
	_ = p.service.RecordEventFailure(ctx, repositoryID, event, err)
	return nil
}

// EventFailure is the durable diagnostic for an event whose workflow files
// could not be discovered. It is keyed by the same event identity as run
// requests, so retrying a delivery updates no second failure row.
type EventFailure struct {
	ID             string
	RepositoryID   string
	EventName      string
	IdempotencyKey string
	ActorID        string
	Ref            string
	HeadSHA        string
	Payload        []byte
	Error          string
	CreatedAt      time.Time
}

type EventFailureStore interface {
	RecordEventFailure(context.Context, EventFailure) error
}

// RecordEventFailure stores a diagnostic without copying Git errors or
// parser text, which can include repository contents and credentials.
func (s *Service) RecordEventFailure(ctx context.Context, repositoryID string, event Event, discoveryErr error) error {
	store, ok := s.store.(EventFailureStore)
	if !ok {
		return errors.New("actions event failure store is not configured")
	}
	payload := slices.Clone(event.Payload)
	if len(payload) == 0 || ValidateRepositoryDispatchPayload(payload, workflow.MaxRepositoryDispatchBytes) != nil {
		payload = []byte("{}")
	}
	message := "workflow discovery failed"
	switch {
	case errors.Is(discoveryErr, errChangedPaths):
		message = errChangedPaths.Error()
	case errors.Is(discoveryErr, workflow.ErrFileTooLarge), errors.Is(discoveryErr, gittransport.ErrFileTooLarge):
		message = workflow.ErrFileTooLarge.Error()
	case errors.Is(discoveryErr, workflow.ErrInvalidWorkflow), errors.Is(discoveryErr, workflow.ErrDuplicateKey),
		errors.Is(discoveryErr, workflow.ErrUnknownKey), errors.Is(discoveryErr, workflow.ErrUnsupportedSyntax):
		message = workflow.ErrInvalidWorkflow.Error()
	case errors.Is(discoveryErr, gittransport.ErrNotFound), errors.Is(discoveryErr, gittransport.ErrEmptyRepository):
		message = "workflow event revision could not be read"
	}
	key := EventIdempotencyKey(event)
	return store.RecordEventFailure(ctx, EventFailure{
		ID: uuid.NewString(), RepositoryID: repositoryID, EventName: event.Name,
		IdempotencyKey: key, ActorID: event.ActorID, Ref: event.Ref,
		HeadSHA: event.After, Payload: payload, Error: message,
		CreatedAt: s.now(),
	})
}

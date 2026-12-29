package git

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/gittransport"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// Content types the receive-pack half of the protocol defines.
const (
	receiveAdvertisementContentType = "application/x-git-receive-pack-advertisement"
	receiveRequestContentType       = "application/x-git-receive-pack-request"
	receiveResultContentType        = "application/x-git-receive-pack-result"
)

// serviceLineFor renders the service announcement pkt-line for a service.
func serviceLineFor(service string) []byte {
	return []byte("# service=" + service + "\n")
}

const (
	maxPushBytes   = gittransport.MaxPushBytes
	maxObjectBytes = gittransport.MaxObjectBytes
	maxRefsPerPush = gittransport.MaxRefsPerPush
)

// errRequestTooLarge reports a push whose body exceeded the accepted size.
//
// It is a sentinel so the handler can answer `413` rather than a generic server
// error: the client's request was simply too big, and saying so is useful.
var errRequestTooLarge = errors.New("the push exceeded the accepted size")

// receivePack handles a push.
//
// The order of operations is what protects the instance: the caller is
// authorized before anything else, the request size is checked against the
// declared length before a byte is read, and the update commands are validated
// before the stream reaches Git. A refusal at any of those points starts no
// process and therefore changes no ref.
func (h *Handler) receivePack(w http.ResponseWriter, r *http.Request) {
	if !requestContentTypeIsValidFor(r.Header.Get("Content-Type"), receiveRequestContentType) {
		writeProtocolError(w, http.StatusUnsupportedMediaType, "the request is not a Git push")
		return
	}

	// The declared length is checked first, so an oversized push is refused
	// before any object could be written.
	if r.ContentLength > h.pushByteLimit {
		writeProtocolError(w, http.StatusRequestEntityTooLarge, "the push is too large")
		return
	}

	found, path, ok := h.authorize(w, r, repository.LevelWrite)
	if !ok {
		return
	}

	// The update commands are read and validated here, before Git sees them.
	// The bytes read are replayed to the child, so the stream Git receives is
	// exactly the one the client sent.
	//
	// The body is bounded by this layer rather than by http.MaxBytesReader,
	// because the bound has to surface as a distinguishable error: a push that
	// ran past it is the client's fault and deserves a 413, while a generic
	// read failure would be reported as a server error.
	body := &boundedBody{source: r.Body, remaining: h.pushByteLimit}
	commands, replay, err := gittransport.ReadCommandSection(body)
	if err != nil {
		h.writePushRefusal(w, found, err)
		h.recordPushOutcome(found, nil, pushOutcome{Refused: err.Error()})
		return
	}

	// A push beyond the ref bound is refused rather than truncated: the ref
	// transaction is all-or-nothing, so a partial push is not a meaningful
	// outcome.
	if len(commands) > maxRefsPerPush {
		writeProtocolError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("a push may change at most %d refs", maxRefsPerPush))
		return
	}
	for _, command := range commands {
		if err := gittransport.ValidateRefCommand(command); err != nil {
			writeProtocolError(w, http.StatusBadRequest, "the push contains an update this server does not accept")
			h.recordPushOutcome(found, commands, pushOutcome{Refused: err.Error()})
			return
		}
	}
	var publish func() error
	if h.pushEvents != nil {
		publish, err = h.pushEvents.Begin(r.Context(), found, h.authenticator.Principal(r), commands)
		if err != nil {
			h.log("git transport: push journal unavailable", "repository_id", found.ID)
			writeProtocolError(w, http.StatusServiceUnavailable, "push recording is temporarily unavailable")
			return
		}
	}

	// The report Git writes after a push is small, so it is buffered: that way a
	// failure before any output can still be reported as a status code rather
	// than as a truncated success.
	var report strings.Builder
	result, err := h.runner.Run(r.Context(), platformRequestForPush(path, r, replay, body, &report))
	if publish != nil {
		if journalErr := publish(); journalErr != nil {
			h.log("git transport: push journal will be retried", "repository_id", found.ID)
		}
	}
	if err != nil {
		h.writeGitError(w, found, result, err)
		h.recordPushOutcome(found, commands, pushOutcome{
			ExitCode: result.ExitCode, Failed: err.Error(), TimedOut: result.TimedOut,
			Cancelled: result.Cancelled, Duration: result.Duration,
		})
		return
	}

	w.Header().Set("Content-Type", receiveResultContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, report.String())

	h.recordPushOutcome(found, commands, pushOutcome{
		ExitCode: result.ExitCode, Duration: result.Duration,
	})
}

// pushOutcome is what gets recorded about one push.
type pushOutcome struct {
	ExitCode  int
	Duration  time.Duration
	TimedOut  bool
	Cancelled bool
	Failed    string
	Refused   string
}

// recordPushOutcome writes the operator-facing record of one push.
//
// It carries the repository, the refs the client asked to change, whether each
// was a creation or a deletion, and how the operation ended. It deliberately
// carries no object content, no credential, and no client address.
//
// The durable record of a ref update — an activity entry, a push event, and the
// job that refreshes dependent state — belongs to later phases; the structured
// log is what an operator can act on today.
func (h *Handler) recordPushOutcome(found repository.Repository, commands []gittransport.RefCommand, outcome pushOutcome) {
	refs := make([]any, 0, len(commands))
	for _, command := range commands {
		refs = append(refs, command.Ref)
	}
	change := make([]any, 0, len(commands))
	for _, command := range commands {
		switch {
		case command.Deleted():
			change = append(change, "deleted")
		case gittransport.IsZeroObjectID(command.OldValue):
			change = append(change, "created")
		default:
			change = append(change, "updated")
		}
	}

	h.log("git transport: push outcome",
		"repository_id", found.ID,
		"ref_count", len(commands),
		"refs", strings.Join(toStrings(refs), ","),
		"changes", strings.Join(toStrings(change), ","),
		"exit_code", outcome.ExitCode,
		"duration_ms", float64(outcome.Duration.Microseconds())/1000,
		"timed_out", outcome.TimedOut,
		"cancelled", outcome.Cancelled,
		"failed", outcome.Failed,
		"refused", outcome.Refused,
	)
}

func toStrings(values []any) []string {
	converted := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			converted = append(converted, text)
		}
	}
	return converted
}

// writePushRefusal reports a refused update section.
//
// A body that ran past the accepted size is a `413`; anything else is a `400`,
// because the client sent something this server will not act on.
func (h *Handler) writePushRefusal(w http.ResponseWriter, found repository.Repository, err error) {
	switch {
	case errors.Is(err, errRequestTooLarge):
		writeProtocolError(w, http.StatusRequestEntityTooLarge, "the push is too large")
	default:
		h.log("git transport: refused a push before starting Git",
			"repository_id", found.ID, "error", err)
		writeProtocolError(w, http.StatusBadRequest, "the push could not be read")
	}
}

// boundedBody bounds how many bytes a push request may carry.
//
// The bound is enforced as the bytes flow, so the process consuming the stream
// stops rather than the server having to hold an oversized request to find out
// how big it was. It reports errRequestTooLarge so the caller can answer `413`
// instead of a generic server error.
type boundedBody struct {
	source    io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errRequestTooLarge
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	read, err := b.source.Read(p)
	b.remaining -= int64(read)
	if err == io.EOF && b.remaining <= 0 {
		// The stream ended exactly at the bound, which is allowed.
		return read, io.EOF
	}
	return read, err
}

func (b *boundedBody) Close() error {
	return b.source.Close()
}

// requestContentTypeIsValidFor reports whether a POST carries the content type
// the protocol defines for its service.
func requestContentTypeIsValidFor(contentType, expected string) bool {
	trimmed := strings.TrimSpace(contentType)
	if trimmed == "" {
		// A client is not required to send the type, and refusing an absent one
		// would break a working client.
		return true
	}
	base, _, _ := strings.Cut(trimmed, ";")
	return strings.TrimSpace(base) == expected
}

// platformRequestForPush builds the runner request for one push.
//
// The command section this layer already read is replayed ahead of the rest of
// the body, and the remainder arrives through the bounded reader, so Git receives
// the request byte for byte while nothing downstream of this point can read past
// the push bound.
func platformRequestForPush(path string, r *http.Request, replay []byte, rest io.Reader, report *strings.Builder) platformgit.Request {
	return platformgit.Request{
		Service:        platformgit.ServiceReceivePack,
		RepositoryPath: path,
		Options:        []string{"--stateless-rpc"},
		Config: []string{
			// GIT-OBJECT-BYTES: the largest single object Git will accept. It
			// overrides a repository-level setting on purpose: the instance's
			// documented bound is what protects the whole deployment, and an
			// operator-raised value would defeat it.
			"receive.maxInputSize=" + strconv.FormatInt(maxObjectBytes, 10),
		},
		Environment: protocolEnvironment(r),
		Stdin:       io.MultiReader(strings.NewReader(string(replay)), rest),
		Stdout:      report,
		Limits:      platformgit.Limits{Timeout: platformgit.DefaultPushTimeout},
	}
}

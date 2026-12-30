package actions

import (
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/gittransport"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
)

// GitChangedPaths compares a push's old and new objects, or a PR's saved
// merge base and head. The NUL-delimited output preserves paths with spaces
// or newlines, and disabling rename detection considers both paths of a move.
func GitChangedPaths(runner *platformgit.Runner, layout *storage.Layout) func(context.Context, string, Event) ([]string, error) {
	return func(ctx context.Context, storageID string, event Event) ([]string, error) {
		path, err := layout.RepositoryPath(storageID)
		if err != nil {
			return nil, err
		}
		var output bytes.Buffer
		request := platformgit.Request{
			RepositoryPath: path, Stdout: &output,
			Limits: platformgit.Limits{Timeout: 15 * time.Second, MaxCapturedBytes: 4 << 20},
		}
		before := event.Before
		if event.Name == EventPush && (before == "" || gittransport.IsZeroObjectID(before)) {
			// A new ref has no old tree. Use the parent of its oldest
			// first-parent commit not already reachable from another ref.
			if err := gittransport.ValidateRefCommand(gittransport.RefCommand{Ref: event.Ref}); err != nil {
				return nil, err
			}
			request.Service = platformgit.ServiceRevList
			if !fullCheckHead(event.After) {
				return nil, ErrInvalidEvent
			}
			request.Options = []string{"--first-parent", "--boundary", event.After, "--not", "--exclude=" + event.Ref, "--all"}
			_, err := runner.Run(ctx, request)
			if err != nil {
				return nil, err
			}
			if output.Len() == 0 {
				return []string{}, nil
			}
			before = ""
			for line := range strings.SplitSeq(output.String(), "\n") {
				if strings.HasPrefix(line, "-") {
					before = line[1:]
					break
				}
			}
			output.Reset()
		}
		if before == "" {
			request.Service = platformgit.ServiceLsTree
			request.Options = []string{"-r", "-z", "--name-only"}
			request.ServiceArgs = []string{event.After}
		} else {
			request.Service = platformgit.ServiceDiff
			request.Options = []string{"--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv"}
			request.ServiceArgs = []string{before, event.After}
		}
		if _, err := runner.Run(ctx, request); err != nil {
			return nil, err
		}
		if output.Len() == 0 {
			return []string{}, nil
		}
		return strings.Split(strings.TrimSuffix(output.String(), "\x00"), "\x00"), nil
	}
}

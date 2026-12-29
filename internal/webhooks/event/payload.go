package event

import "time"

type Account struct {
	ID    string `json:"id,omitempty"`
	Login string `json:"login"`
}

type Repository struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	FullName      string  `json:"full_name"`
	Owner         Account `json:"owner"`
	Private       bool    `json:"private"`
	DefaultBranch string  `json:"default_branch"`
	Archived      bool    `json:"archived"`
}

type envelope struct {
	Action       string      `json:"action,omitempty"`
	Sender       Account     `json:"sender"`
	Repository   *Repository `json:"repository,omitempty"`
	Organization *Account    `json:"organization,omitempty"`
}

type RepositoryPayload struct {
	Changes map[string]Change `json:"changes,omitempty"`
}

type Change struct {
	From string `json:"from"`
}

type PushPayload struct {
	Ref     string       `json:"ref"`
	Before  string       `json:"before"`
	After   string       `json:"after"`
	Created bool         `json:"created"`
	Deleted bool         `json:"deleted"`
	Forced  bool         `json:"forced"`
	Commits []PushCommit `json:"commits"`
}

type PushCommit struct {
	ID string `json:"id"`
}

type RefPayload struct {
	Ref           string `json:"ref"`
	RefType       string `json:"ref_type"`
	DefaultBranch string `json:"master_branch"`
}

type Issue struct {
	ID        string    `json:"id"`
	Number    int64     `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	User      Account   `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type IssuePayload struct {
	Issue Issue `json:"issue"`
}

type IssueCommentPayload struct {
	Issue   Issue   `json:"issue"`
	Comment Comment `json:"comment"`
}

type Comment struct {
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	User      Account   `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Ref struct {
	Name string `json:"ref"`
	SHA  string `json:"sha"`
}

type PullRequest struct {
	ID             string  `json:"id"`
	Number         int64   `json:"number"`
	Title          string  `json:"title"`
	Body           string  `json:"body"`
	State          string  `json:"state"`
	User           Account `json:"user"`
	Base           Ref     `json:"base"`
	Head           *Ref    `json:"head,omitempty"`
	Draft          bool    `json:"draft"`
	Merged         bool    `json:"merged"`
	MergeCommitSHA string  `json:"merge_commit_sha,omitempty"`
	MergeMethod    string  `json:"merge_method,omitempty"`
}

type PullRequestPayload struct {
	Number      int64       `json:"number"`
	PullRequest PullRequest `json:"pull_request"`
}

type PullRequestReviewPayload struct {
	PullRequest PullRequest `json:"pull_request"`
	Review      Review      `json:"review"`
}

type Review struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	User        Account   `json:"user"`
	SubmittedAt time.Time `json:"submitted_at"`
}

type MemberPayload struct {
	Member  Account           `json:"member"`
	Scope   string            `json:"scope"`
	Role    string            `json:"role,omitempty"`
	Changes map[string]Change `json:"changes,omitempty"`
}

type TeamPayload struct {
	Team Team `json:"team"`
}

type Team struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Privacy string `json:"privacy"`
}

type Installation struct {
	ID                  int64             `json:"id"`
	AppID               int64             `json:"app_id,omitempty"`
	Account             *Account          `json:"account,omitempty"`
	RepositorySelection string            `json:"repository_selection,omitempty"`
	Permissions         map[string]string `json:"permissions,omitempty"`
}

type InstalledRepository struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type InstallationPayload struct {
	Installation Installation          `json:"installation"`
	Repositories []InstalledRepository `json:"repositories"`
}

type InstallationRepositoriesPayload struct {
	Installation        Installation          `json:"installation"`
	RepositorySelection string                `json:"repository_selection"`
	RepositoriesAdded   []InstalledRepository `json:"repositories_added"`
	RepositoriesRemoved []InstalledRepository `json:"repositories_removed"`
}

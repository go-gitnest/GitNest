package api

// This file contains the versioned REST wire primitives.  Domain and database
// values intentionally do not cross this package boundary.  A response type is
// a small, explicit projection and additions therefore have to be deliberate.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// APITimestamp is the timestamp representation used by new REST response
// structs.  It preserves fractional seconds, always emits UTC, and accepts the
// complete RFC3339 family when decoding.  Existing handlers continue to use
// their string projections for wire compatibility.
type APITimestamp time.Time

func (t APITimestamp) Time() time.Time { return time.Time(t) }

func (t APITimestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Time(t).UTC().Format(time.RFC3339Nano))
}

func (t *APITimestamp) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return err
	}
	*t = APITimestamp(parsed.UTC())
	return nil
}

// NewAPITimestamp projects a time into the public timestamp type.
func NewAPITimestamp(value time.Time) APITimestamp { return APITimestamp(value.UTC()) }

// EncodeJSON is the one REST encoder.  encoding/json preserves declared struct
// field order and sorts map keys, while disabling HTML escaping keeps the bytes
// stable for digests and ETags.
func EncodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// WriteJSON writes a REST response using EncodeJSON.  It is exported so new
// endpoints cannot accidentally instantiate a second JSON encoder.
func WriteJSON(w http.ResponseWriter, status int, value any) error {
	body, err := EncodeJSON(value)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}

// The following projections are intentionally independent of domain and
// persistence rows.  Optional values use pointers so null and omitted fields
// remain distinct in the public contract.
type OrganizationResponse struct {
	Login       string       `json:"login"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	AvatarURL   string       `json:"avatar_url,omitempty"`
	CreatedAt   APITimestamp `json:"created_at"`
	UpdatedAt   APITimestamp `json:"updated_at"`
}

type TeamResponse struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Privacy     string `json:"privacy"`
}

type RepositoryResponse struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	Description   string `json:"description,omitempty"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
	Archived      bool   `json:"archived"`
}

type CollaboratorResponse struct {
	Login      string `json:"login"`
	Permission string `json:"permission"`
}

type BranchResponse struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
	SHA       string `json:"sha"`
}

type TagResponse struct {
	Name       string `json:"name"`
	SHA        string `json:"sha"`
	Message    string `json:"message,omitempty"`
	TarballURL string `json:"tarball_url,omitempty"`
}

type CommitResponse struct {
	SHA       string        `json:"sha"`
	Message   string        `json:"message"`
	Author    *UserResponse `json:"author"`
	Committer *UserResponse `json:"committer"`
	CreatedAt APITimestamp  `json:"created_at"`
}

type TreeResponse struct {
	SHA  string              `json:"sha"`
	URL  string              `json:"url,omitempty"`
	Tree []TreeEntryResponse `json:"tree"`
}

type TreeEntryResponse struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size *int64 `json:"size,omitempty"`
}

type BlobResponse struct {
	SHA      string `json:"sha"`
	Encoding string `json:"encoding"`
	Size     int64  `json:"size"`
	Content  string `json:"content"`
}

type LabelResponse struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description,omitempty"`
}

type MilestoneResponse struct {
	Number       int64         `json:"number"`
	Title        string        `json:"title"`
	Description  string        `json:"description,omitempty"`
	State        string        `json:"state"`
	OpenIssues   int           `json:"open_issues"`
	ClosedIssues int           `json:"closed_issues"`
	DueOn        *APITimestamp `json:"due_on"`
	CreatedAt    APITimestamp  `json:"created_at"`
	UpdatedAt    APITimestamp  `json:"updated_at"`
}

type IssueResponse struct {
	Number    int64         `json:"number"`
	Title     string        `json:"title"`
	Body      string        `json:"body"`
	State     string        `json:"state"`
	User      *UserResponse `json:"user"`
	CreatedAt APITimestamp  `json:"created_at"`
	UpdatedAt APITimestamp  `json:"updated_at"`
	ClosedAt  *APITimestamp `json:"closed_at"`
}

type IssueCommentResponse struct {
	ID        string        `json:"id"`
	Body      string        `json:"body"`
	User      *UserResponse `json:"user"`
	CreatedAt APITimestamp  `json:"created_at"`
	UpdatedAt APITimestamp  `json:"updated_at"`
}

type PullRequestResponse struct {
	Number    int64         `json:"number"`
	Title     string        `json:"title"`
	Body      string        `json:"body"`
	State     string        `json:"state"`
	Draft     bool          `json:"draft"`
	User      *UserResponse `json:"user"`
	CreatedAt APITimestamp  `json:"created_at"`
	UpdatedAt APITimestamp  `json:"updated_at"`
}

type PullRequestReviewResponse struct {
	ID          string        `json:"id"`
	User        *UserResponse `json:"user"`
	Body        string        `json:"body"`
	State       string        `json:"state"`
	SubmittedAt *APITimestamp `json:"submitted_at"`
}

type ReviewCommentResponse struct {
	ID        string        `json:"id"`
	Body      string        `json:"body"`
	Path      string        `json:"path"`
	Line      *int          `json:"line"`
	User      *UserResponse `json:"user"`
	CreatedAt APITimestamp  `json:"created_at"`
}

type ReleaseResponse struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Author      *UserResponse `json:"author"`
	CreatedAt   APITimestamp  `json:"created_at"`
	PublishedAt *APITimestamp `json:"published_at"`
}

type ReleaseAssetResponse struct {
	Name          string       `json:"name"`
	Label         string       `json:"label,omitempty"`
	ContentType   string       `json:"content_type"`
	Size          int64        `json:"size"`
	DownloadCount int          `json:"download_count"`
	CreatedAt     APITimestamp `json:"created_at"`
}

type CheckRunResponse struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	HeadSHA     string        `json:"head_sha"`
	Status      string        `json:"status"`
	Conclusion  *string       `json:"conclusion"`
	StartedAt   APITimestamp  `json:"started_at"`
	CompletedAt *APITimestamp `json:"completed_at"`
}

type CheckSuiteResponse struct {
	ID         string `json:"id"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
}

type WorkflowRunResponse struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Event      string       `json:"event"`
	Status     string       `json:"status"`
	Conclusion *string      `json:"conclusion"`
	RunNumber  int          `json:"run_number"`
	CreatedAt  APITimestamp `json:"created_at"`
	UpdatedAt  APITimestamp `json:"updated_at"`
}

type NotificationResponse struct {
	ID        string       `json:"id"`
	Reason    string       `json:"reason"`
	Unread    bool         `json:"unread"`
	UpdatedAt APITimestamp `json:"updated_at"`
	Subject   string       `json:"subject"`
}

type HookResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Active      bool   `json:"active"`
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
}

type HookDeliveryResponse struct {
	ID          string        `json:"id"`
	Event       string        `json:"event"`
	Status      int           `json:"status"`
	Attempt     int           `json:"attempt"`
	DeliveredAt *APITimestamp `json:"delivered_at"`
}

type AppResponse struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type InstallationResponse struct {
	ID                  string        `json:"id"`
	AppID               string        `json:"app_id"`
	Account             *UserResponse `json:"account"`
	RepositorySelection string        `json:"repository_selection"`
	CreatedAt           APITimestamp  `json:"created_at"`
}

type AccessTokenMetadataResponse struct {
	ID                  string                          `json:"id"`
	Name                string                          `json:"name"`
	Prefix              string                          `json:"prefix"`
	Kind                string                          `json:"kind"`
	Scopes              []string                        `json:"scopes"`
	RepositorySelection string                          `json:"repository_selection,omitempty"`
	SelectorOwnerID     string                          `json:"selector_owner_id,omitempty"`
	Permissions         []AccessTokenPermissionResponse `json:"permissions,omitempty"`
	CreatedAt           APITimestamp                    `json:"created_at"`
	ExpiresAt           *APITimestamp                   `json:"expires_at"`
	LastUsedAt          *APITimestamp                   `json:"last_used_at"`
	RevokedAt           *APITimestamp                   `json:"revoked_at"`
}

type AccessTokenPermissionResponse struct {
	Resource     string `json:"resource"`
	Level        string `json:"level"`
	RepositoryID string `json:"repository_id,omitempty"`
	OwnerID      string `json:"owner_id,omitempty"`
}

// OAuthAppResponse and OAuthAuthorizationResponse deliberately contain only
// public metadata. Client secrets and authorization tokens never have a
// response projection.
type OAuthAppResponse struct {
	ClientID    string       `json:"client_id"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	HomepageURL string       `json:"homepage_url,omitempty"`
	CreatedAt   APITimestamp `json:"created_at"`
}

type OAuthAuthorizationResponse struct {
	ClientID  string            `json:"client_id"`
	App       *OAuthAppResponse `json:"app"`
	Scopes    []string          `json:"scopes"`
	CreatedAt APITimestamp      `json:"created_at"`
}

type InstallationTokenResponse struct {
	Token       string            `json:"token"`
	ExpiresAt   APITimestamp      `json:"expires_at"`
	Permissions map[string]string `json:"permissions,omitempty"`
}

// PublicResponseTypes is the explicit registry used by the allowlist test and
// by future schema/document generators.  It intentionally excludes request
// bodies and the operational probe shape.
var PublicResponseTypes = []reflect.Type{
	reflect.TypeOf(UserResponse{}), reflect.TypeOf(ErrorResponse{}), reflect.TypeOf(OrganizationResponse{}), reflect.TypeOf(TeamResponse{}),
	reflect.TypeOf(RepositoryResponse{}), reflect.TypeOf(CollaboratorResponse{}), reflect.TypeOf(BranchResponse{}),
	reflect.TypeOf(TagResponse{}), reflect.TypeOf(CommitResponse{}), reflect.TypeOf(TreeResponse{}),
	reflect.TypeOf(BlobResponse{}), reflect.TypeOf(LabelResponse{}), reflect.TypeOf(MilestoneResponse{}),
	reflect.TypeOf(IssueResponse{}), reflect.TypeOf(IssueCommentResponse{}), reflect.TypeOf(PullRequestResponse{}),
	reflect.TypeOf(PullRequestReviewResponse{}), reflect.TypeOf(ReviewCommentResponse{}), reflect.TypeOf(ReleaseResponse{}),
	reflect.TypeOf(ReleaseAssetResponse{}), reflect.TypeOf(CheckRunResponse{}), reflect.TypeOf(CheckSuiteResponse{}),
	reflect.TypeOf(WorkflowRunResponse{}), reflect.TypeOf(NotificationResponse{}), reflect.TypeOf(HookResponse{}),
	reflect.TypeOf(HookDeliveryResponse{}), reflect.TypeOf(AppResponse{}), reflect.TypeOf(InstallationResponse{}),
	reflect.TypeOf(AccessTokenMetadataResponse{}), reflect.TypeOf(OAuthAppResponse{}),
	reflect.TypeOf(OAuthAuthorizationResponse{}), reflect.TypeOf(InstallationTokenResponse{}),
}

// ValidateResponseAllowlist validates the structural REST safety rules.  It is
// deliberately strict about anonymous fields and untagged fields.  A caller can
// provide an allowlist entry for every response and fail CI when a field is
// added without a deliberate public name.
func ValidateResponseAllowlist(allowlist map[string]map[string]bool) error {
	publicPackage := reflect.TypeOf(UserResponse{}).PkgPath()
	for _, typ := range PublicResponseTypes {
		fields, ok := allowlist[typ.Name()]
		if !ok {
			return fmt.Errorf("response %s is absent from the allowlist", typ.Name())
		}
		if err := validatePublicResponseType(typ, fields, publicPackage); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePublicResponseType is the single structural check used for a type
// added by a future resource.  It is exported so package-level schema tests can
// assert that an intentionally bad embedded domain or persistence row fails.
func ValidatePublicResponseType(typ reflect.Type, fields map[string]bool) error {
	return validatePublicResponseType(typ, fields, reflect.TypeOf(UserResponse{}).PkgPath())
}

func validatePublicResponseType(typ reflect.Type, fields map[string]bool, publicPackage string) error {
	if typ.Kind() != reflect.Struct {
		return fmt.Errorf("response %s is not a struct", typ.Name())
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.Anonymous {
			return fmt.Errorf("response %s embeds %s", typ.Name(), field.Type)
		}
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			return fmt.Errorf("response %s.%s has no public JSON name", typ.Name(), field.Name)
		}
		if !fields[tag] {
			return fmt.Errorf("response %s.%s is absent from the allowlist", typ.Name(), tag)
		}
		fieldType := field.Type
		for fieldType.Kind() == reflect.Pointer || fieldType.Kind() == reflect.Slice {
			fieldType = fieldType.Elem()
		}
		if fieldType.Kind() == reflect.Struct && fieldType.PkgPath() != publicPackage {
			return fmt.Errorf("response %s.%s contains non-API type %s", typ.Name(), field.Name, fieldType)
		}
	}
	actual := make(map[string]bool, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		actual[strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]] = true
	}
	for name := range fields {
		if !actual[name] {
			return fmt.Errorf("response %s has unknown allowlist field %s", typ.Name(), name)
		}
	}
	return nil
}

// PageOptions is the shared page/cursor query shape.
type PageOptions struct {
	Page    int
	PerPage int
	Cursor  string
}

const (
	DefaultPerPage = 30
	MaxPerPage     = 100
)

func ParsePageOptions(values url.Values) (PageOptions, error) {
	result := PageOptions{Page: 1, PerPage: DefaultPerPage}
	if raw := values.Get("page"); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return PageOptions{}, errors.New("page must be a positive integer")
		}
		result.Page = page
	}
	if raw := values.Get("per_page"); raw != "" {
		perPage, err := strconv.Atoi(raw)
		if err != nil || perPage < 1 {
			return PageOptions{}, errors.New("per_page must be a positive integer")
		}
		if perPage > MaxPerPage {
			perPage = MaxPerPage
		}
		result.PerPage = perPage
	}
	result.Cursor = values.Get("cursor")
	return result, nil
}

// PageResult contains a visible, already-filtered slice.  Callers must apply
// authorization filtering before invoking Paginate so totals never disclose
// private rows.
type PageResult[T any] struct {
	Items      []T
	Page       int
	PerPage    int
	Total      int
	NextCursor string
	PrevCursor string
}

func Paginate[T any](items []T, options PageOptions) PageResult[T] {
	if options.Page < 1 {
		options.Page = 1
	}
	if options.PerPage < 1 {
		options.PerPage = DefaultPerPage
	}
	if options.PerPage > MaxPerPage {
		options.PerPage = MaxPerPage
	}
	start := (options.Page - 1) * options.PerPage
	if start > len(items) {
		start = len(items)
	}
	end := start + options.PerPage
	if end > len(items) {
		end = len(items)
	}
	result := PageResult[T]{Items: items[start:end], Page: options.Page, PerPage: options.PerPage, Total: len(items)}
	if end < len(items) {
		result.NextCursor = EncodeCursor(end)
	}
	if start > 0 {
		result.PrevCursor = EncodeCursor(start - options.PerPage)
		if start-options.PerPage < 0 {
			result.PrevCursor = EncodeCursor(0)
		}
	}
	return result
}

func EncodeCursor(offset int) string {
	if offset < 0 {
		offset = 0
	}
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func DecodeCursor(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return 0, errors.New("invalid pagination cursor")
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("invalid pagination cursor")
	}
	return offset, nil
}

// PaginationLinks renders all four relations when their target exists.  The
// total is computed from the caller-visible collection.
func PaginationLinks(requestURL *url.URL, options PageOptions, total int) string {
	if requestURL == nil {
		return ""
	}
	if options.Page < 1 {
		options.Page = 1
	}
	if options.PerPage < 1 {
		options.PerPage = DefaultPerPage
	}
	if options.PerPage > MaxPerPage {
		options.PerPage = MaxPerPage
	}
	last := (total + options.PerPage - 1) / options.PerPage
	if last < 1 {
		last = 1
	}
	query := requestURL.Query()
	links := make([]string, 0, 4)
	appendLink := func(relation string, page int) {
		copyURL := *requestURL
		copyQuery := query
		copyQuery.Set("page", strconv.Itoa(page))
		copyURL.RawQuery = copyQuery.Encode()
		links = append(links, "<"+copyURL.String()+">; rel=\""+relation+"\"")
	}
	if options.Page > 1 {
		appendLink("first", 1)
		appendLink("prev", options.Page-1)
	}
	if options.Page < last {
		appendLink("next", options.Page+1)
	}
	if options.Page != last && total > 0 {
		appendLink("last", last)
	}
	return strings.Join(links, ", ")
}

func SetPaginationHeaders(w http.ResponseWriter, request *http.Request, options PageOptions, total int) {
	if request == nil {
		return
	}
	if link := PaginationLinks(request.URL, options, total); link != "" {
		w.Header().Set("Link", link)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
}

// ValidateFilterSort enforces endpoint-specific query allowlists.
func ValidateFilterSort(values url.Values, filters, sorts map[string]bool) error {
	for key := range values {
		switch key {
		case "page", "per_page", "cursor":
			continue
		case "sort":
			value := values.Get(key)
			if value != "" && !sorts[value] {
				return fmt.Errorf("sort %q is not supported", value)
			}
		default:
			if !filters[key] {
				return fmt.Errorf("filter %q is not supported", key)
			}
		}
	}
	return nil
}

func StrongETag(updatedAt time.Time, content any) (string, error) {
	body, err := EncodeJSON(content)
	if err != nil {
		return "", err
	}
	return StrongETagBytes(updatedAt, body), nil
}

func StrongETagBytes(updatedAt time.Time, body []byte) string {
	hash := sha256.New()
	_, _ = hash.Write([]byte(updatedAt.UTC().Format(time.RFC3339Nano)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write(body)
	return `"` + hex.EncodeToString(hash.Sum(nil)) + `"`
}

// WriteConditionalJSON implements the complete GET conditional contract.
// Matching If-None-Match or If-Modified-Since returns a byte-empty 304.
func WriteConditionalJSON(w http.ResponseWriter, r *http.Request, status int, updatedAt time.Time, value any) error {
	body, err := EncodeJSON(value)
	if err != nil {
		return err
	}
	etag := StrongETagBytes(updatedAt, body)
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", updatedAt.UTC().Format(http.TimeFormat))
	w.Header().Set("Cache-Control", "private, must-revalidate")
	w.Header().Set("Vary", "Accept, Accept-Encoding, Authorization")
	if r != nil && (MatchesETag(r.Header.Get("If-None-Match"), etag) || ModifiedSince(r.Header.Get("If-Modified-Since"), updatedAt)) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}

func MatchesETag(header, current string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == current {
			return true
		}
	}
	return false
}

func ModifiedSince(header string, updatedAt time.Time) bool {
	if header == "" {
		return false
	}
	parsed, err := http.ParseTime(header)
	return err == nil && !updatedAt.After(parsed.Add(time.Second))
}

var ErrPreconditionFailed = errors.New("the resource has changed since it was read")

func CheckIfMatch(header, current string) error {
	if header == "" {
		return nil
	}
	if !MatchesETag(header, current) {
		return ErrPreconditionFailed
	}
	return nil
}

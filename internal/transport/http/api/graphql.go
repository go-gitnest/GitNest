package api

// This is a deliberately small GraphQL transport. It parses the published
// query shape with a bounded, hand-written parser and delegates every resource
// read to the same application services used by REST. It does not expose a
// database or persistence row to a resolver.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	DefaultGraphQLMaxDepth      = 10
	DefaultGraphQLMaxComplexity = 200
	MaxGraphQLRequestBytes      = 1 << 20
	defaultGraphQLPageSize      = 30
	maxGraphQLPageSize          = 100
)

// GraphQLConfig controls the cheap, pre-execution protections on the endpoint.
// Introspection is off by default, including for production. Operators can
// explicitly enable it for a development instance.
type GraphQLConfig struct {
	MaxDepth           int
	MaxComplexity      int
	AllowIntrospection bool
	Production         bool
	PersistedQueries   map[string]string
}

func DefaultGraphQLConfig() GraphQLConfig {
	return GraphQLConfig{MaxDepth: DefaultGraphQLMaxDepth, MaxComplexity: DefaultGraphQLMaxComplexity}
}

func NewGraphQLConfig(production bool) GraphQLConfig {
	config := DefaultGraphQLConfig()
	config.Production = production
	return config
}

func (c GraphQLConfig) normalized() GraphQLConfig {
	if c.MaxDepth <= 0 {
		c.MaxDepth = DefaultGraphQLMaxDepth
	}
	if c.MaxComplexity <= 0 {
		c.MaxComplexity = DefaultGraphQLMaxComplexity
	}
	return c
}

// GraphQLServices is the application-service seam for GraphQL. All fields are
// consumer-owned interfaces, which keeps tests independent of PostgreSQL and
// prevents a resolver from reaching a store.
type GraphQLServices struct {
	Accounts      AccountService
	Owners        RepositoryOwnerLookup
	Repositories  RepositoryService
	Organizations OrganizationService
	Issues        IssueService
	PullRequests  PullRequestLifecycleService
}

// GraphQLHandler serves POST /api/graphql.
type GraphQLHandler struct {
	services  GraphQLServices
	config    GraphQLConfig
	mu        sync.RWMutex
	persisted map[string]string
}

func NewGraphQLHandler(services GraphQLServices, config GraphQLConfig) *GraphQLHandler {
	config = config.normalized()
	persisted := make(map[string]string, len(config.PersistedQueries))
	for hash, query := range config.PersistedQueries {
		persisted[hash] = query
	}
	return &GraphQLHandler{services: services, config: config, persisted: persisted}
}

// RegisterGraphQL mounts the one GraphQL endpoint. The mux pattern rejects
// other methods before the executor is reached.
func RegisterGraphQL(mux *http.ServeMux, services GraphQLServices, config GraphQLConfig) *GraphQLHandler {
	handler := NewGraphQLHandler(services, config)
	mux.Handle("POST /api/graphql", handler)
	return handler
}

// RegisterPersistedQuery adds a hash-addressed query without exposing the
// query text in a request. The hash is the lowercase SHA-256 of the UTF-8
// query document.
func (h *GraphQLHandler) RegisterPersistedQuery(hash, query string) error {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if len(hash) != sha256.Size*2 {
		return errors.New("persisted query hash must be a SHA-256 value")
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return errors.New("persisted query hash must be hexadecimal")
	}
	if strings.TrimSpace(query) == "" {
		return errors.New("persisted query cannot be empty")
	}
	digest := sha256.Sum256([]byte(query))
	if hex.EncodeToString(digest[:]) != hash {
		return errors.New("persisted query hash does not match query")
	}
	h.mu.Lock()
	h.persisted[hash] = query
	h.mu.Unlock()
	return nil
}

func (h *GraphQLHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeGraphQLError(w, http.StatusMethodNotAllowed, "GraphQL accepts POST requests only")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxGraphQLRequestBytes)
	var request struct {
		Query         string         `json:"query"`
		OperationName string         `json:"operationName"`
		Variables     map[string]any `json:"variables"`
		Extensions    struct {
			PersistedQuery struct {
				Version    int    `json:"version"`
				SHA256Hash string `json:"sha256Hash"`
			} `json:"persistedQuery"`
		} `json:"extensions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "the GraphQL request body could not be read")
		return
	}
	query, err := h.resolvePersistedQuery(request.Query, request.Extensions.PersistedQuery.SHA256Hash)
	if err != nil {
		writeGraphQLError(w, http.StatusBadRequest, err.Error())
		return
	}
	document, err := parseGraphQL(query)
	if err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "the GraphQL query could not be parsed")
		return
	}
	analysis := analyzeGraphQL(document)
	if analysis.introspection && !h.config.AllowIntrospection {
		writeGraphQLError(w, http.StatusBadRequest, "GraphQL introspection is disabled")
		return
	}
	if analysis.depth > h.config.MaxDepth {
		writeGraphQLError(w, http.StatusBadRequest, "the GraphQL query exceeds the maximum depth")
		return
	}
	if analysis.complexity > h.config.MaxComplexity {
		writeGraphQLError(w, http.StatusBadRequest, "the GraphQL query exceeds the maximum complexity")
		return
	}
	data, executionErrors := h.execute(r.Context(), r, document, request.Variables)
	response := map[string]any{"data": data}
	if len(executionErrors) > 0 {
		response["errors"] = executionErrors
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		writeGraphQLError(w, http.StatusInternalServerError, "the GraphQL response could not be encoded")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(encoded, '\n'))
}

func (h *GraphQLHandler) resolvePersistedQuery(query, hash string) (string, error) {
	query = strings.TrimSpace(query)
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		if query == "" {
			return "", errors.New("a query or persisted query hash is required")
		}
		return query, nil
	}
	if len(hash) != sha256.Size*2 {
		return "", errors.New("persisted query hash must be a SHA-256 value")
	}
	if query != "" {
		digest := sha256.Sum256([]byte(query))
		if hex.EncodeToString(digest[:]) != hash {
			return "", errors.New("persisted query hash does not match query")
		}
		h.mu.Lock()
		h.persisted[hash] = query
		h.mu.Unlock()
		return query, nil
	}
	h.mu.RLock()
	query = h.persisted[hash]
	h.mu.RUnlock()
	if query == "" {
		return "", errors.New("persisted query was not found")
	}
	return query, nil
}

func writeGraphQLError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errors":[{"message":"` + escapeGraphQLMessage(message) + `"}]}` + "\n"))
}

func escapeGraphQLMessage(message string) string {
	encoded, _ := json.Marshal(message)
	if len(encoded) >= 2 {
		return string(encoded[1 : len(encoded)-1])
	}
	return ""
}

type gqlVariable struct{ name string }

type gqlField struct {
	Name      string
	Alias     string
	Arguments map[string]any
	Selection []gqlField
}

type gqlToken struct {
	kind byte
	text string
}

func parseGraphQL(query string) ([]gqlField, error) {
	tokens, err := lexGraphQL(query)
	if err != nil {
		return nil, err
	}
	parser := gqlParser{tokens: tokens}
	if parser.peekName("query") || parser.peekName("mutation") || parser.peekName("subscription") {
		op := parser.next().text
		if op != "query" {
			return nil, errors.New("only query operations are supported")
		}
		if parser.peek().kind == 'n' {
			parser.next()
		}
		if parser.peek().kind == '(' {
			if err := parser.skipBalanced('(', ')'); err != nil {
				return nil, err
			}
		}
	}
	selection, err := parser.selectionSet()
	if err != nil {
		return nil, err
	}
	if parser.peek().kind != 0 {
		return nil, errors.New("unexpected tokens after GraphQL selection")
	}
	return selection, nil
}

type gqlParser struct {
	tokens []gqlToken
	pos    int
}

func (p *gqlParser) peek() gqlToken {
	if p.pos >= len(p.tokens) {
		return gqlToken{}
	}
	return p.tokens[p.pos]
}

func (p *gqlParser) next() gqlToken {
	token := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return token
}

func (p *gqlParser) peekName(name string) bool {
	return p.peek().kind == 'n' && p.peek().text == name
}

func (p *gqlParser) expect(kind byte) error {
	if p.peek().kind != kind {
		return fmt.Errorf("expected GraphQL token %q", string(kind))
	}
	p.next()
	return nil
}

func (p *gqlParser) selectionSet() ([]gqlField, error) {
	if err := p.expect('{'); err != nil {
		return nil, err
	}
	fields := make([]gqlField, 0)
	for p.peek().kind != '}' {
		if p.peek().kind == 0 {
			return nil, errors.New("unterminated GraphQL selection")
		}
		field, err := p.field()
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	p.next()
	return fields, nil
}

func (p *gqlParser) field() (gqlField, error) {
	name := p.next()
	if name.kind != 'n' {
		return gqlField{}, errors.New("GraphQL field name is required")
	}
	field := gqlField{Name: name.text, Alias: name.text, Arguments: map[string]any{}}
	if p.peek().kind == ':' {
		p.next()
		alias := name.text
		actual := p.next()
		if actual.kind != 'n' {
			return gqlField{}, errors.New("GraphQL alias must name a field")
		}
		field = gqlField{Name: actual.text, Alias: alias, Arguments: map[string]any{}}
	}
	if p.peek().kind == '(' {
		arguments, err := p.arguments()
		if err != nil {
			return gqlField{}, err
		}
		field.Arguments = arguments
	}
	// Directives do not change the service contract in this minimal schema. They
	// are skipped structurally so a client can include @skip/@include without
	// allowing a directive to bypass preflight limits.
	for p.peek().kind == '@' {
		p.next()
		if p.next().kind != 'n' {
			return gqlField{}, errors.New("GraphQL directive name is required")
		}
		if p.peek().kind == '(' {
			if _, err := p.arguments(); err != nil {
				return gqlField{}, err
			}
		}
	}
	if p.peek().kind == '{' {
		selection, err := p.selectionSet()
		if err != nil {
			return gqlField{}, err
		}
		field.Selection = selection
	}
	return field, nil
}

func (p *gqlParser) arguments() (map[string]any, error) {
	if err := p.expect('('); err != nil {
		return nil, err
	}
	result := map[string]any{}
	for p.peek().kind != ')' {
		name := p.next()
		if name.kind != 'n' {
			return nil, errors.New("GraphQL argument name is required")
		}
		if err := p.expect(':'); err != nil {
			return nil, err
		}
		value, err := p.value()
		if err != nil {
			return nil, err
		}
		result[name.text] = value
	}
	p.next()
	return result, nil
}

func (p *gqlParser) value() (any, error) {
	token := p.next()
	switch token.kind {
	case '$':
		name := p.next()
		if name.kind != 'n' {
			return nil, errors.New("GraphQL variable name is required")
		}
		return gqlVariable{name: name.text}, nil
	case 's':
		return token.text, nil
	case 'i':
		value, err := strconv.ParseInt(token.text, 10, 64)
		if err != nil {
			return nil, errors.New("GraphQL integer argument is invalid")
		}
		return value, nil
	case 'n':
		switch token.text {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "null":
			return nil, nil
		default:
			return token.text, nil
		}
	case '[':
		values := []any{}
		for p.peek().kind != ']' {
			value, err := p.value()
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		p.next()
		return values, nil
	default:
		return nil, errors.New("GraphQL argument value is invalid")
	}
}

func (p *gqlParser) skipBalanced(open, close byte) error {
	if p.peek().kind != open {
		return errors.New("GraphQL balanced section is missing")
	}
	depth := 0
	for {
		token := p.next()
		if token.kind == 0 {
			return errors.New("unterminated GraphQL balanced section")
		}
		if token.kind == open {
			depth++
		}
		if token.kind == close {
			depth--
			if depth == 0 {
				return nil
			}
		}
	}
}

func lexGraphQL(query string) ([]gqlToken, error) {
	tokens := make([]gqlToken, 0)
	for index := 0; index < len(query); {
		char := query[index]
		if unicode.IsSpace(rune(char)) || char == ',' {
			index++
			continue
		}
		if char == '#' {
			for index < len(query) && query[index] != '\n' {
				index++
			}
			continue
		}
		if index+2 < len(query) && query[index:index+3] == "..." {
			return nil, errors.New("GraphQL fragments are not supported by this endpoint")
		}
		if strings.ContainsRune("{}():!$@[]", rune(char)) {
			tokens = append(tokens, gqlToken{kind: char})
			index++
			continue
		}
		if char == '"' {
			start := index
			index++
			for index < len(query) {
				if query[index] == '\\' {
					index += 2
					continue
				}
				if query[index] == '"' {
					index++
					break
				}
				index++
			}
			if index > len(query) || query[index-1] != '"' {
				return nil, errors.New("unterminated GraphQL string")
			}
			value, err := strconv.Unquote(query[start:index])
			if err != nil {
				return nil, errors.New("invalid GraphQL string")
			}
			tokens = append(tokens, gqlToken{kind: 's', text: value})
			continue
		}
		if unicode.IsLetter(rune(char)) || char == '_' {
			start := index
			index++
			for index < len(query) && (unicode.IsLetter(rune(query[index])) || unicode.IsDigit(rune(query[index])) || query[index] == '_') {
				index++
			}
			tokens = append(tokens, gqlToken{kind: 'n', text: query[start:index]})
			continue
		}
		if char == '-' || unicode.IsDigit(rune(char)) {
			start := index
			index++
			for index < len(query) && unicode.IsDigit(rune(query[index])) {
				index++
			}
			tokens = append(tokens, gqlToken{kind: 'i', text: query[start:index]})
			continue
		}
		return nil, errors.New("invalid GraphQL character")
	}
	return tokens, nil
}

type graphqlAnalysis struct {
	depth         int
	complexity    int
	introspection bool
}

func analyzeGraphQL(fields []gqlField) graphqlAnalysis {
	analysis := graphqlAnalysis{}
	var walk func([]gqlField, int)
	walk = func(current []gqlField, depth int) {
		if depth > analysis.depth {
			analysis.depth = depth
		}
		for _, field := range current {
			analysis.complexity++
			if strings.HasPrefix(field.Name, "__") {
				analysis.introspection = true
			}
			if len(field.Selection) > 0 {
				walk(field.Selection, depth+1)
			}
		}
	}
	walk(fields, 1)
	return analysis
}

type gqlUserNode struct{ user identity.User }
type gqlOrganizationNode struct{ org organizations.Organization }
type gqlRepositoryNode struct {
	row       repository.Repository
	owner     string
	principal repository.Principal
	h         *GraphQLHandler
}
type gqlIssueNode struct {
	issue      issues.Issue
	repository *gqlRepositoryNode
}
type gqlPullRequestNode struct {
	pullRequest pullrequest.PullRequest
	repository  *gqlRepositoryNode
}

type graphqlError struct {
	Message string `json:"message"`
}

func (h *GraphQLHandler) execute(ctx context.Context, r *http.Request, fields []gqlField, variables map[string]any) (map[string]any, []graphqlError) {
	principal, user := h.requestPrincipal(r)
	data := make(map[string]any)
	var executionErrors []graphqlError
	for _, field := range fields {
		value, err := h.executeRootField(ctx, principal, user, field, variables)
		data[field.Alias] = value
		if err != nil {
			executionErrors = append(executionErrors, graphqlError{Message: err.Error()})
		}
	}
	return data, executionErrors
}

func (h *GraphQLHandler) requestPrincipal(r *http.Request) (repository.Principal, identity.User) {
	if h.services.Accounts == nil {
		return repository.Anonymous(), identity.User{}
	}
	token := accessToken(r)
	if token == "" {
		return repository.Anonymous(), identity.User{}
	}
	if identity.IsApplicationAccessToken(token) {
		resolver, ok := h.services.Accounts.(identity.AccessCredentialResolver)
		if !ok {
			return repository.Anonymous(), identity.User{}
		}
		credential, err := resolver.ResolveAccessCredential(r.Context(), token)
		if err != nil {
			return repository.Anonymous(), identity.User{}
		}
		return repository.PrincipalForCredential(credential), credential.User
	}
	user := viewer(r, h.services.Accounts)
	return principalFor(user), user
}

func (h *GraphQLHandler) executeRootField(ctx context.Context, principal repository.Principal, viewerUser identity.User, field gqlField, variables map[string]any) (any, error) {
	args := resolveVariables(field.Arguments, variables)
	switch field.Name {
	case "__typename":
		return "Query", nil
	case "viewer":
		if viewerUser.ID == "" {
			return nil, nil
		}
		return h.executeNode(ctx, principal, &gqlUserNode{user: viewerUser}, field.Selection, variables, "User")
	case "user":
		login, _ := args["login"].(string)
		if h.services.Owners == nil || login == "" {
			return nil, nil
		}
		user, err := h.services.Owners.OwnerByUsername(ctx, login)
		if err != nil || user.IsOrganization {
			return nil, nil
		}
		return h.executeNode(ctx, principal, &gqlUserNode{user: user}, field.Selection, variables, "User")
	case "organization":
		login, _ := args["login"].(string)
		if h.services.Organizations == nil || login == "" {
			return nil, nil
		}
		org, err := h.services.Organizations.Get(ctx, principal, login)
		if err != nil {
			return nil, nil
		}
		return h.executeNode(ctx, principal, &gqlOrganizationNode{org: org}, field.Selection, variables, "Organization")
	case "repository":
		return h.resolveRepositoryNode(ctx, principal, args, field.Selection, variables)
	case "issue":
		return h.resolveIssueNode(ctx, principal, args, field.Selection, variables)
	case "pullRequest":
		return h.resolvePullRequestNode(ctx, principal, args, field.Selection, variables)
	case "search":
		// Search is intentionally a service-shaped empty connection until the
		// discovery phase lands. It has stable cursor/pageInfo semantics and does
		// not inspect a store or disclose private rows.
		return emptyConnection(field.Selection, "SearchResult"), nil
	case "__schema", "__type":
		if !h.config.AllowIntrospection {
			return nil, errors.New("GraphQL introspection is disabled")
		}
		return map[string]any{"queryType": map[string]any{"name": "Query"}}, nil
	default:
		return nil, fmt.Errorf("unknown GraphQL field %q", field.Name)
	}
}

func (h *GraphQLHandler) resolveRepositoryNode(ctx context.Context, principal repository.Principal, args map[string]any, selection []gqlField, variables map[string]any) (any, error) {
	owner, _ := args["owner"].(string)
	name, _ := args["name"].(string)
	if h.services.Owners == nil || h.services.Repositories == nil || owner == "" || name == "" {
		return nil, nil
	}
	identityOwner, err := h.services.Owners.OwnerByUsername(ctx, owner)
	if err != nil {
		return nil, nil
	}
	var row repository.Repository
	if identityOwner.IsOrganization {
		resolver, ok := h.services.Repositories.(interface {
			ResolveOrganization(context.Context, repository.Principal, string, string) (repository.Repository, repository.Level, error)
		})
		if !ok {
			return nil, nil
		}
		row, _, err = resolver.ResolveOrganization(ctx, principal, identityOwner.ID, name)
	} else {
		row, _, err = h.services.Repositories.Resolve(ctx, principal, identityOwner.ID, name)
	}
	if err != nil {
		// ErrNotFound is the shared authorization result for both an absent
		// repository and an unreadable private one. GraphQL returns a null node
		// and does not add an existence-disclosing error.
		return nil, nil
	}
	node := &gqlRepositoryNode{row: row, owner: owner, principal: principal, h: h}
	return h.executeNode(ctx, principal, node, selection, variables, "Repository")
}

func (h *GraphQLHandler) resolveIssueNode(ctx context.Context, principal repository.Principal, args map[string]any, selection []gqlField, variables map[string]any) (any, error) {
	repo, err := h.repositoryForArgs(ctx, principal, args)
	if err != nil || repo == nil || h.services.Issues == nil {
		return nil, nil
	}
	number, ok := integerArgument(args["number"])
	if !ok {
		return nil, nil
	}
	issue, err := h.services.Issues.Get(ctx, issues.GetInput{Actor: principal, RepositoryID: repo.row.ID, Number: number})
	if err != nil {
		return nil, nil
	}
	return h.executeNode(ctx, principal, &gqlIssueNode{issue: issue, repository: repo}, selection, variables, "Issue")
}

func (h *GraphQLHandler) resolvePullRequestNode(ctx context.Context, principal repository.Principal, args map[string]any, selection []gqlField, variables map[string]any) (any, error) {
	repo, err := h.repositoryForArgs(ctx, principal, args)
	if err != nil || repo == nil || h.services.PullRequests == nil {
		return nil, nil
	}
	number, ok := integerArgument(args["number"])
	if !ok {
		return nil, nil
	}
	pull, err := h.services.PullRequests.Get(ctx, pullrequest.GetInput{Actor: principal, RepositoryID: repo.row.ID, Number: number})
	if err != nil {
		return nil, nil
	}
	return h.executeNode(ctx, principal, &gqlPullRequestNode{pullRequest: pull, repository: repo}, selection, variables, "PullRequest")
}

func (h *GraphQLHandler) repositoryForArgs(ctx context.Context, principal repository.Principal, args map[string]any) (*gqlRepositoryNode, error) {
	owner, _ := args["owner"].(string)
	name, _ := args["name"].(string)
	if h.services.Owners == nil || h.services.Repositories == nil || owner == "" || name == "" {
		return nil, nil
	}
	identityOwner, err := h.services.Owners.OwnerByUsername(ctx, owner)
	if err != nil {
		return nil, nil
	}
	var row repository.Repository
	if identityOwner.IsOrganization {
		resolver, ok := h.services.Repositories.(interface {
			ResolveOrganization(context.Context, repository.Principal, string, string) (repository.Repository, repository.Level, error)
		})
		if !ok {
			return nil, nil
		}
		row, _, err = resolver.ResolveOrganization(ctx, principal, identityOwner.ID, name)
	} else {
		row, _, err = h.services.Repositories.Resolve(ctx, principal, identityOwner.ID, name)
	}
	if err != nil {
		return nil, err
	}
	return &gqlRepositoryNode{row: row, owner: owner, principal: principal, h: h}, nil
}

func (h *GraphQLHandler) executeNode(ctx context.Context, principal repository.Principal, node any, selection []gqlField, variables map[string]any, typeName string) (map[string]any, error) {
	result := make(map[string]any)
	for _, field := range selection {
		args := resolveVariables(field.Arguments, variables)
		var value any
		var err error
		switch typed := node.(type) {
		case *gqlUserNode:
			value, err = h.userField(ctx, principal, typed, field, args, variables)
		case *gqlOrganizationNode:
			value, err = h.organizationField(ctx, principal, typed, field, args, variables)
		case *gqlRepositoryNode:
			value, err = h.repositoryField(ctx, principal, typed, field, args, variables)
		case *gqlIssueNode:
			value, err = h.issueField(ctx, principal, typed, field, args, variables)
		case *gqlPullRequestNode:
			value, err = h.pullRequestField(ctx, principal, typed, field, args, variables)
		default:
			return nil, fmt.Errorf("unsupported GraphQL node %s", typeName)
		}
		result[field.Alias] = value
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (h *GraphQLHandler) userField(ctx context.Context, principal repository.Principal, node *gqlUserNode, field gqlField, args map[string]any, variables map[string]any) (any, error) {
	switch field.Name {
	case "__typename":
		return "User", nil
	case "id":
		return node.user.ID, nil
	case "login", "username":
		return node.user.Username, nil
	case "email":
		return node.user.Email, nil
	case "isAdmin", "is_admin":
		return node.user.IsAdmin, nil
	case "status":
		return string(node.user.Status), nil
	case "createdAt":
		return node.user.CreatedAt.UTC().Format(time.RFC3339Nano), nil
	case "repositories":
		if h.services.Repositories == nil {
			return emptyConnection(field.Selection, "Repository"), nil
		}
		page, err := h.services.Repositories.List(ctx, repository.ListQuery{Viewer: principal, OwnerID: node.user.ID, Limit: graphqlLimit(args), Offset: 0})
		if err != nil {
			return emptyConnection(field.Selection, "Repository"), nil
		}
		nodes := make([]any, 0, len(page.Repositories))
		for _, row := range page.Repositories {
			nodes = append(nodes, &gqlRepositoryNode{row: row, owner: node.user.Username, principal: principal, h: h})
		}
		return h.connection(ctx, principal, nodes, page.HasMore, field.Selection, variables), nil
	default:
		return nil, fmt.Errorf("unknown User field %q", field.Name)
	}
}

func (h *GraphQLHandler) organizationField(ctx context.Context, principal repository.Principal, node *gqlOrganizationNode, field gqlField, args map[string]any, variables map[string]any) (any, error) {
	switch field.Name {
	case "__typename":
		return "Organization", nil
	case "id":
		return node.org.ID, nil
	case "login", "name":
		if field.Name == "name" && node.org.DisplayName != "" {
			return node.org.DisplayName, nil
		}
		return node.org.Login, nil
	case "description", "bio":
		return node.org.Bio, nil
	case "avatarUrl", "avatarURL":
		return node.org.AvatarURL, nil
	case "location":
		return node.org.Location, nil
	case "website", "websiteUrl":
		return node.org.Website, nil
	case "repositories":
		if h.services.Repositories == nil {
			return emptyConnection(field.Selection, "Repository"), nil
		}
		page, err := h.services.Repositories.List(ctx, repository.ListQuery{Viewer: principal, OrganizationID: node.org.ID, Limit: graphqlLimit(args), Offset: 0})
		if err != nil {
			return emptyConnection(field.Selection, "Repository"), nil
		}
		nodes := make([]any, 0, len(page.Repositories))
		for _, row := range page.Repositories {
			nodes = append(nodes, &gqlRepositoryNode{row: row, owner: node.org.Login, principal: principal, h: h})
		}
		return h.connection(ctx, principal, nodes, page.HasMore, field.Selection, variables), nil
	default:
		return nil, fmt.Errorf("unknown Organization field %q", field.Name)
	}
}

func (h *GraphQLHandler) repositoryField(ctx context.Context, principal repository.Principal, node *gqlRepositoryNode, field gqlField, args map[string]any, variables map[string]any) (any, error) {
	switch field.Name {
	case "__typename":
		return "Repository", nil
	case "id":
		return node.row.ID, nil
	case "name":
		return node.row.Name, nil
	case "nameWithOwner", "fullName":
		return node.owner + "/" + node.row.Name, nil
	case "description":
		return node.row.Description, nil
	case "isPrivate", "private":
		return node.row.Visibility == repository.VisibilityPrivate, nil
	case "isArchived", "archived":
		return node.row.Archived, nil
	case "defaultBranch":
		return map[string]any{"name": node.row.DefaultBranch}, nil
	case "viewerPermission", "permission":
		permissioner, ok := h.services.Repositories.(interface {
			Permission(context.Context, repository.Principal, repository.Repository) (repository.Level, error)
		})
		if !ok {
			return nil, nil
		}
		level, err := permissioner.Permission(ctx, principal, node.row)
		if err != nil {
			return nil, nil
		}
		return strings.ToUpper(level.String()), nil
	case "issues":
		if h.services.Issues == nil {
			return emptyConnection(field.Selection, "Issue"), nil
		}
		before := issueCursor(args["after"])
		page, err := h.services.Issues.List(ctx, issues.ListInput{Actor: principal, RepositoryID: node.row.ID, Limit: graphqlLimit(args), Before: before})
		if err != nil {
			return emptyConnection(field.Selection, "Issue"), nil
		}
		nodes := make([]any, 0, len(page.Issues))
		for _, item := range page.Issues {
			nodes = append(nodes, &gqlIssueNode{issue: item, repository: node})
		}
		return h.connection(ctx, principal, nodes, page.HasMore, field.Selection, variables), nil
	case "pullRequests":
		if h.services.PullRequests == nil {
			return emptyConnection(field.Selection, "PullRequest"), nil
		}
		page, err := h.services.PullRequests.List(ctx, pullrequest.ListInput{Actor: principal, RepositoryID: node.row.ID, Limit: graphqlLimit(args), Before: pullCursor(args["after"])})
		if err != nil {
			return emptyConnection(field.Selection, "PullRequest"), nil
		}
		nodes := make([]any, 0, len(page.PullRequests))
		for _, item := range page.PullRequests {
			nodes = append(nodes, &gqlPullRequestNode{pullRequest: item, repository: node})
		}
		return h.connection(ctx, principal, nodes, page.HasMore, field.Selection, variables), nil
	default:
		return nil, fmt.Errorf("unknown Repository field %q", field.Name)
	}
}

func (h *GraphQLHandler) issueField(ctx context.Context, principal repository.Principal, node *gqlIssueNode, field gqlField, args map[string]any, variables map[string]any) (any, error) {
	switch field.Name {
	case "__typename":
		return "Issue", nil
	case "id":
		return node.issue.ID, nil
	case "number":
		return node.issue.Number, nil
	case "title":
		return node.issue.Title, nil
	case "body":
		return node.issue.Body, nil
	case "state":
		return strings.ToUpper(string(node.issue.State)), nil
	case "author", "user":
		if node.issue.AuthorID == "" && node.issue.AuthorName == "" {
			return nil, nil
		}
		return h.userNodeByName(ctx, node.issue.AuthorName, field.Selection, principal, variables), nil
	case "repository":
		return h.executeNode(ctx, principal, node.repository, field.Selection, variables, "Repository")
	case "createdAt":
		return node.issue.CreatedAt.UTC().Format(time.RFC3339Nano), nil
	case "updatedAt":
		return node.issue.UpdatedAt.UTC().Format(time.RFC3339Nano), nil
	case "closedAt":
		if node.issue.ClosedAt == nil {
			return nil, nil
		}
		return node.issue.ClosedAt.UTC().Format(time.RFC3339Nano), nil
	default:
		return nil, fmt.Errorf("unknown Issue field %q", field.Name)
	}
}

func (h *GraphQLHandler) pullRequestField(ctx context.Context, principal repository.Principal, node *gqlPullRequestNode, field gqlField, args map[string]any, variables map[string]any) (any, error) {
	switch field.Name {
	case "__typename":
		return "PullRequest", nil
	case "id":
		return node.pullRequest.ID, nil
	case "number":
		return node.pullRequest.Number, nil
	case "title":
		return node.pullRequest.Title, nil
	case "body":
		return node.pullRequest.Body, nil
	case "state":
		return strings.ToUpper(string(node.pullRequest.State)), nil
	case "isDraft", "draft":
		return node.pullRequest.Draft, nil
	case "author", "user":
		if node.pullRequest.AuthorID == "" {
			return nil, nil
		}
		if h.services.Owners == nil {
			return nil, nil
		}
		user, err := h.services.Owners.AccountByID(ctx, node.pullRequest.AuthorID)
		if err != nil {
			return nil, nil
		}
		return h.executeNode(ctx, principal, &gqlUserNode{user: user}, field.Selection, variables, "User")
	case "repository":
		return h.executeNode(ctx, principal, node.repository, field.Selection, variables, "Repository")
	case "createdAt":
		return node.pullRequest.CreatedAt.UTC().Format(time.RFC3339Nano), nil
	case "updatedAt":
		return node.pullRequest.UpdatedAt.UTC().Format(time.RFC3339Nano), nil
	case "closedAt":
		if node.pullRequest.ClosedAt == nil {
			return nil, nil
		}
		return node.pullRequest.ClosedAt.UTC().Format(time.RFC3339Nano), nil
	default:
		return nil, fmt.Errorf("unknown PullRequest field %q", field.Name)
	}
}

func (h *GraphQLHandler) userNodeByName(ctx context.Context, name string, selection []gqlField, principal repository.Principal, variables map[string]any) map[string]any {
	if h.services.Owners == nil || name == "" {
		return nil
	}
	user, err := h.services.Owners.OwnerByUsername(ctx, name)
	if err != nil {
		return nil
	}
	result, err := h.executeNode(ctx, principal, &gqlUserNode{user: user}, selection, variables, "User")
	if err != nil {
		return nil
	}
	return result
}

func (h *GraphQLHandler) connection(ctx context.Context, principal repository.Principal, nodes []any, hasNext bool, selection []gqlField, variables map[string]any) map[string]any {
	items := make([]any, 0, len(nodes))
	edges := make([]any, 0, len(nodes))
	for _, node := range nodes {
		cursor := ""
		switch typed := node.(type) {
		case *gqlIssueNode:
			cursor = EncodeGraphQLCursor(issues.SortKeyOf(typed.issue).CreatedAt, issues.SortKeyOf(typed.issue).ID)
		case *gqlPullRequestNode:
			cursor = EncodeGraphQLCursor(pullrequest.SortKeyOf(typed.pullRequest).CreatedAt, pullrequest.SortKeyOf(typed.pullRequest).ID)
		default:
			cursor = EncodeGraphQLCursor(time.Time{}, fmt.Sprintf("%d", len(items)))
		}
		value, err := h.executeNode(ctx, principal, node, connectionNodeSelection(selection), variables, "Node")
		if err != nil {
			value = nil
		}
		items = append(items, value)
		edges = append(edges, map[string]any{"cursor": cursor, "node": value})
	}
	endCursor := ""
	startCursor := ""
	if len(edges) > 0 {
		startCursor, _ = edges[0].(map[string]any)["cursor"].(string)
		endCursor, _ = edges[len(edges)-1].(map[string]any)["cursor"].(string)
	}
	pageInfo := map[string]any{"hasNextPage": hasNext, "hasPreviousPage": false, "startCursor": startCursor, "endCursor": endCursor}
	result := map[string]any{"nodes": items, "edges": edges, "pageInfo": pageInfo}
	return selectConnectionFields(result, selection)
}

func selectionForConnection(selection []gqlField, name string) []gqlField {
	for _, field := range selection {
		if field.Name == name {
			return field.Selection
		}
	}
	return selection
}

func connectionNodeSelection(selection []gqlField) []gqlField {
	for _, field := range selection {
		if field.Name == "nodes" {
			return field.Selection
		}
		if field.Name == "edges" {
			for _, nested := range field.Selection {
				if nested.Name == "node" {
					return nested.Selection
				}
			}
		}
	}
	return nil
}

func selectConnectionFields(value map[string]any, selection []gqlField) map[string]any {
	if len(selection) == 0 {
		return value
	}
	selected := make(map[string]any)
	for _, field := range selection {
		switch field.Name {
		case "nodes", "edges", "pageInfo":
			selected[field.Alias] = value[field.Name]
		default:
			selected[field.Alias] = nil
		}
	}
	return selected
}

func emptyConnection(selection []gqlField, _ string) map[string]any {
	return selectConnectionFields(map[string]any{
		"nodes": []any{}, "edges": []any{},
		"pageInfo": map[string]any{"hasNextPage": false, "hasPreviousPage": false, "startCursor": "", "endCursor": ""},
	}, selection)
}

func resolveVariables(arguments map[string]any, variables map[string]any) map[string]any {
	result := make(map[string]any, len(arguments))
	for key, value := range arguments {
		if variable, ok := value.(gqlVariable); ok {
			result[key] = variables[variable.name]
		} else {
			result[key] = value
		}
	}
	return result
}

func integerArgument(value any) (int64, bool) {
	switch typed := value.(type) {
	case int64:
		return typed, typed > 0
	case float64:
		return int64(typed), typed > 0 && typed == float64(int64(typed))
	case string:
		parsed, err := strconv.ParseInt(typed, 10, 64)
		return parsed, err == nil && parsed > 0
	default:
		return 0, false
	}
}

func graphqlLimit(args map[string]any) int {
	limit := defaultGraphQLPageSize
	if value, ok := integerArgument(args["first"]); ok {
		limit = int(value)
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxGraphQLPageSize {
		limit = maxGraphQLPageSize
	}
	return limit
}

func EncodeGraphQLCursor(createdAt time.Time, id string) string {
	payload := createdAt.UTC().Format(time.RFC3339Nano) + "\x00" + id
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func decodeGraphQLCursor(value string) (time.Time, string, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return time.Time{}, "", false
	}
	parts := strings.SplitN(string(decoded), "\x00", 2)
	if len(parts) != 2 {
		return time.Time{}, "", false
	}
	created, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", false
	}
	return created, parts[1], parts[1] != ""
}

func issueCursor(value any) *issues.Cursor {
	encoded, ok := value.(string)
	if !ok {
		return nil
	}
	created, id, ok := decodeGraphQLCursor(encoded)
	if !ok {
		return nil
	}
	return &issues.Cursor{CreatedAt: created, ID: id}
}

func pullCursor(value any) *pullrequest.Cursor {
	encoded, ok := value.(string)
	if !ok {
		return nil
	}
	created, id, ok := decodeGraphQLCursor(encoded)
	if !ok {
		return nil
	}
	return &pullrequest.Cursor{CreatedAt: created, ID: id}
}

// Package expr implements the small, side-effect-free expression language used
// by Actions workflows.  The evaluator deliberately receives all data through
// Context.  The only operation that can touch the host is hashFiles, which is
// confined to the checked-out workspace and has explicit bounds.
package expr

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

var (
	ErrParse          = errors.New("invalid Actions expression")
	ErrHashFilesLimit = errors.New("hashFiles limits exceeded")
	ErrWorkspace      = errors.New("hashFiles workspace is not available")
)

// HashLimits bounds the amount of repository content hashFiles can inspect.
type HashLimits struct {
	MaxFiles int
	MaxBytes int64
}

func defaultHashLimits() HashLimits { return HashLimits{MaxFiles: 1000, MaxBytes: 10 << 20} }

// Context is the data made visible to one expression.  Secrets must contain
// only values explicitly passed to the job.  A nil or missing property follows
// GitHub's empty-value semantics.
type Context struct {
	GitHub  any
	Github  any // accepted as a convenience for callers using the API spelling
	Env     any
	Vars    any
	Secrets any
	// AllowedSecrets restricts reads when a caller has a larger secret map at
	// hand. An absent entry is deliberately indistinguishable from an undefined
	// property. Secret injection code should set this allowlist per job.
	AllowedSecrets  map[string]bool
	SecretAllowlist map[string]bool
	Inputs          any
	Needs           any
	Job             any
	Steps           any
	Runner          any
	Matrix          any
	Strategy        any

	// Values can carry additional root contexts for forward-compatible callers.
	Values map[string]any

	Workspace string
	Hash      HashLimits
	// Status is normally success, failure, cancelled, or a blank value.  The
	// boolean fields are useful when a runner has not materialized a status map.
	Status    string
	Failed    bool
	Cancelled bool
}

// ContextFromMap adapts a root-context map to Context.  It is useful for tests
// and for callers that decode a workflow payload from JSON.
func ContextFromMap(values map[string]any) Context {
	return Context{
		GitHub: values["github"], Github: values["Github"], Env: values["env"], Vars: values["vars"],
		Secrets: values["secrets"], Inputs: values["inputs"], Needs: values["needs"], Job: values["job"],
		Steps: values["steps"], Runner: values["runner"], Matrix: values["matrix"], Strategy: values["strategy"], Values: values,
	}
}

// Evaluator parses and evaluates expressions against one immutable context.
type Evaluator struct{ context Context }

func New(c any) *Evaluator          { return &Evaluator{context: normalizeContext(c)} }
func NewEvaluator(c any) *Evaluator { return New(c) }

func normalizeContext(value any) Context {
	switch c := value.(type) {
	case Context:
		return c
	case *Context:
		if c != nil {
			return *c
		}
	case map[string]any:
		return ContextFromMap(c)
	}
	return Context{}
}

// Evaluate parses and evaluates one expression.  Both a raw expression and
// GitHub's `${{ ... }}` wrapper are accepted.
func Evaluate(source string, context any) (any, error) {
	return New(context).Eval(source)
}

// Eval evaluates source after parsing it.  Parse failures are returned as
// errors and never become evaluator panics.
func (e *Evaluator) Eval(source string) (any, error) {
	parsed, err := Parse(source)
	if err != nil {
		return nil, err
	}
	return parsed.root.eval(e)
}

// Expression is a parsed expression that can be evaluated repeatedly.
type Expression struct{ root node }

func Parse(source string) (*Expression, error) {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "${{") {
		if !strings.HasSuffix(source, "}}") {
			return nil, parseError("unterminated expression wrapper")
		}
		source = strings.TrimSpace(source[3 : len(source)-2])
	}
	lexer := newLexer(source)
	p := parser{lexer: lexer}
	root, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if token := p.peek(); token.kind != tokenEOF {
		return nil, parseError("unexpected %q", token.text)
	}
	if token := p.peek(); token.text != "" {
		return nil, fmt.Errorf("%w: %s", ErrParse, token.text)
	}
	return &Expression{root: root}, nil
}

func (e *Expression) Eval(context any) (any, error) {
	if e == nil || e.root == nil {
		return nil, parseError("empty expression")
	}
	return e.root.eval(New(context))
}

type tokenKind uint8

const (
	tokenEOF tokenKind = iota
	tokenIdentifier
	tokenNumber
	tokenString
	tokenOperator
	tokenLParen
	tokenRParen
	tokenLBracket
	tokenRBracket
	tokenDot
	tokenComma
)

type token struct {
	kind tokenKind
	text string
}

type lexer struct {
	input string
	pos   int
}

func newLexer(input string) *lexer { return &lexer{input: input} }

func (l *lexer) next() (token, error) {
	for l.pos < len(l.input) && unicode.IsSpace(rune(l.input[l.pos])) {
		l.pos++
	}
	if l.pos >= len(l.input) {
		return token{kind: tokenEOF}, nil
	}
	start := l.pos
	c := l.input[l.pos]
	switch c {
	case '(':
		l.pos++
		return token{kind: tokenLParen, text: "("}, nil
	case ')':
		l.pos++
		return token{kind: tokenRParen, text: ")"}, nil
	case '[':
		l.pos++
		return token{kind: tokenLBracket, text: "["}, nil
	case ']':
		l.pos++
		return token{kind: tokenRBracket, text: "]"}, nil
	case '.':
		l.pos++
		return token{kind: tokenDot, text: "."}, nil
	case ',':
		l.pos++
		return token{kind: tokenComma, text: ","}, nil
	case '\'', '"':
		quote := c
		l.pos++
		var b strings.Builder
		for l.pos < len(l.input) {
			c = l.input[l.pos]
			l.pos++
			if c == quote {
				if quote == '\'' && l.pos < len(l.input) && l.input[l.pos] == '\'' {
					b.WriteByte(quote)
					l.pos++
					continue
				}
				if quote == '"' {
					quoted, err := strconv.Unquote(string(quote) + b.String() + string(quote))
					if err != nil {
						return token{}, parseError("invalid string literal")
					}
					return token{kind: tokenString, text: quoted}, nil
				}
				return token{kind: tokenString, text: b.String()}, nil
			}
			if quote == '"' && c == '\\' && l.pos < len(l.input) {
				b.WriteByte(c)
				b.WriteByte(l.input[l.pos])
				l.pos++
				continue
			}
			b.WriteByte(c)
		}
		return token{}, parseError("unterminated string literal")
	}
	if strings.ContainsRune("!<>=&|", rune(c)) {
		l.pos++
		if l.pos < len(l.input) {
			pair := l.input[start : l.pos+1]
			if pair == "==" || pair == "!=" || pair == "<=" || pair == ">=" || pair == "&&" || pair == "||" {
				l.pos++
				return token{kind: tokenOperator, text: pair}, nil
			}
		}
		if c == '!' || c == '<' || c == '>' {
			return token{kind: tokenOperator, text: string(c)}, nil
		}
		return token{}, parseError("unsupported operator")
	}
	if c == '-' || c >= '0' && c <= '9' {
		l.pos++
		for l.pos < len(l.input) && (l.input[l.pos] == '.' || l.input[l.pos] >= '0' && l.input[l.pos] <= '9') {
			l.pos++
		}
		return token{kind: tokenNumber, text: l.input[start:l.pos]}, nil
	}
	if isIdentifierStart(c) {
		l.pos++
		for l.pos < len(l.input) && isIdentifierPart(l.input[l.pos]) {
			l.pos++
		}
		return token{kind: tokenIdentifier, text: l.input[start:l.pos]}, nil
	}
	return token{}, parseError("unexpected character %q", c)
}

func isIdentifierStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isIdentifierPart(c byte) bool {
	return isIdentifierStart(c) || c >= '0' && c <= '9' || c == '-'
}

type parser struct {
	lexer *lexer
	look  *token
}

func (p *parser) peek() token {
	if p.look == nil {
		t, err := p.lexer.next()
		if err != nil {
			p.look = &token{kind: tokenEOF, text: err.Error()}
		} else {
			p.look = &t
		}
	}
	return *p.look
}

func (p *parser) take() token {
	t := p.peek()
	p.look = nil
	return t
}

func (p *parser) expect(kind tokenKind, text string) (token, error) {
	t := p.take()
	if t.kind != kind || text != "" && t.text != text {
		return token{}, parseError("expected %q", text)
	}
	return t, nil
}

func (p *parser) parseExpression() (node, error) { return p.parseOr() }

func (p *parser) parseOr() (node, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokenOperator && p.peek().text == "||" {
		p.take()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: "||", left: left, right: right}
	}
	return left, nil
}

func (p *parser) parseAnd() (node, error) {
	left, err := p.parseCompare()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokenOperator && p.peek().text == "&&" {
		p.take()
		right, err := p.parseCompare()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: "&&", left: left, right: right}
	}
	return left, nil
}

func (p *parser) parseCompare() (node, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokenOperator && strings.Contains("== != < <= > >=", p.peek().text) {
		op := p.take().text
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = binaryNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *parser) parseUnary() (node, error) {
	if p.peek().kind == tokenOperator && p.peek().text == "!" {
		p.take()
		value, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return unaryNode{op: "!", value: value}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (node, error) {
	t := p.take()
	var result node
	switch t.kind {
	case tokenLParen:
		var err error
		result, err = p.parseExpression()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokenRParen, ")"); err != nil {
			return nil, err
		}
	case tokenString:
		result = literalNode{value: t.text}
	case tokenNumber:
		number, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, parseError("invalid number")
		}
		result = literalNode{value: number}
	case tokenIdentifier:
		switch strings.ToLower(t.text) {
		case "true":
			result = literalNode{value: true}
		case "false":
			result = literalNode{value: false}
		case "null":
			result = literalNode{value: nil}
		default:
			if p.peek().kind == tokenLParen {
				p.take()
				var args []node
				if p.peek().kind != tokenRParen {
					for {
						arg, err := p.parseExpression()
						if err != nil {
							return nil, err
						}
						args = append(args, arg)
						if p.peek().kind != tokenComma {
							break
						}
						p.take()
						if p.peek().kind == tokenRParen {
							return nil, parseError("trailing comma")
						}
					}
				}
				if _, err := p.expect(tokenRParen, ")"); err != nil {
					return nil, err
				}
				result = callNode{name: t.text, args: args}
			} else {
				result = rootNode{name: t.text}
			}
		}
	default:
		return nil, parseError("expected a value")
	}
	for {
		switch p.peek().kind {
		case tokenDot:
			p.take()
			property := p.take()
			if property.kind != tokenIdentifier {
				return nil, parseError("expected a property name")
			}
			result = propertyNode{base: result, property: property.text}
		case tokenLBracket:
			p.take()
			index, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(tokenRBracket, "]"); err != nil {
				return nil, err
			}
			result = indexNode{base: result, index: index}
		default:
			return result, nil
		}
	}
}

func parseError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrParse, fmt.Sprintf(format, args...))
}

type node interface{ eval(*Evaluator) (any, error) }
type literalNode struct{ value any }

func (n literalNode) eval(*Evaluator) (any, error) { return n.value, nil }

type rootNode struct{ name string }

func (n rootNode) eval(e *Evaluator) (any, error) { return e.lookup(n.name), nil }

type propertyNode struct {
	base     node
	property string
}

func (n propertyNode) eval(e *Evaluator) (any, error) {
	base, err := n.base.eval(e)
	if err != nil {
		return nil, err
	}
	return lookup(base, n.property), nil
}

type indexNode struct{ base, index node }

func (n indexNode) eval(e *Evaluator) (any, error) {
	base, err := n.base.eval(e)
	if err != nil {
		return nil, err
	}
	index, err := n.index.eval(e)
	if err != nil {
		return nil, err
	}
	return lookup(base, fmt.Sprint(index)), nil
}

type unaryNode struct {
	op    string
	value node
}

func (n unaryNode) eval(e *Evaluator) (any, error) {
	value, err := n.value.eval(e)
	if err != nil {
		return nil, err
	}
	return !truthy(value), nil
}

type binaryNode struct {
	op          string
	left, right node
}

func (n binaryNode) eval(e *Evaluator) (any, error) {
	left, err := n.left.eval(e)
	if err != nil {
		return nil, err
	}
	if n.op == "&&" && !truthy(left) {
		return left, nil
	}
	if n.op == "||" && truthy(left) {
		return left, nil
	}
	right, err := n.right.eval(e)
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "&&":
		return right, nil
	case "||":
		return right, nil
	case "==":
		return equal(left, right), nil
	case "!=":
		return !equal(left, right), nil
	case "<", "<=", ">", ">=":
		return compare(left, right, n.op), nil
	default:
		return nil, parseError("unsupported operator %q", n.op)
	}
}

type callNode struct {
	name string
	args []node
}

func (n callNode) eval(e *Evaluator) (any, error) {
	values := make([]any, len(n.args))
	for i, arg := range n.args {
		value, err := arg.eval(e)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	return e.call(n.name, values)
}

func (e *Evaluator) lookup(name string) any {
	lower := strings.ToLower(name)
	var value any
	switch lower {
	case "github":
		value = e.context.GitHub
		if value == nil {
			value = e.context.Github
		}
	case "env":
		value = e.context.Env
	case "vars":
		value = e.context.Vars
	case "secrets":
		value = e.context.Secrets
		allowed := e.context.AllowedSecrets
		if len(allowed) == 0 {
			allowed = e.context.SecretAllowlist
		}
		if len(allowed) > 0 {
			return secretScope{value: value, allowed: allowed}
		}
	case "inputs":
		value = e.context.Inputs
	case "needs":
		value = e.context.Needs
	case "job":
		value = e.context.Job
	case "steps":
		value = e.context.Steps
	case "runner":
		value = e.context.Runner
	case "matrix":
		value = e.context.Matrix
	case "strategy":
		value = e.context.Strategy
	default:
		value = e.context.Values[name]
		if value == nil {
			value = e.context.Values[lower]
		}
	}
	if value == nil {
		return ""
	}
	return value
}

func lookup(value any, property string) any {
	if value == nil {
		return ""
	}
	switch object := value.(type) {
	case secretScope:
		allowed := object.allowed[property] || object.allowed[strings.ToLower(property)]
		if !allowed {
			for name, enabled := range object.allowed {
				if enabled && strings.EqualFold(name, property) {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return ""
		}
		return lookup(object.value, property)
	case map[string]any:
		if found, ok := object[property]; ok {
			return found
		}
		if found, ok := object[strings.ToLower(property)]; ok {
			return found
		}
		return ""
	case map[string]string:
		if found, ok := object[property]; ok {
			return found
		}
		if found, ok := object[strings.ToLower(property)]; ok {
			return found
		}
		return ""
	case []any:
		if index, err := strconv.Atoi(property); err == nil && index >= 0 && index < len(object) {
			return object[index]
		}
		return ""
	case []string:
		if index, err := strconv.Atoi(property); err == nil && index >= 0 && index < len(object) {
			return object[index]
		}
		return ""
	}
	return reflectLookup(value, property)
}

type secretScope struct {
	value   any
	allowed map[string]bool
}

// reflectLookup intentionally only reads exported struct fields.  It makes
// Context useful with small typed values without opening any side-effectful
// reflection operation.
func reflectLookup(value any, property string) any {
	rv := reflectValue(value)
	if !rv.IsValid() {
		return ""
	}
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return ""
		}
		rv = rv.Elem()
	}
	if rv.Kind() == reflectMap && rv.Type().Key().Kind() == reflectString {
		key := reflectNew(rv.Type().Key(), property)
		found := rv.MapIndex(key)
		if found.IsValid() {
			return found.Interface()
		}
	}
	if rv.Kind() == reflectStruct {
		field := rv.FieldByName(property)
		if field.IsValid() && field.CanInterface() {
			return field.Interface()
		}
	}
	return ""
}

// These tiny wrappers keep the main evaluator independent of unsafe and avoid
// exposing reflection details in its public API.
var (
	reflectValue = func(value any) reflect.Value { return reflect.ValueOf(value) }
	reflectNew   = func(typ reflect.Type, value string) reflect.Value {
		v := reflect.New(typ).Elem()
		v.SetString(value)
		return v
	}
)

const (
	reflectMap    = reflect.Map
	reflectStruct = reflect.Struct
	reflectString = reflect.String
)

func (e *Evaluator) call(name string, args []any) (any, error) {
	switch strings.ToLower(name) {
	case "contains":
		if len(args) != 2 {
			return nil, parseError("contains expects two arguments")
		}
		return contains(args[0], args[1]), nil
	case "startswith", "endswith":
		if len(args) != 2 {
			return nil, parseError("%s expects two arguments", name)
		}
		left, right := strings.ToLower(fmt.Sprint(args[0])), strings.ToLower(fmt.Sprint(args[1]))
		if strings.EqualFold(name, "startswith") {
			return strings.HasPrefix(left, right), nil
		}
		return strings.HasSuffix(left, right), nil
	case "format":
		if len(args) == 0 {
			return nil, parseError("format expects a template")
		}
		result := fmt.Sprint(args[0])
		for i, value := range args[1:] {
			result = strings.ReplaceAll(result, "{"+strconv.Itoa(i)+"}", fmt.Sprint(value))
		}
		return strings.ReplaceAll(strings.ReplaceAll(result, "{{", "{"), "}}", "}"), nil
	case "join":
		if len(args) < 1 || len(args) > 2 {
			return nil, parseError("join expects one or two arguments")
		}
		separator := ","
		if len(args) == 2 {
			separator = fmt.Sprint(args[1])
		}
		return join(args[0], separator), nil
	case "tojson":
		if len(args) != 1 {
			return nil, parseError("toJSON expects one argument")
		}
		encoded, err := json.Marshal(args[0])
		return string(encoded), err
	case "fromjson":
		if len(args) != 1 {
			return nil, parseError("fromJSON expects one argument")
		}
		var decoded any
		if err := json.Unmarshal([]byte(fmt.Sprint(args[0])), &decoded); err != nil {
			return nil, fmt.Errorf("fromJSON: %w", err)
		}
		return decoded, nil
	case "hashfiles":
		return e.hashFiles(args)
	case "success":
		return !e.context.Failed && !e.context.Cancelled && (e.context.Status == "" || strings.EqualFold(e.context.Status, "success")), nil
	case "failure":
		return e.context.Failed || strings.EqualFold(e.context.Status, "failure") || strings.EqualFold(e.context.Status, "failed"), nil
	case "cancelled", "canceled":
		return e.context.Cancelled || strings.EqualFold(e.context.Status, "cancelled") || strings.EqualFold(e.context.Status, "canceled"), nil
	case "always":
		return true, nil
	default:
		return nil, parseError("unknown function %q", name)
	}
}

func contains(container, search any) bool {
	switch value := container.(type) {
	case string:
		return strings.Contains(strings.ToLower(value), strings.ToLower(fmt.Sprint(search)))
	case []any:
		for _, item := range value {
			if equal(item, search) {
				return true
			}
		}
	case []string:
		for _, item := range value {
			if strings.EqualFold(item, fmt.Sprint(search)) {
				return true
			}
		}
	default:
		rv := reflect.ValueOf(container)
		if rv.IsValid() && (rv.Kind() == reflect.Array || rv.Kind() == reflect.Slice) {
			for i := 0; i < rv.Len(); i++ {
				if rv.Index(i).CanInterface() && equal(rv.Index(i).Interface(), search) {
					return true
				}
			}
		}
	}
	return false
}

func join(value any, separator string) string {
	var parts []string
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || (rv.Kind() != reflect.Array && rv.Kind() != reflect.Slice) {
		return expressionString(value)
	}
	for i := 0; i < rv.Len(); i++ {
		item := rv.Index(i)
		if item.CanInterface() {
			parts = append(parts, expressionString(item.Interface()))
		}
	}
	return strings.Join(parts, separator)
}

func expressionString(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func truthy(value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0 && !math.IsNaN(v)
	case float32:
		return v != 0 && !math.IsNaN(float64(v))
	case int, int8, int16, int32, int64:
		return reflectInt(v) != 0
	case uint, uint8, uint16, uint32, uint64:
		return reflectUint(v) != 0
	default:
		rv := reflect.ValueOf(value)
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return rv.Int() != 0
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return rv.Uint() != 0
		case reflect.Float32, reflect.Float64:
			return rv.Float() != 0 && !math.IsNaN(rv.Float())
		default:
			return true
		}
	}
}

func equal(left, right any) bool {
	if lf, lok := coercibleNumber(left); lok {
		if rf, rok := coercibleNumber(right); rok {
			return lf == rf
		}
	}
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if lb, lok := left.(bool); lok {
		rb, rok := right.(bool)
		return rok && lb == rb
	}
	if ls, ok := left.(string); ok {
		if rs, ok := right.(string); ok {
			return strings.EqualFold(ls, rs)
		}
	}
	return false
}

func compare(left, right any, op string) bool {
	lf, lok := coercibleNumber(left)
	rf, rok := coercibleNumber(right)
	if !lok || !rok || math.IsNaN(lf) || math.IsNaN(rf) {
		return false
	}
	switch op {
	case "<":
		return lf < rf
	case "<=":
		return lf <= rf
	case ">":
		return lf > rf
	case ">=":
		return lf >= rf
	}
	return false
}

func number(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return parsed, err == nil
	default:
		rv := reflect.ValueOf(value)
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return float64(rv.Int()), true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return float64(rv.Uint()), true
		case reflect.Float32, reflect.Float64:
			return rv.Float(), true
		default:
			return 0, false
		}
	}
}

// coercibleNumber follows the loose numeric coercion used by GitHub's
// expression language.  null, false, and an empty string become zero.  A
// non-numeric string and arrays/objects are NaN and therefore do not compare.
func coercibleNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case nil:
		return 0, true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		if strings.TrimSpace(v) == "" {
			return 0, true
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return parsed, err == nil
	default:
		return number(value)
	}
}

func reflectInt(value any) int64   { return reflect.ValueOf(value).Int() }
func reflectUint(value any) uint64 { return reflect.ValueOf(value).Uint() }

func (e *Evaluator) hashFiles(args []any) (string, error) {
	if e.context.Workspace == "" {
		return "", ErrWorkspace
	}
	limits := e.context.Hash
	if limits.MaxFiles <= 0 || limits.MaxBytes <= 0 {
		limits = defaultHashLimits()
	}
	root, err := filepath.Abs(e.context.Workspace)
	if err != nil {
		return "", ErrWorkspace
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", ErrWorkspace
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return "", ErrWorkspace
	}
	defer workspace.Close()
	patterns := make([]string, 0, len(args))
	for _, arg := range args {
		pattern := filepath.ToSlash(strings.TrimSpace(fmt.Sprint(arg)))
		if pattern == "" {
			continue
		}
		if strings.HasPrefix(pattern, "/") || filepath.IsAbs(pattern) || pattern == ".." || strings.HasPrefix(pattern, "../") {
			return "", ErrWorkspace
		}
		for _, segment := range strings.Split(pattern, "/") {
			if segment == ".." {
				return "", ErrWorkspace
			}
		}
		patterns = append(patterns, pattern)
	}
	if len(patterns) == 0 {
		return "", nil
	}
	entries := make([]string, 0)
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !within(root, real) {
			return nil
		}
		matched := false
		for _, pattern := range patterns {
			negated := strings.HasPrefix(pattern, "!")
			if negated {
				pattern = strings.TrimPrefix(pattern, "!")
			}
			ok, err := globMatch(pattern, rel)
			if err != nil {
				return err
			}
			if ok {
				matched = !negated
			}
		}
		if matched {
			info, err := workspace.Stat(filepath.FromSlash(rel))
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			entries = append(entries, rel)
			if len(entries) > limits.MaxFiles {
				return ErrHashFilesLimit
			}
		}
		return nil
	}); err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	sort.Strings(entries)
	hash := sha256.New()
	var bytesRead int64
	for _, rel := range entries {
		file, err := workspace.Open(filepath.FromSlash(rel))
		if err != nil {
			return "", ErrWorkspace
		}
		remaining := limits.MaxBytes - bytesRead
		if remaining < 0 {
			_ = file.Close()
			return "", ErrHashFilesLimit
		}
		fileHash := sha256.New()
		written, err := io.CopyN(fileHash, file, remaining+1)
		_ = file.Close()
		bytesRead += written
		if err != nil && !errors.Is(err, io.EOF) {
			return "", ErrWorkspace
		}
		if bytesRead > limits.MaxBytes {
			return "", ErrHashFilesLimit
		}
		if _, err := fmt.Fprintf(hash, "%x", fileHash.Sum(nil)); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func globMatch(pattern, value string) (bool, error) {
	pattern = strings.TrimPrefix(pattern, "./")
	var expression strings.Builder
	expression.WriteString("^")
	for index := 0; index < len(pattern); index++ {
		switch pattern[index] {
		case '*':
			if index+1 < len(pattern) && pattern[index+1] == '*' {
				index++
				if index+1 < len(pattern) && pattern[index+1] == '/' {
					index++
					expression.WriteString(`(?:.*/)?`)
				} else {
					expression.WriteString(`.*`)
				}
			} else {
				expression.WriteString(`[^/]*`)
			}
		case '?':
			expression.WriteString(`[^/]`)
		default:
			expression.WriteString(regexp.QuoteMeta(string(pattern[index])))
		}
	}
	expression.WriteString("$")
	compiled, err := regexp.Compile(expression.String())
	if err != nil {
		return false, err
	}
	return compiled.MatchString(value), nil
}

// Masker rewrites secret material before logs are persisted or streamed.
type Masker struct {
	mu     sync.RWMutex
	values []string
}

func NewMasker(values ...string) *Masker {
	m := &Masker{}
	for _, value := range values {
		m.Register(value)
	}
	return m
}

func (m *Masker) RegisterSecret(_ string, value string) { m.Register(value) }
func (m *Masker) Add(value string)                      { m.Register(value) }

func (m *Masker) Register(value string) {
	if m == nil || value == "" {
		return
	}
	forms := []string{value}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		forms = append(forms, encoding.EncodeToString([]byte(value)))
	}
	if escaped, err := json.Marshal(value); err == nil {
		forms = append(forms, string(escaped), strings.Trim(string(escaped), `"`))
	}
	forms = append(forms, strconv.Quote(value))
	if strings.Contains(value, "\n") {
		forms = append(forms, strings.Split(value, "\n")...)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]struct{}, len(m.values))
	for _, existing := range m.values {
		seen[existing] = struct{}{}
	}
	for _, form := range forms {
		if form != "" {
			if _, ok := seen[form]; !ok {
				m.values = append(m.values, form)
				seen[form] = struct{}{}
			}
		}
	}
	sort.Slice(m.values, func(i, j int) bool { return len(m.values[i]) > len(m.values[j]) })
}

func (m *Masker) Mask(output string) string {
	if m == nil || output == "" {
		return output
	}
	m.mu.RLock()
	values := append([]string(nil), m.values...)
	m.mu.RUnlock()
	for _, value := range values {
		output = strings.ReplaceAll(output, value, "***")
	}
	return output
}

func (m *Masker) Rewrite(output string) string { return m.Mask(output) }

// Mask is a convenience for one-shot redaction.
func Mask(output string, secrets ...string) string { return NewMasker(secrets...).Mask(output) }

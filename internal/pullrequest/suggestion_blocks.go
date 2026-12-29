package pullrequest

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// SuggestionBlock is a fenced replacement in a review comment. Its byte
// offsets span the opening fence through the closing line, excluding that
// line's newline. Replacement contains LF-terminated lines. An empty
// replacement deletes the anchored lines.
type SuggestionBlock struct {
	StartOffset int
	EndOffset   int
	Replacement string
}

var suggestionParseKey = parser.NewContextKey()

var reviewSuggestionParser = newReviewSuggestionParser()

func newReviewSuggestionParser() parser.Parser {
	p := goldmark.DefaultParser()
	// Wrap the default fenced code block parser (priority 700).
	p.AddOptions(parser.WithBlockParsers(util.Prioritized(suggestionFenceParser{parser.NewFencedCodeBlockParser()}, 699)))
	return p
}

// ParseSuggestions returns explicitly closed Markdown code blocks whose info
// string is exactly "suggestion", in body order.
func ParseSuggestions(body string) []SuggestionBlock {
	if !strings.Contains(body, "suggestion") {
		return nil
	}
	state := &suggestionParseState{}
	pc := parser.NewContext()
	pc.Set(suggestionParseKey, state)
	reviewSuggestionParser.Parse(text.NewReader([]byte(body)), parser.WithContext(pc))
	return state.blocks
}

type suggestionParseState struct {
	blocks      []SuggestionBlock
	startOffset int
}

// Goldmark accepts a fence closed by EOF or the end of a container. Continue
// reports Close only when an explicit matching closing fence is found.
type suggestionFenceParser struct{ parser.BlockParser }

func (p suggestionFenceParser) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	_, segment := reader.PeekLine()
	node, status := p.BlockParser.Open(parent, reader, pc)
	if node != nil {
		state := pc.Get(suggestionParseKey).(*suggestionParseState)
		state.startOffset = segment.Start - segment.Padding + pc.BlockOffset()
	}
	return node, status
}

func (p suggestionFenceParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	line, segment := reader.PeekLine()
	status := p.BlockParser.Continue(node, reader, pc)
	if status != parser.Close {
		return status
	}
	block := node.(*ast.FencedCodeBlock)
	source := reader.Source()
	if block.Info != nil && bytes.Equal(block.Info.Value(source), []byte("suggestion")) {
		state := pc.Get(suggestionParseKey).(*suggestionParseState)
		state.blocks = append(state.blocks, SuggestionBlock{
			StartOffset: state.startOffset,
			EndOffset:   segment.Stop - (len(line) - len(bytes.TrimRight(line, "\r\n"))),
			Replacement: strings.ReplaceAll(string(block.Lines().Value(source)), "\r\n", "\n"),
		})
	}
	return status
}

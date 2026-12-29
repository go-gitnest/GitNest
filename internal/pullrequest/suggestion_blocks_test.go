package pullrequest

import (
	"strings"
	"testing"
)

func TestParseSuggestions(t *testing.T) {
	const single = "```suggestion\n    return value\n```"
	const deletion = "```suggestion\n```"
	const blank = "```suggestion\n\n```"
	const longerFence = "````suggestion\n```go\nvalue\n```\n````"
	const crlf = "~~~ suggestion \r\n    replacement\r\n~~~  "
	for _, test := range []struct {
		name  string
		body  string
		raw   []string
		texts []string
	}{
		{"single", "Keep the indentation:\n\n" + single + "\n\nThanks!", []string{single}, []string{"    return value\n"}},
		{"multiple with byte offsets", "提案\n\n" + longerFence + "\n\nOr delete it:\n" + deletion, []string{longerFence, deletion}, []string{"```go\nvalue\n```\n", ""}},
		{"deletion", deletion, []string{deletion}, []string{""}},
		{"blank line", blank, []string{blank}, []string{"\n"}},
		{"CRLF", "Before\r\n\r\n" + crlf + "\r\nAfter", []string{crlf}, []string{"    replacement\n"}},
		{"quoted fence", "> ```suggestion\n> fixed\n> ```", []string{"```suggestion\n> fixed\n> ```"}, []string{"fixed\n"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			blocks := ParseSuggestions(test.body)
			if len(blocks) != len(test.raw) {
				t.Fatalf("blocks = %+v, want %d", blocks, len(test.raw))
			}
			offset := 0
			for i, block := range blocks {
				start := offset + strings.Index(test.body[offset:], test.raw[i])
				want := SuggestionBlock{StartOffset: start, EndOffset: start + len(test.raw[i]), Replacement: test.texts[i]}
				if block != want {
					t.Errorf("block %d = %+v, want %+v", i, block, want)
				}
				offset = want.EndOffset
			}
		})
	}
}

func TestParseSuggestionsIgnoresMalformedAndOrdinaryCode(t *testing.T) {
	for _, body := range []string{
		"```suggestion\nchange",
		"```suggestion\nchange\n~~~\n",
		"````suggestion\nchange\n```",
		"```suggestion\nchange\n``` trailing text",
		"```suggestion extra\nchange\n```",
		"```Suggestion\nchange\n```",
		"```suggestions\nchange\n```",
		"``suggestion\nchange\n``",
		"````markdown\n```suggestion\nchange\n```\n````",
		"    ```suggestion\n    change\n    ```",
		"` ```suggestion `",
		"<!--\n```suggestion\nchange\n```\n-->",
		"> ```suggestion\n> unfinished\n\n```",
	} {
		if blocks := ParseSuggestions(body); len(blocks) != 0 {
			t.Errorf("ParseSuggestions(%q) = %+v, want no suggestions", body, blocks)
		}
	}
}

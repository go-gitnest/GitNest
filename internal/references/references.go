// Package references finds the issue references in a piece of text and resolves them for one reader.
//
// # What a reference is
//
// `urls-and-identifiers.md` §7 fixes the two forms and — more importantly — what each one may render as:
//
//	| Display | `#123` in rendered Markdown resolves within the current repository only;
//	  `owner/repo#123` requires read access to the target at render time and renders as plain text
//	  when access is absent |
//
// So `#123` means "an issue in this repository" and `owner/repo#123` means "an issue somewhere else",
// and the second form's visibility is decided **per reader, at render time**.
//
// # Why that rule makes resolution a per-reader operation
//
// The sentence "renders as plain text when access is absent" is the whole reason this package is not a
// pure function of its input. The same comment must render as a link for a collaborator and as plain
// text for a stranger, so the rendered HTML **cannot be shared between readers that see different
// targets**.
//
// Substitute inserts links into Markdown before sanitization. The renderer
// caches the substituted text, so two readers share HTML only when they see
// the same links.
//
// # What is deliberately not a reference
//
// A reference-looking run of digits inside code is **not** a reference, and getting that wrong is a
// visible defect in two ways: substituting inside a fence produces literal `[#123](/…/123)` text where
// the author wrote `#123`, and — for the closing keywords phase 3 depends on — a keyword quoted in a
// code sample must not act. So the extractor skips fenced blocks, indented code, and inline code spans,
// and `references_test.go` asserts each.
package references

import (
	"strconv"
	"strings"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/markdown"
)

// Reference is one issue reference found in a text.
type Reference struct {
	// Start and End are byte offsets into the source, end-exclusive, so a caller can substitute a span
	// without re-finding it. **They are positions rather than a matched string** because substitution
	// has to preserve everything around the reference byte for byte.
	Start int
	End   int
	// Owner and Repository are the target's `owner/repo`, and are **empty** for a same-repository
	// reference — `#123` — which the resolver interprets against the repository the text lives in.
	Owner      string
	Repository string
	// Number is the target's issue or pull-request number, always at least 1.
	Number int64
	// Closing marks an explicit closing keyword in prose. Recording intent
	// never changes state on its own.
	Closing bool

	// TargetRepositoryID is the repository the target lives in, which the parser could not know: `#12`
	// names a repository only in the context of the text it was written in. It is filled in by the caller
	// that resolves the reference against its repository, and it is what a record is written against.
	TargetRepositoryID string
	// SelfTarget reports that this reference resolves to the very issue it was written on.
	//
	// **It is decided here rather than by a database constraint, and the migration records why**: a `CHECK`
	// cannot join, and the comparison is between the source's own `(repository, number)` and the target
	// pair. GitHub treats a self-reference as ordinary text, so it is refused rather than recorded.
	SelfTarget bool
}

// SameRepository reports whether the reference is the bare `#123` form.
func (r Reference) SameRepository() bool {
	return r.Owner == "" && r.Repository == ""
}

// String renders the reference as it was written.
//
// It is derived from the parsed parts rather than stored, so a `Reference` cannot disagree with itself
// about what it names.
func (r Reference) String() string {
	if r.SameRepository() {
		return "#" + strconv.FormatInt(r.Number, 10)
	}
	return r.Owner + "/" + r.Repository + "#" + strconv.FormatInt(r.Number, 10)
}

// Marker is the text to search for when a caller wants to locate a reference in the source.
//
// It is the same as `String`, and it exists as a separate name because the two are different facts: one
// is how the reference reads, the other is what a search is anchored on.
func (r Reference) Marker() string { return r.String() }

// maxNumberDigits bounds the digits of a number, so a pathological run of digits is rejected rather than
// parsed into an overflow.
//
// A repository's numbers grow by one per issue, so nineteen digits is beyond any instance's lifetime;
// the bound exists to make a hostile input cheap to refuse rather than to express a real limit.
const maxNumberDigits = 19

// Extract returns the references in a text, in the order they appear.
//
// It is a **pure function of the text** — no access decision, no repository — which is what lets the
// result be reused across readers. See the package comment.
func Extract(text string) []Reference {
	refs, _ := parse(text)
	return refs
}

type mention struct {
	start, end int
	name       string
}

func parse(text string) ([]Reference, []mention) {
	if !strings.ContainsAny(text, "#@") {
		return nil, nil
	}
	var refs []Reference
	var mentions []mention
	markdown.WalkProse(text, func(start, end int, quoted bool) {
		line := text[start:end]
		refs = append(refs, scanLine(line, start, quoted)...)
		for i := 0; i < len(line); i++ {
			if line[i] != '@' || i > 0 && (isWordByte(line[i-1]) || strings.ContainsRune("@/\\", rune(line[i-1]))) {
				continue
			}
			j := i + 1
			for j < len(line) && (isWordByte(line[j]) || line[j] == '-') {
				j++
			}
			name := line[i+1 : j]
			if j < len(line) && (line[j] == '/' || line[j] == '@') || identity.ValidateUsername(name) != nil {
				continue
			}
			mentions = append(mentions, mention{start + i, start + j, name})
		}
	})
	return refs, mentions
}

// A closing verb governs only its immediately following reference. A colon
// after the verb is optional. Quoted examples are links, never instructions.
func closingKeyword(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t")
	if len(trimmed) == len(prefix) {
		return false
	}
	trimmed = strings.TrimSuffix(trimmed, ":")
	start := strings.LastIndexAny(trimmed, " \t(,;:") + 1
	switch strings.ToLower(trimmed[start:]) {
	case "close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved":
		return true
	}
	return false
}

func scanLine(line string, base int, quoted bool) []Reference {
	var found []Reference
	// previousEnd is where the last reference found on this line ended, which is what lets `#1#2` be read
	// as two references: the `1` before the second `#` belongs to the first, so it is not a word the
	// second is glued to.
	previousEnd := -1

	var quote byte
	for index := 0; index < len(line); index++ {
		if c := line[index]; c == '"' || c == '\'' {
			if quote == c {
				quote = 0
			} else if quote == 0 && (index == 0 || !isWordByte(line[index-1])) {
				quote = c
			}
		}
		if line[index] != '#' || index > 0 && line[index-1] == '\\' {
			continue
		}
		// A `#` must be followed by at least one digit.
		if !isDigit(line[index+1:]) {
			continue
		}

		// **The character before the `#` is judged after the qualified form is tried, not before.** An
		// earlier version refused any `#` preceded by a word byte, which rejected **every**
		// `owner/repo#123` reference — the byte before the `#` there is the repository name's last
		// letter, so `alice/other#5` looked like `abc#1`. The two cases are told apart by whether a
		// name/repo pair precedes the `#`, so that question is answered first.
		owner, repository, nameStart := readOwnerRepo(line, index)

		if owner == "" && index > 0 && index != previousEnd && isWordByte(line[index-1]) {
			// A bare `#` glued to a word is text rather than a reference: `abc#1`. The `index !=
			// previousEnd` case is a second reference written with no separator, where the preceding byte
			// is the previous reference's last digit rather than a word the `#` belongs to.
			continue
		}

		number, digits := readNumber(line[index+1:])
		if digits == 0 {
			continue
		}
		// **A digit run followed by a word character is not a reference.** `#1abc` names nothing, and
		// reading it as `#1` would link an identifier the author wrote — the same class of mistake as
		// linking inside code.
		//
		// **The check is `isWordByte`, not `isNameByte`, and the difference is a real defect.** A name
		// byte includes `-` and `.`, so rejecting those lost the reference in `see #1-2`: the `#1` was
		// refused because a dash followed it. A dash or a dot ends a number in ordinary prose, while a
		// letter or underscore continues an identifier, so only the latter glues.
		if index+1+digits < len(line) && isWordByte(line[index+1+digits]) {
			continue
		}

		start := base + index
		reference := Reference{Start: start, End: start + 1 + digits, Number: number}
		if owner != "" {
			reference.Owner, reference.Repository = owner, repository
			reference.Start = base + nameStart
		}
		reference.Closing = !quoted && quote == 0 && closingKeyword(line[:reference.Start-base])
		found = append(found, reference)
		previousEnd = index + 1 + digits
	}
	return found
}

// readOwnerRepo reads an `owner/repo` ending at the `#`, if the bytes before it form one.
//
// `hashIndex` is the `#`'s position in the line. The returned `start` is where the owner name begins, so
// the caller can extend the reference's span to cover the whole form.
func readOwnerRepo(line string, hashIndex int) (owner, repository string, start int) {
	end := hashIndex
	if end == 0 {
		return "", "", 0
	}

	// The repository name runs backwards until the `/`.
	slash := -1
	for index := end - 1; index >= 0; index-- {
		if line[index] == '/' {
			slash = index
			break
		}
		if !isNameByte(line[index]) {
			return "", "", 0
		}
	}
	if slash <= 0 {
		return "", "", 0
	}

	// The owner name runs backwards from the `/` until a byte that cannot be one.
	nameStart := slash
	for index := slash - 1; index >= 0; index-- {
		if !isNameByte(line[index]) {
			break
		}
		nameStart = index
	}
	if nameStart == slash {
		// A `/` with nothing before it is a path, not an owner.
		return "", "", 0
	}
	// The character before the owner must not be one that would make this part of a longer word or path,
	// so `/a/b/c#1` is not read as owner `b`, repository `c`.
	if nameStart > 0 && (isNameByte(line[nameStart-1]) || line[nameStart-1] == '/') {
		return "", "", 0
	}

	owner = line[nameStart:slash]
	repository = line[slash+1 : end]
	// Both parts must be plausible names, which is what stops a URL like `https://x/y#1` from being read
	// as a reference to owner `x`, repository `y`.
	if !plausibleName(owner) || !plausibleName(repository) {
		return "", "", 0
	}
	return owner, repository, nameStart
}

// plausibleName reports whether a name could be an account or repository name.
//
// The grammar is deliberately looser than `repository.ValidateName`'s, because this decides what to
// *link*: a name that does not match is a name somebody wrote that will simply not resolve, which the
// resolver reports as absent. The check here exists only to reject obviously-not-a-name sequences like a
// scheme's `//`.
func plausibleName(name string) bool {
	if name == "" || len(name) > 100 {
		return false
	}
	for index := 0; index < len(name); index++ {
		character := name[index]
		switch {
		case character >= 'a' && character <= 'z':
		case character >= 'A' && character <= 'Z':
		case character >= '0' && character <= '9':
		case character == '-' || character == '.' || character == '_':
		default:
			return false
		}
	}
	return true
}

// readNumber reads the run of digits at the start of a string, returning its value and length.
//
// It refuses a run longer than any instance could produce rather than overflowing, and it refuses a
// leading zero beyond a single `0` so that `#007` is read as `7` — which is what a reader means by it,
// and which keeps two spellings of one number from becoming two references.
func readNumber(text string) (int64, int) {
	digits := 0
	for digits < len(text) && text[digits] >= '0' && text[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, 0
	}
	// **A run longer than the bound is refused rather than truncated.** An earlier version stopped
	// counting at the bound, so `#12345678901234567890` was read as `#1234567890123456789` — inventing a
	// reference to a number the author never wrote, which is worse than refusing the input.
	if digits > maxNumberDigits {
		return 0, 0
	}
	value, err := strconv.ParseInt(text[:digits], 10, 64)
	if err != nil || value < 1 {
		// `#0` is not a number any issue has, and neither is a run that overflowed.
		return 0, 0
	}
	return value, digits
}

// isDigit reports whether a string starts with a digit.
func isDigit(text string) bool {
	return len(text) > 0 && text[0] >= '0' && text[0] <= '9'
}

// isWordByte reports whether a byte can be part of a word, which is what a `#` must not be preceded by.
func isWordByte(character byte) bool {
	switch {
	case character >= 'a' && character <= 'z',
		character >= 'A' && character <= 'Z',
		character >= '0' && character <= '9',
		character == '_':
		return true
	}
	return false
}

// isNameByte reports whether a byte can be part of an `owner` or `repo` name.
func isNameByte(character byte) bool {
	switch {
	case character >= 'a' && character <= 'z',
		character >= 'A' && character <= 'Z',
		character >= '0' && character <= '9',
		character == '-' || character == '.' || character == '_':
		return true
	}
	return false
}

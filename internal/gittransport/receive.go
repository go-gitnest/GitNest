package gittransport

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Push limits, from the performance document's table.
const (
	// MaxPushBytes is GIT-PUSH-BYTES: bytes accepted per push across transports.
	MaxPushBytes = 2 << 30 // 2 GiB
	// MaxObjectBytes is GIT-OBJECT-BYTES: the largest single object accepted.
	// Git enforces it through `receive.maxInputSize`.
	MaxObjectBytes = 2 << 30 // 2 GiB
	// MaxRefsPerPush is GIT-REFS: refs changed per push. The ref transaction is
	// all-or-nothing, so refusing a push is enough to leave every ref alone.
	MaxRefsPerPush = 100
	// maxCommandSectionBytes bounds the update-command section this process
	// reads before it hands the stream to Git. A well-formed section is a few
	// hundred bytes per ref; the bound stops a client from making this process
	// buffer without limit before Git sees anything.
	maxCommandSectionBytes = 64 << 10
)

// errCommandSectionInvalid reports an update section this process refused.
var errCommandSectionInvalid = errors.New("the push was refused")

// RefCommand is one ref update a push asks for.
type RefCommand struct {
	OldValue string
	NewValue string
	Ref      string
}

// Deleted reports whether the command removes the ref.
func (c RefCommand) Deleted() bool {
	return IsZeroObjectID(c.NewValue)
}

// IsZeroObjectID reports whether an object identifier is the all-zero value Git
// uses for "absent", in either the SHA-1 or the SHA-256 width.
func IsZeroObjectID(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] != '0' {
			return false
		}
	}
	return len(value) == 40 || len(value) == 64
}

// validObjectID reports whether a value is a well-formed object identifier.
func validObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// ReadCommandSection reads the update-command section of a push.
//
// It returns the commands and the exact bytes it consumed, so the caller can
// replay them to Git: the child must receive the request byte for byte, and
// reading ahead is the only way to validate the commands before the process
// starts. The pack stream that follows is not read here.
func ReadCommandSection(body io.Reader) ([]RefCommand, []byte, error) {
	consumed := make([]byte, 0, 256)
	scratch := make([]byte, 4)

	var commands []RefCommand
	for {
		if len(consumed) > maxCommandSectionBytes {
			return nil, consumed, fmt.Errorf("%w: the update section is larger than %d bytes",
				errCommandSectionInvalid, maxCommandSectionBytes)
		}

		if _, err := io.ReadFull(body, scratch); err != nil {
			return nil, consumed, fmt.Errorf("%w: %v", errCommandSectionInvalid, err)
		}
		length, err := strconv.ParseUint(string(scratch), 16, 32)
		if err != nil {
			return nil, consumed, fmt.Errorf("%w: the update section is malformed", errCommandSectionInvalid)
		}
		consumed = append(consumed, scratch...)

		switch length {
		case 0:
			// A flush packet ends the command section. The pack that follows is
			// not read here: the child consumes it through the bounded reader,
			// which is what keeps the total inside the push bound.
			return commands, consumed, nil
		case 1, 2:
			// A delimiter or response-end packet has no place in a push.
			return nil, consumed, fmt.Errorf("%w: unexpected packet in the update section", errCommandSectionInvalid)
		}
		if length < 4 {
			return nil, consumed, fmt.Errorf("%w: the update section is malformed", errCommandSectionInvalid)
		}

		payloadLength := int(length) - 4
		if len(consumed)+payloadLength > maxCommandSectionBytes {
			return nil, consumed, fmt.Errorf("%w: the update section is larger than %d bytes",
				errCommandSectionInvalid, maxCommandSectionBytes)
		}
		payload := make([]byte, payloadLength)
		if _, err := io.ReadFull(body, payload); err != nil {
			return nil, consumed, fmt.Errorf("%w: %v", errCommandSectionInvalid, err)
		}
		consumed = append(consumed, payload...)

		command, err := parseRefCommand(payload)
		if err != nil {
			return nil, consumed, err
		}
		commands = append(commands, command)
	}
}

// parseRefCommand parses one `<old> <new> <ref>` line.
//
// The first command may carry NUL-separated capabilities after the ref name,
// which are ignored: this process does not use them, and Git reads them from the
// stream it receives.
func parseRefCommand(payload []byte) (RefCommand, error) {
	line := string(payload)
	if index := strings.IndexByte(line, '\x00'); index >= 0 {
		line = line[:index]
	}
	line = strings.TrimRight(line, "\n")

	fields := strings.SplitN(line, " ", 3)
	if len(fields) != 3 {
		return RefCommand{}, fmt.Errorf("%w: an update command is malformed", errCommandSectionInvalid)
	}
	command := RefCommand{OldValue: fields[0], NewValue: fields[1], Ref: fields[2]}
	if !validObjectID(command.OldValue) || !validObjectID(command.NewValue) {
		return RefCommand{}, fmt.Errorf("%w: an update command names a malformed object", errCommandSectionInvalid)
	}
	return command, nil
}

// ValidateRefCommand checks what the client asks to change.
//
// Two rules are enforced here, and both are phase-1 policy stated in
// docs/architecture/urls-and-identifiers.md section 7.4: a ref name must be a
// valid ref, and it must live in a namespace this phase serves. Push options and
// other capabilities are not consulted, because nothing in this phase acts on
// them.
func ValidateRefCommand(command RefCommand) error {
	if err := validateGitRefName(command.Ref); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(command.Ref, "refs/heads/"),
		strings.HasPrefix(command.Ref, "refs/tags/"):
		return nil
	default:
		// The remaining `refs/` namespaces are reserved for the server, and a
		// client that pushes into one would be writing state the server owns.
		return fmt.Errorf("%w: %q is not a namespace this server accepts",
			errCommandSectionInvalid, command.Ref)
	}
}

// validateGitRefName applies the Git ref rules to a full ref name.
//
// It cannot reuse repository.ValidateBranchName, which validates the short name
// of a branch: a full ref name has a different shape and a different set of
// reserved names, so it carries its own check.
func validateGitRefName(ref string) error {
	if ref == "" || len(ref) > 1024 {
		return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
	}
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: an update names a ref outside refs/", errCommandSectionInvalid)
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//") {
		return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") {
		return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
	}
	if strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") {
		return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
	}
	if ref == "@" {
		return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		switch {
		case c < 0x20 || c == 0x7f:
			return fmt.Errorf("%w: an update names a ref with a control character", errCommandSectionInvalid)
		case c == ' ' || c == '~' || c == '^' || c == ':' || c == '?' ||
			c == '*' || c == '[' || c == '\\':
			return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
		}
	}
	for _, component := range strings.Split(ref, "/") {
		if component == "" || strings.HasPrefix(component, ".") {
			return fmt.Errorf("%w: an update names an invalid ref", errCommandSectionInvalid)
		}
	}
	return nil
}

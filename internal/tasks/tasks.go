// Package tasks parses and updates GitHub-style Markdown task lists.
package tasks

import (
	"errors"
	"strings"

	"github.com/go-gitnest/GitNest/internal/markdown"
)

var ErrInvalidTask = errors.New("the task does not exist")

// Progress describes the checkboxes in a body.
type Progress struct{ Total, Completed int }

func (p Progress) Percent() int {
	if p.Total == 0 {
		return 0
	}
	return p.Completed * 100 / p.Total
}

// Parse returns the task count and completed count in source order.
func Parse(body string) Progress {
	var p Progress
	if strings.Contains(body, "[") {
		markdown.WalkTasks(body, func(_ int, checked bool) {
			p.Total++
			if checked {
				p.Completed++
			}
		})
	}
	return p
}

// Toggle changes the zero-based task index and preserves all other source bytes.
func Toggle(body string, index int) (string, Progress, error) {
	offset := -1
	var p Progress
	mark := "x"
	markdown.WalkTasks(body, func(pos int, checked bool) {
		if p.Total == index {
			offset = pos
			if checked {
				mark = " "
			}
			checked = !checked
		}
		if checked {
			p.Completed++
		}
		p.Total++
	})
	if offset < 0 {
		return "", Progress{}, ErrInvalidTask
	}
	return body[:offset] + mark + body[offset+1:], p, nil
}

package expr

import (
	"bytes"
	"io"
)

// MaskedWriter snapshots the registered forms and redacts a byte stream before
// forwarding it. Close flushes the final bytes without closing the destination.
type MaskedWriter struct {
	dst     io.Writer
	forms   [256][][]byte
	pending []byte
}

func (m *Masker) Writer(dst io.Writer) *MaskedWriter {
	w := &MaskedWriter{dst: dst}
	if m != nil {
		m.mu.RLock()
		defer m.mu.RUnlock()
		for _, form := range m.values {
			w.forms[form[0]] = append(w.forms[form[0]], []byte(form))
		}
	}
	return w
}

func (w *MaskedWriter) Write(p []byte) (int, error) {
	w.pending = append(w.pending, p...)
	return len(p), w.flush(false)
}

func (w *MaskedWriter) Close() error { return w.flush(true) }

func (w *MaskedWriter) flush(final bool) error {
	var masked []byte
	start, pos := 0, 0
scan:
	for pos < len(w.pending) {
		rest := w.pending[pos:]
		for _, form := range w.forms[rest[0]] {
			if bytes.HasPrefix(rest, form) {
				masked = append(masked, w.pending[start:pos]...)
				masked = append(masked, "***"...)
				pos += len(form)
				start = pos
				continue scan
			}
			// A match could span two writes. Hold only the undecided suffix.
			if !final && bytes.HasPrefix(form, rest) {
				break scan
			}
		}
		pos++
	}
	if pos > 0 {
		output := w.pending[start:pos]
		if masked != nil {
			output = append(masked, output...)
		}
		if _, err := w.dst.Write(output); err != nil {
			return err
		}
		w.pending = w.pending[:copy(w.pending, w.pending[pos:])]
	}
	return nil
}

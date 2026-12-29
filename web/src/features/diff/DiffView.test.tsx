import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { createTranslator, type Translate } from '../../messages'
import { DiffViewer } from './DiffView'
import type { DiffFile } from './model'

/** The messages a shell would send for the diff area. */
const messages: Record<string, string> = {
  'app.diff.view_mode': 'Diff view',
  'app.diff.view_unified': 'Unified',
  'app.diff.view_split': 'Split',
  'app.diff.viewed_progress': '%s of %s files viewed',
  'app.diff.keyboard_hint': 'Press j and k to move between files.',
  'app.diff.truncated_result': 'This diff was truncated; not every change is shown.',
  'app.diff.files': 'Changed files',
  'app.diff.no_files': 'No files changed.',
  'app.diff.viewed': 'Viewed',
  'app.diff.expand_file': 'Expand %s',
  'app.diff.collapse_file': 'Collapse %s',
  'app.diff.status.A': 'Added',
  'app.diff.status.M': 'Modified',
  'app.diff.rename_similarity': '%s% similar',
  'app.diff.mode_change': 'Mode %s to %s',
  'app.diff.summary.binary': 'Binary file not shown.',
  'app.diff.summary.submodule': 'Submodule change not shown.',
  'app.diff.summary.symlink': 'Symlink change not shown.',
  'app.diff.summary.truncated': 'This file is too large to show.',
  'app.diff.summary.mode-only': 'Only the file mode changed.',
  'app.diff.summary.empty': 'No textual changes.',
  'app.diff.expand_context': 'Show %s hidden lines',
  'app.diff.whitespace_only': 'Whitespace only',
  'app.diff.no_newline': 'No newline at end of file',
}

const t: Translate = createTranslator(messages)

function file(overrides: Partial<DiffFile>): DiffFile {
  return {
    path: 'src/main.go',
    oldPath: 'src/main.go',
    status: 'M',
    changeType: 'M',
    oldMode: '100644',
    newMode: '100644',
    renameScore: 0,
    additions: 0,
    deletions: 0,
    patch: '',
    patchBytes: 0,
    binary: false,
    submodule: false,
    symlink: false,
    modeChanged: false,
    truncated: false,
    truncationReason: '',
    ...overrides,
  }
}

const PATCH = [
  'diff --git a/src/main.go b/src/main.go',
  '--- a/src/main.go',
  '+++ b/src/main.go',
  '@@ -1,5 +1,6 @@ func main',
  ' package main',
  '-  x := 1',
  '+    x := 1',
  '+<script>alert(1)</script>',
  ' ctx1',
  ' ctx2',
  ' ctx3',
  '',
].join('\n')

const files: DiffFile[] = [
  file({ patch: PATCH, additions: 2, deletions: 1 }),
  file({
    path: 'assets/logo.png',
    oldPath: 'assets/logo.png',
    status: 'A',
    changeType: 'A',
    binary: true,
    patch: 'Binary files /dev/null and b/assets/logo.png differ',
  }),
  file({
    path: 'big.txt',
    oldPath: 'big.txt',
    truncated: true,
    truncationReason: 'file_bytes',
  }),
]

describe('DiffViewer', () => {
  it('renders hunks with both line numbers and escapes source text', () => {
    const { container } = render(<DiffViewer t={t} files={files} />)
    const section = screen.getByRole('region', { name: 'src/main.go' })
    expect(within(section).getByText('@@ -1,5 +1,6 @@ func main')).toBeInTheDocument()
    expect(within(section).getByText('package main')).toBeInTheDocument()
    // The added line is text, never markup.
    expect(within(section).getByText('<script>alert(1)</script>')).toBeInTheDocument()
    expect(container.querySelector('script')).toBeNull()
    // The whitespace-only change is labeled once, on the added line.
    expect(within(section).getAllByText('Whitespace only')).toHaveLength(1)
  })

  it('shows labeled summaries for binary and truncated files, not patches', () => {
    render(<DiffViewer t={t} files={files} truncated />)
    expect(screen.getByText('Binary file not shown.')).toBeInTheDocument()
    expect(screen.getByText('This file is too large to show.')).toBeInTheDocument()
    expect(screen.getByText(/This diff was truncated/)).toBeInTheDocument()
    expect(screen.queryByText(/Binary files/)).toBeNull()
  })

  it('switches to split view with the same lines paired', async () => {
    const user = userEvent.setup()
    render(<DiffViewer t={t} files={files} />)
    await user.click(screen.getByRole('button', { name: 'Split' }))
    const section = screen.getByRole('region', { name: 'src/main.go' })
    // A context line occupies both sides of the split.
    expect(within(section).getAllByText('package main')).toHaveLength(2)
    expect(within(section).getByText('<script>alert(1)</script>')).toBeInTheDocument()
    expect(within(section).getAllByText('Whitespace only')).toHaveLength(1)
    expect(screen.getByRole('button', { name: 'Split' })).toHaveAttribute('aria-pressed', 'true')
  })

  it('marks a file viewed, folds it, and reports the change', async () => {
    const user = userEvent.setup()
    const onViewedChange = vi.fn()
    render(<DiffViewer t={t} files={files} onViewedChange={onViewedChange} />)
    const section = screen.getByRole('region', { name: 'src/main.go' })
    await user.click(within(section).getByLabelText('Viewed'))
    expect(onViewedChange).toHaveBeenCalledWith('src/main.go', true)
    expect(within(section).queryByText('package main')).toBeNull()
    expect(screen.getByText('1 of 3 files viewed')).toBeInTheDocument()
  })

  it('expands collapsed context on demand', async () => {
    const user = userEvent.setup()
    render(<DiffViewer t={t} files={[files[0] as DiffFile]} contextLines={1} />)
    expect(screen.queryByText('ctx3')).toBeNull()
    await user.click(screen.getByRole('button', { name: 'Show 2 hidden lines' }))
    expect(screen.getByText('ctx3')).toBeInTheDocument()
  })

  it('moves between files with j and k and from the file tree', async () => {
    const user = userEvent.setup()
    const { container } = render(<DiffViewer t={t} files={files} />)
    const viewer = container.querySelector('.diff-viewer') as HTMLElement
    fireEvent.keyDown(viewer, { key: 'j' })
    expect(document.activeElement?.getAttribute('data-path')).toBe('assets/logo.png')
    fireEvent.keyDown(viewer, { key: 'k' })
    expect(document.activeElement?.getAttribute('data-path')).toBe('src/main.go')
    // The tree reaches every file too, including the truncated one.
    const tree = screen.getByRole('navigation', { name: 'Changed files' })
    await user.click(within(tree).getByRole('button', { name: /big\.txt/ }))
    expect(document.activeElement?.getAttribute('data-path')).toBe('big.txt')
  })

  it('renders an empty state with no files', () => {
    render(<DiffViewer t={t} files={[]} />)
    expect(screen.getByText('No files changed.')).toBeInTheDocument()
  })
})

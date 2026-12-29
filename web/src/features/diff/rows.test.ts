import { describe, expect, it } from 'vitest'
import type { DiffFile } from './model'
import {
  buildFileTree,
  parsePatch,
  prepareSplitRows,
  prepareUnifiedRows,
  summarizeFile,
} from './rows'

/** A file record with inert defaults, overridden per case. */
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

/**
 * Two hunks: a whitespace-only pair, an unequal delete/add run, an HTML-looking
 * added line, a long context run, and a no-newline marker on the last line.
 */
const PATCH = [
  'diff --git a/src/main.go b/src/main.go',
  'index 1111111..2222222 100644',
  '--- a/src/main.go',
  '+++ b/src/main.go',
  '@@ -1,7 +1,9 @@ func main',
  ' package main',
  '-  x := 1',
  '+    x := 1',
  '-removed()',
  '+added()',
  '+extra()',
  '+<script>alert(1)</script>',
  ' ctx1',
  ' ctx2',
  ' ctx3',
  ' ctx4',
  '@@ -20,2 +22,2 @@',
  ' tail',
  '-old tail',
  '+new tail',
  '\\ No newline at end of file',
  '',
].join('\n')

describe('parsePatch', () => {
  it('reads hunks, line numbers on both sides, and the section text', () => {
    const hunks = parsePatch(PATCH)
    expect(hunks).toHaveLength(2)
    expect(hunks[0]).toMatchObject({ oldStart: 1, oldCount: 7, newStart: 1, newCount: 9, section: 'func main' })
    const lines = hunks[0]?.lines ?? []
    expect(lines[0]).toMatchObject({ kind: 'context', text: 'package main', oldLineNumber: 1, newLineNumber: 1 })
    expect(lines[1]).toMatchObject({ kind: 'delete', oldLineNumber: 2, newLineNumber: null })
    expect(lines[2]).toMatchObject({ kind: 'add', oldLineNumber: null, newLineNumber: 2 })
    expect(lines).toHaveLength(11)
  })

  it('flags only the whitespace-only pair, on both sides', () => {
    const lines = parsePatch(PATCH)[0]?.lines ?? []
    expect(lines[1]?.whitespaceOnly).toBe(true)
    expect(lines[2]?.whitespaceOnly).toBe(true)
    // A real change and an unpaired addition are not whitespace-only.
    expect(lines[3]?.whitespaceOnly).toBe(false)
    expect(lines[4]?.whitespaceOnly).toBe(false)
    expect(lines[5]?.whitespaceOnly).toBe(false)
  })

  it('attaches the no-newline marker to the last line of the hunk', () => {
    const lines = parsePatch(PATCH)[1]?.lines ?? []
    expect(lines[lines.length - 1]).toMatchObject({ text: 'new tail', noNewline: true })
  })

  it('returns no hunks for metadata-only and empty patches', () => {
    expect(parsePatch('')).toEqual([])
    expect(parsePatch('Binary files a/logo.png and b/logo.png differ\n')).toEqual([])
  })
})

describe('row preparation', () => {
  it('split and unified show the same hunks and the same line counts', () => {
    const hunks = parsePatch(PATCH)
    const unified = prepareUnifiedRows(hunks)
    const split = prepareSplitRows(hunks)

    expect(unified.filter((row) => row.type === 'hunk')).toHaveLength(2)
    expect(split.filter((row) => row.type === 'hunk')).toHaveLength(2)

    const unifiedLines = unified.flatMap((row) => (row.type === 'line' ? [row.line] : []))
    const left = split.flatMap((row) => (row.type === 'pair' && row.left ? [row.left] : []))
    const right = split.flatMap((row) => (row.type === 'pair' && row.right ? [row.right] : []))
    const count = (lines: readonly { kind: string }[], kind: string) =>
      lines.filter((entry) => entry.kind === kind).length

    expect(count(unifiedLines, 'add')).toBe(count(right, 'add'))
    expect(count(unifiedLines, 'delete')).toBe(count(left, 'delete'))
    expect(count(unifiedLines, 'context')).toBe(count(left, 'context'))
    expect(count(unifiedLines, 'context')).toBe(count(right, 'context'))
    // Every unified line appears on exactly one side, context on both.
    expect(left.length + right.length).toBe(unifiedLines.length + count(unifiedLines, 'context'))
  })

  it('pairs deletions with additions and pads the shorter side', () => {
    const split = prepareSplitRows(parsePatch(PATCH))
    const pairs = split.flatMap((row) => (row.type === 'pair' ? [row] : []))
    // removed()/added(), then extra() and the script line pad against nothing.
    const padded = pairs.filter((row) => row.left === null && row.right?.kind === 'add')
    expect(padded.map((row) => row.right?.text)).toEqual(['extra()', '<script>alert(1)</script>'])
    const whitespacePair = pairs.find((row) => row.left?.text === '  x := 1')
    expect(whitespacePair?.right?.text).toBe('    x := 1')
  })

  it('collapses long context runs and expands them by key, identically in both views', () => {
    const hunks = parsePatch(PATCH)
    const options = { contextLines: 1 }
    const unified = prepareUnifiedRows(hunks, options)
    const collapsed = unified.flatMap((row) => (row.type === 'collapsed' ? [row] : []))
    expect(collapsed).toHaveLength(1)
    expect(collapsed[0]?.count).toBe(3)

    const split = prepareSplitRows(hunks, options)
    expect(split.flatMap((row) => (row.type === 'collapsed' ? [row.count] : []))).toEqual([3])

    const key = collapsed[0]?.key ?? ''
    const expanded = prepareUnifiedRows(hunks, { ...options, expanded: new Set([key]) })
    expect(expanded.some((row) => row.type === 'collapsed')).toBe(false)
    const texts = expanded.flatMap((row) => (row.type === 'line' ? [row.line.text] : []))
    expect(texts).toContain('ctx4')
  })
})

describe('summarizeFile', () => {
  it('labels binary, submodule, and symlink files instead of rendering a patch', () => {
    expect(summarizeFile(file({ binary: true, patch: 'Binary files differ' }), [])).toBe('binary')
    expect(summarizeFile(file({ submodule: true }), [])).toBe('submodule')
    expect(summarizeFile(file({ symlink: true }), [])).toBe('symlink')
  })

  it('labels a file cut by a cap as truncated, and a mode-only change as such', () => {
    expect(
      summarizeFile(file({ truncated: true, truncationReason: 'file_bytes' }), []),
    ).toBe('truncated')
    expect(
      summarizeFile(file({ modeChanged: true, oldMode: '100644', newMode: '100755' }), []),
    ).toBe('mode-only')
    expect(summarizeFile(file({}), [])).toBe('empty')
  })

  it('renders the patch when hunks exist, even if the file is also truncated', () => {
    const hunks = parsePatch(PATCH)
    expect(summarizeFile(file({ patch: PATCH }), hunks)).toBe('patch')
    expect(summarizeFile(file({ patch: PATCH, truncated: true }), hunks)).toBe('patch')
  })
})

describe('buildFileTree', () => {
  it('groups by directory, directories first, names sorted', () => {
    const tree = buildFileTree([
      file({ path: 'README.md' }),
      file({ path: 'src/z.go' }),
      file({ path: 'src/a.go' }),
      file({ path: 'docs/guide.md' }),
    ])
    expect(tree.map((node) => node.name)).toEqual(['docs', 'src', 'README.md'])
    const src = tree.find((node) => node.name === 'src')
    expect(src?.children.map((node) => node.path)).toEqual(['src/a.go', 'src/z.go'])
    expect(src?.children[0]?.file?.path).toBe('src/a.go')
  })
})

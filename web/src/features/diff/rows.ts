// Pure preparation of diff rows from a bounded unified patch (W3.3).
//
// The roadmap asks for controller-side preparation so the client does not
// re-derive alignment. Until the pull-request endpoints exist (W3.19), this
// module is that preparation, kept pure and unit-tested so it can move behind
// the API unchanged: components receive rows and only render them. Both views
// are built from the same parsed hunks and the same context-visibility rule,
// which is what makes "split and unified show the same hunks and line counts"
// a property of the code rather than a hope.

import type { DiffFile } from './model'

export type DiffLineKind = 'context' | 'add' | 'delete'

/** One line of a hunk, with its number on each side (null where absent). */
export interface DiffLine {
  readonly kind: DiffLineKind
  /** The source text without the leading sign; rendered as text, never HTML. */
  readonly text: string
  readonly oldLineNumber: number | null
  readonly newLineNumber: number | null
  /**
   * This line pairs with a line on the other side that differs only in
   * whitespace, so a reviewer can tell reindentation from a real change.
   */
  readonly whitespaceOnly: boolean
  /** The file has no trailing newline after this line. */
  readonly noNewline: boolean
}

/** One `@@` hunk: its header facts and its lines in patch order. */
export interface DiffHunk {
  readonly header: string
  readonly oldStart: number
  readonly oldCount: number
  readonly newStart: number
  readonly newCount: number
  /** The function-context text Git appends after the closing `@@`. */
  readonly section: string
  readonly lines: readonly DiffLine[]
}

const HUNK_HEADER = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@ ?(.*)$/

/**
 * parsePatch reads the hunks out of a unified patch.
 *
 * Everything outside a hunk — `diff --git`, `index`, `---`/`+++`, rename and
 * similarity headers, binary markers — is metadata the file record already
 * carries, so it is skipped rather than rendered. Hunk bodies are consumed by
 * the counts in the header, not by guessing where they end, which keeps a
 * source line that happens to start with `@@` or `diff --git` intact.
 * Combined (merge) diffs are not produced by the W3.2 comparison and parse to
 * no hunks.
 */
export function parsePatch(patch: string): DiffHunk[] {
  const hunks: DiffHunk[] = []
  const rawLines = patch.split('\n')
  let index = 0
  while (index < rawLines.length) {
    const match = HUNK_HEADER.exec(rawLines[index] ?? '')
    if (!match) {
      index += 1
      continue
    }
    const oldStart = Number(match[1])
    const oldCount = match[2] === undefined ? 1 : Number(match[2])
    const newStart = Number(match[3])
    const newCount = match[4] === undefined ? 1 : Number(match[4])
    const lines: DiffLine[] = []
    let oldRemaining = oldCount
    let newRemaining = newCount
    let oldNumber = oldStart
    let newNumber = newStart
    index += 1
    while (index < rawLines.length && (oldRemaining > 0 || newRemaining > 0)) {
      const raw = rawLines[index] ?? ''
      index += 1
      if (raw.startsWith('\\')) {
        markNoNewline(lines)
        continue
      }
      const sign = raw.charAt(0)
      if (sign === '+') {
        lines.push(line('add', raw.slice(1), null, newNumber))
        newNumber += 1
        newRemaining -= 1
      } else if (sign === '-') {
        lines.push(line('delete', raw.slice(1), oldNumber, null))
        oldNumber += 1
        oldRemaining -= 1
      } else {
        // A context line carries a leading space; a bare empty line is a
        // context line whose trailing space was stripped in transit.
        lines.push(line('context', sign === ' ' ? raw.slice(1) : raw, oldNumber, newNumber))
        oldNumber += 1
        newNumber += 1
        oldRemaining -= 1
        newRemaining -= 1
      }
    }
    // The no-newline marker follows the line it describes, which can be the
    // last line of the hunk, after the counts are already satisfied.
    if (index < rawLines.length && (rawLines[index] ?? '').startsWith('\\')) {
      markNoNewline(lines)
      index += 1
    }
    hunks.push({
      header: `@@ -${oldStart},${oldCount} +${newStart},${newCount} @@`,
      oldStart,
      oldCount,
      newStart,
      newCount,
      section: match[5] ?? '',
      lines: annotateWhitespace(lines),
    })
  }
  return hunks
}

function line(
  kind: DiffLineKind,
  text: string,
  oldLineNumber: number | null,
  newLineNumber: number | null,
): DiffLine {
  return { kind, text, oldLineNumber, newLineNumber, whitespaceOnly: false, noNewline: false }
}

function markNoNewline(lines: DiffLine[]): void {
  const last = lines[lines.length - 1]
  if (last) lines[lines.length - 1] = { ...last, noNewline: true }
}

/** Whitespace removed entirely: reindentation and respacing compare equal. */
function withoutWhitespace(text: string): string {
  return text.replace(/\s+/g, '')
}

/**
 * annotateWhitespace flags paired delete/add lines that differ only in
 * whitespace. Within one maximal run of changed lines the i-th deletion pairs
 * with the i-th addition — the same pairing the split view uses — so the flag
 * means the same thing in both views. Unpaired lines are never flagged.
 */
function annotateWhitespace(lines: readonly DiffLine[]): DiffLine[] {
  const annotated = [...lines]
  let index = 0
  while (index < annotated.length) {
    if (annotated[index]?.kind === 'context') {
      index += 1
      continue
    }
    const start = index
    while (index < annotated.length && annotated[index]?.kind !== 'context') index += 1
    const deletes = annotated.slice(start, index).filter((entry) => entry.kind === 'delete')
    const adds = annotated.slice(start, index).filter((entry) => entry.kind === 'add')
    const pairs = Math.min(deletes.length, adds.length)
    for (let pair = 0; pair < pairs; pair += 1) {
      const removed = deletes[pair]
      const added = adds[pair]
      if (!removed || !added || removed.text === added.text) continue
      if (withoutWhitespace(removed.text) !== withoutWhitespace(added.text)) continue
      annotated[annotated.indexOf(removed)] = { ...removed, whitespaceOnly: true }
      annotated[annotated.indexOf(added)] = { ...added, whitespaceOnly: true }
    }
  }
  return annotated
}

/** How a file is presented: a patch, or a labeled summary in place of one. */
export type DiffFileSummary =
  | 'patch'
  | 'binary'
  | 'submodule'
  | 'symlink'
  | 'truncated'
  | 'mode-only'
  | 'empty'

/**
 * summarizeFile decides whether a file renders its patch. Binary, submodule,
 * and symlink entries are metadata, never followed or rendered as patches
 * (roadmap security notes); a file cut by a cap has no patch to show and must
 * be labeled truncated rather than presented as complete. A truncated file
 * that still carries a patch renders it, with the truncation labeled by the
 * caller from `file.truncated`.
 */
export function summarizeFile(file: DiffFile, hunks: readonly DiffHunk[]): DiffFileSummary {
  if (file.binary) return 'binary'
  if (file.submodule) return 'submodule'
  if (file.symlink) return 'symlink'
  if (hunks.length === 0) {
    if (file.truncated) return 'truncated'
    if (file.modeChanged) return 'mode-only'
    return 'empty'
  }
  return 'patch'
}

/** Options shared by both row preparations, so the views cannot drift. */
export interface PrepareOptions {
  /**
   * Context lines kept visible around each change; longer context runs
   * collapse behind an expand control. Defaults to 3, the context Git emits,
   * so a standard patch shows in full and only wider context collapses.
   */
  readonly contextLines?: number
  /** Keys of collapsed runs the reader has expanded (see the row `key`). */
  readonly expanded?: ReadonlySet<string>
}

export type UnifiedRow =
  | { readonly type: 'hunk'; readonly hunk: DiffHunk }
  | { readonly type: 'line'; readonly line: DiffLine }
  | { readonly type: 'collapsed'; readonly key: string; readonly count: number }

export type SplitRow =
  | { readonly type: 'hunk'; readonly hunk: DiffHunk }
  | { readonly type: 'pair'; readonly left: DiffLine | null; readonly right: DiffLine | null }
  | { readonly type: 'collapsed'; readonly key: string; readonly count: number }

type Segment =
  | { readonly type: 'lines'; readonly lines: readonly DiffLine[] }
  | { readonly type: 'collapsed'; readonly key: string; readonly count: number }

/**
 * hunkSegments splits one hunk into visible lines and collapsed context runs.
 * A context line stays visible when it is within `contextLines` of a changed
 * line; changed lines are always visible, so a segment boundary never splits
 * a delete/add run and split pairing stays inside one segment.
 */
function hunkSegments(hunk: DiffHunk, hunkIndex: number, options: PrepareOptions): Segment[] {
  const contextLines = options.contextLines ?? 3
  const expanded = options.expanded ?? new Set<string>()
  const lines = hunk.lines
  const changed = lines.flatMap((entry, at) => (entry.kind === 'context' ? [] : [at]))
  if (changed.length === 0) return [{ type: 'lines', lines }]
  const visible = lines.map((entry, at) => {
    if (entry.kind !== 'context') return true
    return changed.some((changeAt) => Math.abs(changeAt - at) <= contextLines)
  })
  const segments: Segment[] = []
  let index = 0
  while (index < lines.length) {
    const start = index
    const isVisible = visible[index] ?? false
    while (index < lines.length && (visible[index] ?? false) === isVisible) index += 1
    const run = lines.slice(start, index)
    if (isVisible) {
      segments.push({ type: 'lines', lines: run })
    } else {
      const key = `${hunkIndex}:${start}`
      if (expanded.has(key)) segments.push({ type: 'lines', lines: run })
      else segments.push({ type: 'collapsed', key, count: run.length })
    }
  }
  return segments
}

/** Rows for the unified view: hunks, lines in patch order, collapsed runs. */
export function prepareUnifiedRows(
  hunks: readonly DiffHunk[],
  options: PrepareOptions = {},
): UnifiedRow[] {
  const rows: UnifiedRow[] = []
  hunks.forEach((hunk, hunkIndex) => {
    rows.push({ type: 'hunk', hunk })
    for (const segment of hunkSegments(hunk, hunkIndex, options)) {
      if (segment.type === 'collapsed') rows.push(segment)
      else for (const entry of segment.lines) rows.push({ type: 'line', line: entry })
    }
  })
  return rows
}

/**
 * Rows for the split view. Context lines occupy both sides; a run of
 * deletions and additions pairs the i-th deletion with the i-th addition and
 * pads the shorter side with empty cells, so line numbers stay aligned with
 * the unified view.
 */
export function prepareSplitRows(
  hunks: readonly DiffHunk[],
  options: PrepareOptions = {},
): SplitRow[] {
  const rows: SplitRow[] = []
  hunks.forEach((hunk, hunkIndex) => {
    rows.push({ type: 'hunk', hunk })
    for (const segment of hunkSegments(hunk, hunkIndex, options)) {
      if (segment.type === 'collapsed') {
        rows.push(segment)
        continue
      }
      const lines = segment.lines
      let index = 0
      while (index < lines.length) {
        const entry = lines[index]
        if (!entry) break
        if (entry.kind === 'context') {
          rows.push({ type: 'pair', left: entry, right: entry })
          index += 1
          continue
        }
        const start = index
        while (index < lines.length && lines[index]?.kind !== 'context') index += 1
        const deletes = lines.slice(start, index).filter((candidate) => candidate.kind === 'delete')
        const adds = lines.slice(start, index).filter((candidate) => candidate.kind === 'add')
        const pairs = Math.max(deletes.length, adds.length)
        for (let pair = 0; pair < pairs; pair += 1) {
          rows.push({ type: 'pair', left: deletes[pair] ?? null, right: adds[pair] ?? null })
        }
      }
    }
  })
  return rows
}

/** One node of the file tree: a directory, or a leaf carrying its file. */
export interface DiffFileTreeNode {
  readonly name: string
  /** The full path of this node, used as a stable key. */
  readonly path: string
  readonly children: readonly DiffFileTreeNode[]
  /** Present on leaves only. */
  readonly file?: DiffFile
}

/**
 * buildFileTree groups changed files by directory for navigation. Directories
 * sort before files at each level and names sort alphabetically, so the tree
 * order is stable whatever order the comparison returned.
 */
export function buildFileTree(files: readonly DiffFile[]): DiffFileTreeNode[] {
  interface MutableNode {
    name: string
    path: string
    children: Map<string, MutableNode>
    file?: DiffFile
  }
  const root: MutableNode = { name: '', path: '', children: new Map() }
  for (const file of files) {
    const parts = file.path.split('/').filter((part) => part !== '')
    let node = root
    parts.forEach((part, at) => {
      const path = parts.slice(0, at + 1).join('/')
      let child = node.children.get(part)
      if (!child) {
        child = { name: part, path, children: new Map() }
        node.children.set(part, child)
      }
      if (at === parts.length - 1) child.file = file
      node = child
    })
  }
  const freeze = (node: MutableNode): DiffFileTreeNode => ({
    name: node.name,
    path: node.path,
    children: [...node.children.values()]
      .sort((a, b) => {
        const aDirectory = a.children.size > 0
        const bDirectory = b.children.size > 0
        if (aDirectory !== bDirectory) return aDirectory ? -1 : 1
        return a.name.localeCompare(b.name)
      })
      .map(freeze),
    ...(node.file ? { file: node.file } : {}),
  })
  return freeze(root).children as DiffFileTreeNode[]
}

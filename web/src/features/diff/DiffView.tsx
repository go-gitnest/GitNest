// Unified and split diff rendering (W3.3), with large-diff behavior (W3.4).
//
// Rows arrive prepared by rows.ts; this file only renders them. Source text is
// a React text child everywhere, so it is escaped by construction and never
// injected as HTML — diff content is untrusted repository data. Files that
// cannot render a patch (binary, submodule, symlink, cut by a cap, mode-only)
// show a labeled summary instead. Every string comes from the message
// catalogue through `t`, as on the other surfaces.
//
// A large comparison renders only the first page of files; the reader reveals
// the next page explicitly, with shown/total counts so a partial list is
// never mistaken for the whole change. A large or truncated file likewise
// starts as its labeled summary with a load-patch affordance: this component
// never fetches, it reports the request through `onLoadFilePatch` and the
// caller (W3.19) supplies the patch, or the already-present patch is
// revealed in place.

import { useEffect, useMemo, useRef, useState, type ReactElement } from 'react'
import type { Translate } from '../../messages'
import {
  DEFAULT_INITIAL_FILE_LIMIT,
  DEFAULT_LARGE_FILE_PATCH_BYTES,
  needsLazyPatch,
  type DiffFile,
} from './model'
import {
  buildFileTree,
  parsePatch,
  prepareSplitRows,
  prepareUnifiedRows,
  summarizeFile,
  type DiffFileTreeNode,
  type DiffLine,
} from './rows'

export type DiffViewMode = 'unified' | 'split'

export interface DiffViewerProps {
  readonly t: Translate
  readonly files: readonly DiffFile[]
  /** The comparison as a whole was cut by a cap; the list is incomplete. */
  readonly truncated?: boolean
  readonly initialViewMode?: DiffViewMode
  /** Context lines kept around each change before collapsing (default 3). */
  readonly contextLines?: number
  /** Notified when a file's viewed state changes, for persistence upstream. */
  readonly onViewedChange?: (path: string, viewed: boolean) => void
  /**
   * Files rendered before the reader asks for more (default
   * DEFAULT_INITIAL_FILE_LIMIT). The rest stay reachable from the file tree
   * and keyboard navigation, which reveal them on demand.
   */
  readonly initialFileLimit?: number
  /** Files each "load more" reveals; defaults to the initial limit. */
  readonly filePageSize?: number
  /**
   * Patch size above which a file starts as a summary with a load affordance
   * (default DEFAULT_LARGE_FILE_PATCH_BYTES). Truncated files are always
   * lazy, whatever this is set to.
   */
  readonly largeFilePatchBytes?: number
  /**
   * Asked to supply a lazy file's patch when the reader requests it. The
   * viewer does no fetching itself; the caller replaces the file (or not —
   * a patch already present is revealed in place either way).
   */
  readonly onLoadFilePatch?: (path: string) => void
}

/** A page size the reader can actually page by; anything else is the default. */
function pageSize(value: number | undefined, fallback: number): number {
  if (value === undefined || !Number.isFinite(value)) return fallback
  const size = Math.floor(value)
  return size >= 1 ? size : fallback
}

/**
 * DiffViewer is the whole changed-files surface: a file tree for navigation,
 * the unified/split toggle, and one section per file with its viewed state.
 *
 * Keyboard: every file is reachable by tabbing through the tree, and `j`/`k`
 * move between file sections from anywhere in the viewer (outside a text
 * field), so keyboard-only navigation reaches every file.
 */
export function DiffViewer({
  t,
  files,
  truncated = false,
  initialViewMode = 'unified',
  contextLines = 3,
  onViewedChange,
  initialFileLimit,
  filePageSize,
  largeFilePatchBytes = DEFAULT_LARGE_FILE_PATCH_BYTES,
  onLoadFilePatch,
}: DiffViewerProps): ReactElement {
  const [viewMode, setViewMode] = useState<DiffViewMode>(initialViewMode)
  const [viewed, setViewed] = useState<ReadonlySet<string>>(new Set())
  const [collapsed, setCollapsed] = useState<ReadonlySet<string>>(new Set())
  const [activePath, setActivePath] = useState<string | undefined>(files[0]?.path)
  // The initial limit is read once, at mount; later prop changes do not
  // yank already-revealed files away or reveal new ones unasked.
  const [initialLimit] = useState(() => pageSize(initialFileLimit, DEFAULT_INITIAL_FILE_LIMIT))
  const [visibleCount, setVisibleCount] = useState(initialLimit)
  const [pendingFocus, setPendingFocus] = useState<string | undefined>(undefined)
  const sections = useRef(new Map<string, HTMLElement>())
  const tree = useMemo(() => buildFileTree(files), [files])

  const lazyThreshold =
    Number.isFinite(largeFilePatchBytes) && largeFilePatchBytes >= 0
      ? largeFilePatchBytes
      : DEFAULT_LARGE_FILE_PATCH_BYTES
  const shownCount = Math.min(Math.max(visibleCount, 0), files.length)
  const visibleFiles = files.slice(0, shownCount)
  const paging = files.length > initialLimit

  function loadMoreFiles(): void {
    const size = pageSize(filePageSize, initialLimit)
    setVisibleCount(Math.min(files.length, shownCount + size))
  }

  function focusSection(path: string): boolean {
    const section = sections.current.get(path)
    if (!section) return false
    section.focus()
    if (typeof section.scrollIntoView === 'function') {
      section.scrollIntoView({ block: 'start' })
    }
    return true
  }

  // A file revealed by navigation only exists after the render that expands
  // the page to include it, so its focus lands here rather than in focusFile.
  useEffect(() => {
    if (pendingFocus !== undefined && focusSection(pendingFocus)) {
      setPendingFocus(undefined)
    }
    // shownCount is the render that mounts the revealed section.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pendingFocus, shownCount])

  function focusFile(path: string): void {
    setActivePath(path)
    setCollapsed((current) => {
      if (!current.has(path)) return current
      const next = new Set(current)
      next.delete(path)
      return next
    })
    // Navigating to a file past the current page reveals up to it; the tree
    // and j/k reach every file, not only the rendered page.
    const index = files.findIndex((file) => file.path === path)
    if (index >= shownCount) setVisibleCount(index + 1)
    if (!focusSection(path)) setPendingFocus(path)
  }

  function moveActive(delta: number): void {
    if (files.length === 0) return
    const current = files.findIndex((file) => file.path === activePath)
    const next = Math.min(files.length - 1, Math.max(0, (current < 0 ? 0 : current) + delta))
    const target = files[next]
    if (target) focusFile(target.path)
  }

  function onKeyDown(event: React.KeyboardEvent): void {
    if (event.metaKey || event.ctrlKey || event.altKey) return
    const target = event.target as HTMLElement
    // Typing in a field is not navigation; the viewed checkbox is not a text
    // field, so j/k still work while it holds focus.
    if (target.closest('textarea, select, [contenteditable]')) return
    const input = target.closest('input')
    if (input && input.type !== 'checkbox') return
    if (event.key === 'j') {
      event.preventDefault()
      moveActive(1)
    } else if (event.key === 'k') {
      event.preventDefault()
      moveActive(-1)
    }
  }

  function toggleViewed(path: string, nextViewed: boolean): void {
    setViewed((current) => {
      const next = new Set(current)
      if (nextViewed) next.add(path)
      else next.delete(path)
      return next
    })
    // Marking a file viewed folds it away; unmarking brings it back.
    setCollapsed((current) => {
      const next = new Set(current)
      if (nextViewed) next.add(path)
      else next.delete(path)
      return next
    })
    onViewedChange?.(path, nextViewed)
  }

  function toggleCollapsed(path: string): void {
    setCollapsed((current) => {
      const next = new Set(current)
      if (next.has(path)) next.delete(path)
      else next.add(path)
      return next
    })
  }

  if (files.length === 0) {
    return <p className="hint">{t('app.diff.no_files')}</p>
  }

  return (
    <div className="diff-viewer" onKeyDown={onKeyDown}>
      <div className="diff-toolbar">
        <div role="group" aria-label={t('app.diff.view_mode')}>
          <button
            type="button"
            aria-pressed={viewMode === 'unified'}
            onClick={() => setViewMode('unified')}
          >
            {t('app.diff.view_unified')}
          </button>
          <button
            type="button"
            aria-pressed={viewMode === 'split'}
            onClick={() => setViewMode('split')}
          >
            {t('app.diff.view_split')}
          </button>
        </div>
        <span className="hint">{t('app.diff.viewed_progress', viewed.size, files.length)}</span>
        <span className="hint">{t('app.diff.keyboard_hint')}</span>
      </div>

      {truncated ? (
        <p role="status" className="diff-truncated">
          {t('app.diff.truncated_result')}
        </p>
      ) : null}

      <nav aria-label={t('app.diff.files')} className="diff-tree">
        <FileTree
          t={t}
          nodes={tree}
          activePath={activePath}
          viewed={viewed}
          onSelect={focusFile}
        />
      </nav>

      {visibleFiles.map((file) => (
        <DiffFileSection
          key={file.path}
          t={t}
          file={file}
          viewMode={viewMode}
          contextLines={contextLines}
          viewed={viewed.has(file.path)}
          collapsed={collapsed.has(file.path)}
          active={file.path === activePath}
          largeFilePatchBytes={lazyThreshold}
          canLoadPatch={onLoadFilePatch !== undefined}
          sectionRef={(element) => {
            if (element) sections.current.set(file.path, element)
            else sections.current.delete(file.path)
          }}
          onToggleCollapsed={() => toggleCollapsed(file.path)}
          onToggleViewed={(nextViewed) => toggleViewed(file.path, nextViewed)}
          onLoadPatch={() => onLoadFilePatch?.(file.path)}
        />
      ))}

      {paging ? (
        <div className="diff-paging">
          <span role="status" className="hint">
            {t('app.diff.showing_files', shownCount, files.length)}
          </span>
          {shownCount < files.length ? (
            <button type="button" onClick={loadMoreFiles}>
              {t('app.diff.load_more_files')}
            </button>
          ) : null}
        </div>
      ) : null}
    </div>
  )
}

interface FileTreeProps {
  readonly t: Translate
  readonly nodes: readonly DiffFileTreeNode[]
  readonly activePath: string | undefined
  readonly viewed: ReadonlySet<string>
  readonly onSelect: (path: string) => void
}

function FileTree({ t, nodes, activePath, viewed, onSelect }: FileTreeProps): ReactElement {
  return (
    <ul>
      {nodes.map((node) => (
        <li key={node.path}>
          {node.file ? (
            <button
              type="button"
              className={node.file.path === activePath ? 'diff-tree-file is-active' : 'diff-tree-file'}
              aria-current={node.file.path === activePath ? 'true' : undefined}
              onClick={() => onSelect(node.file?.path ?? node.path)}
            >
              <span className="diff-status" aria-hidden="true">
                {node.file.status}
              </span>
              <span>{node.name}</span>
              {viewed.has(node.file.path) ? (
                <span className="hint">{t('app.diff.viewed')}</span>
              ) : null}
            </button>
          ) : (
            <span className="diff-tree-dir">{node.name}</span>
          )}
          {node.children.length > 0 ? (
            <FileTree t={t} nodes={node.children} activePath={activePath} viewed={viewed} onSelect={onSelect} />
          ) : null}
        </li>
      ))}
    </ul>
  )
}

interface DiffFileSectionProps {
  readonly t: Translate
  readonly file: DiffFile
  readonly viewMode: DiffViewMode
  readonly contextLines: number
  readonly viewed: boolean
  readonly collapsed: boolean
  readonly active: boolean
  readonly largeFilePatchBytes: number
  /** The caller can supply a patch on request (see onLoadFilePatch). */
  readonly canLoadPatch: boolean
  readonly sectionRef: (element: HTMLElement | null) => void
  readonly onToggleCollapsed: () => void
  readonly onToggleViewed: (viewed: boolean) => void
  readonly onLoadPatch: () => void
}

function DiffFileSection({
  t,
  file,
  viewMode,
  contextLines,
  viewed,
  collapsed,
  active,
  largeFilePatchBytes,
  canLoadPatch,
  sectionRef,
  onToggleCollapsed,
  onToggleViewed,
  onLoadPatch,
}: DiffFileSectionProps): ReactElement {
  const hunks = useMemo(() => parsePatch(file.patch), [file.patch])
  const summary = summarizeFile(file, hunks)
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set())
  const [patchRequested, setPatchRequested] = useState(false)
  // A lazy file shows its summary until the reader asks for the patch. The
  // request reveals a patch that is already present; with none present, the
  // summary (and its truncation label) stays until the caller supplies one,
  // so the file is never presented as complete in the meantime.
  const lazy = needsLazyPatch(file, largeFilePatchBytes)
  const showLazySummary = lazy && !(patchRequested && hunks.length > 0)
  // With no caller to load from and no patch to reveal, a load button would
  // promise something nothing can deliver, so it is not offered.
  const offerLoad = canLoadPatch || file.patch !== ''

  function requestPatch(): void {
    if (patchRequested) return
    setPatchRequested(true)
    onLoadPatch()
  }
  const prepareOptions = useMemo(
    () => ({ contextLines, expanded }),
    [contextLines, expanded],
  )
  const renamed = file.oldPath !== '' && file.oldPath !== file.path

  function expand(key: string): void {
    setExpanded((current) => new Set(current).add(key))
  }

  return (
    <section
      ref={sectionRef}
      tabIndex={-1}
      aria-label={file.path}
      className={active ? 'diff-file is-active' : 'diff-file'}
      data-path={file.path}
    >
      <header className="diff-file-header">
        <button
          type="button"
          aria-expanded={!collapsed}
          aria-label={t(collapsed ? 'app.diff.expand_file' : 'app.diff.collapse_file', file.path)}
          onClick={onToggleCollapsed}
        >
          <span aria-hidden="true">{collapsed ? '▸' : '▾'}</span>
        </button>
        <span className="diff-status">{t(`app.diff.status.${file.changeType}`)}</span>
        <span className="diff-path">
          {renamed ? `${file.oldPath} → ${file.path}` : file.path}
        </span>
        {renamed && file.renameScore > 0 ? (
          <span className="hint">{t('app.diff.rename_similarity', file.renameScore)}</span>
        ) : null}
        {file.modeChanged ? (
          <span className="hint">{t('app.diff.mode_change', file.oldMode, file.newMode)}</span>
        ) : null}
        {file.truncated ? (
          // In the header, so the label survives collapsing the file: a
          // truncated file is labeled as such however it is folded.
          <span className="hint diff-truncated-badge">{t('app.diff.truncated_badge')}</span>
        ) : null}
        <span className="diff-counts">
          <span className="diff-count-add">{`+${file.additions}`}</span>{' '}
          <span className="diff-count-delete">{`−${file.deletions}`}</span>
        </span>
        <label className="diff-viewed">
          <input
            type="checkbox"
            checked={viewed}
            onChange={(event) => onToggleViewed(event.target.checked)}
          />
          {t('app.diff.viewed')}
        </label>
      </header>

      {collapsed ? null : showLazySummary ? (
        <>
          <p className="diff-summary">
            {t(file.truncated ? 'app.diff.summary.truncated' : 'app.diff.summary.large')}
          </p>
          {offerLoad ? (
            <button
              type="button"
              className="diff-load-patch"
              disabled={patchRequested}
              onClick={requestPatch}
            >
              {t(
                patchRequested ? 'app.diff.load_patch_requested' : 'app.diff.load_patch',
                file.path,
              )}
            </button>
          ) : null}
        </>
      ) : summary !== 'patch' ? (
        <p className="diff-summary">{t(`app.diff.summary.${summary}`)}</p>
      ) : (
        <>
          {file.truncated ? (
            <p role="status" className="diff-truncated">
              {t('app.diff.summary.truncated')}
            </p>
          ) : null}
          {viewMode === 'unified' ? (
            <UnifiedTable
              t={t}
              rows={prepareUnifiedRows(hunks, prepareOptions)}
              onExpand={expand}
            />
          ) : (
            <SplitTable t={t} rows={prepareSplitRows(hunks, prepareOptions)} onExpand={expand} />
          )}
        </>
      )}
    </section>
  )
}

interface UnifiedTableProps {
  readonly t: Translate
  readonly rows: ReturnType<typeof prepareUnifiedRows>
  readonly onExpand: (key: string) => void
}

function UnifiedTable({ t, rows, onExpand }: UnifiedTableProps): ReactElement {
  return (
    <table className="diff-table diff-unified">
      <tbody>
        {rows.map((row, index) => {
          if (row.type === 'hunk') {
            return (
              <tr key={index} className="diff-hunk">
                <td colSpan={4}>
                  <code>{row.hunk.section ? `${row.hunk.header} ${row.hunk.section}` : row.hunk.header}</code>
                </td>
              </tr>
            )
          }
          if (row.type === 'collapsed') {
            return (
              <tr key={index} className="diff-collapsed">
                <td colSpan={4}>
                  <button type="button" onClick={() => onExpand(row.key)}>
                    {t('app.diff.expand_context', row.count)}
                  </button>
                </td>
              </tr>
            )
          }
          const { line } = row
          return (
            <tr key={index} className={`diff-line is-${line.kind}`}>
              <td className="diff-number">{line.oldLineNumber ?? ''}</td>
              <td className="diff-number">{line.newLineNumber ?? ''}</td>
              <td className="diff-sign" aria-hidden="true">
                {line.kind === 'add' ? '+' : line.kind === 'delete' ? '−' : ''}
              </td>
              <td className="diff-code">
                <code>{line.text}</code>
                {line.kind === 'add' && line.whitespaceOnly ? (
                  <span className="diff-whitespace">{t('app.diff.whitespace_only')}</span>
                ) : null}
                {line.noNewline ? (
                  <span className="hint">{t('app.diff.no_newline')}</span>
                ) : null}
              </td>
            </tr>
          )
        })}
      </tbody>
    </table>
  )
}

interface SplitTableProps {
  readonly t: Translate
  readonly rows: ReturnType<typeof prepareSplitRows>
  readonly onExpand: (key: string) => void
}

function SplitTable({ t, rows, onExpand }: SplitTableProps): ReactElement {
  return (
    <table className="diff-table diff-split">
      <tbody>
        {rows.map((row, index) => {
          if (row.type === 'hunk') {
            return (
              <tr key={index} className="diff-hunk">
                <td colSpan={4}>
                  <code>{row.hunk.section ? `${row.hunk.header} ${row.hunk.section}` : row.hunk.header}</code>
                </td>
              </tr>
            )
          }
          if (row.type === 'collapsed') {
            return (
              <tr key={index} className="diff-collapsed">
                <td colSpan={4}>
                  <button type="button" onClick={() => onExpand(row.key)}>
                    {t('app.diff.expand_context', row.count)}
                  </button>
                </td>
              </tr>
            )
          }
          return (
            <tr key={index} className="diff-line">
              <SplitCell t={t} line={row.left} side="old" />
              <SplitCell t={t} line={row.right} side="new" />
            </tr>
          )
        })}
      </tbody>
    </table>
  )
}

function SplitCell({
  t,
  line,
  side,
}: {
  readonly t: Translate
  readonly line: DiffLine | null
  readonly side: 'old' | 'new'
}): ReactElement {
  if (!line) {
    return (
      <>
        <td className="diff-number" />
        <td className="diff-code is-empty" />
      </>
    )
  }
  const number = side === 'old' ? line.oldLineNumber : line.newLineNumber
  return (
    <>
      <td className="diff-number">{number ?? ''}</td>
      <td className={`diff-code is-${line.kind}`}>
        <code>{line.text}</code>
        {side === 'new' && line.kind === 'add' && line.whitespaceOnly ? (
          <span className="diff-whitespace">{t('app.diff.whitespace_only')}</span>
        ) : null}
        {line.noNewline ? <span className="hint">{t('app.diff.no_newline')}</span> : null}
      </td>
    </>
  )
}

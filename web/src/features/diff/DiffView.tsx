// Unified and split diff rendering (W3.3).
//
// Rows arrive prepared by rows.ts; this file only renders them. Source text is
// a React text child everywhere, so it is escaped by construction and never
// injected as HTML — diff content is untrusted repository data. Files that
// cannot render a patch (binary, submodule, symlink, cut by a cap, mode-only)
// show a labeled summary instead. Every string comes from the message
// catalogue through `t`, as on the other surfaces.

import { useMemo, useRef, useState, type ReactElement } from 'react'
import type { Translate } from '../../messages'
import type { DiffFile } from './model'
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
}: DiffViewerProps): ReactElement {
  const [viewMode, setViewMode] = useState<DiffViewMode>(initialViewMode)
  const [viewed, setViewed] = useState<ReadonlySet<string>>(new Set())
  const [collapsed, setCollapsed] = useState<ReadonlySet<string>>(new Set())
  const [activePath, setActivePath] = useState<string | undefined>(files[0]?.path)
  const sections = useRef(new Map<string, HTMLElement>())
  const tree = useMemo(() => buildFileTree(files), [files])

  function focusFile(path: string): void {
    setActivePath(path)
    setCollapsed((current) => {
      if (!current.has(path)) return current
      const next = new Set(current)
      next.delete(path)
      return next
    })
    const section = sections.current.get(path)
    if (section) {
      section.focus()
      if (typeof section.scrollIntoView === 'function') {
        section.scrollIntoView({ block: 'start' })
      }
    }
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

      {files.map((file) => (
        <DiffFileSection
          key={file.path}
          t={t}
          file={file}
          viewMode={viewMode}
          contextLines={contextLines}
          viewed={viewed.has(file.path)}
          collapsed={collapsed.has(file.path)}
          active={file.path === activePath}
          sectionRef={(element) => {
            if (element) sections.current.set(file.path, element)
            else sections.current.delete(file.path)
          }}
          onToggleCollapsed={() => toggleCollapsed(file.path)}
          onToggleViewed={(nextViewed) => toggleViewed(file.path, nextViewed)}
        />
      ))}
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
  readonly sectionRef: (element: HTMLElement | null) => void
  readonly onToggleCollapsed: () => void
  readonly onToggleViewed: (viewed: boolean) => void
}

function DiffFileSection({
  t,
  file,
  viewMode,
  contextLines,
  viewed,
  collapsed,
  active,
  sectionRef,
  onToggleCollapsed,
  onToggleViewed,
}: DiffFileSectionProps): ReactElement {
  const hunks = useMemo(() => parsePatch(file.patch), [file.patch])
  const summary = summarizeFile(file, hunks)
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set())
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

      {collapsed ? null : summary !== 'patch' ? (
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

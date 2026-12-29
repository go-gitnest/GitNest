// Diff rendering surface (W3.3): the model mirroring the Go comparison, the
// pure row preparation, and the viewer component.

export type { DiffFile, DiffResult } from './model'
export {
  buildFileTree,
  parsePatch,
  prepareSplitRows,
  prepareUnifiedRows,
  summarizeFile,
  type DiffFileSummary,
  type DiffFileTreeNode,
  type DiffHunk,
  type DiffLine,
  type DiffLineKind,
  type PrepareOptions,
  type SplitRow,
  type UnifiedRow,
} from './rows'
export { DiffViewer, type DiffViewMode, type DiffViewerProps } from './DiffView'

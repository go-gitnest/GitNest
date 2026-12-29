// Diff rendering surface (W3.3, large-diff behavior W3.4): the model
// mirroring the Go comparison, the pure row preparation, and the viewer
// component.

export {
  DEFAULT_INITIAL_FILE_LIMIT,
  DEFAULT_LARGE_FILE_PATCH_BYTES,
  diffFilePatchSize,
  needsLazyPatch,
  type DiffFile,
  type DiffResult,
} from './model'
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

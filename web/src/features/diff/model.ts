// The diff data model, mirroring `internal/platform/git` (W3.2).
//
// Field names are the Go struct fields in camelCase; the JSON contract that
// carries them is fixed when the pull-request endpoints land (W3.19), and this
// module is the one place that has to change if the wire names differ. The
// patch is the bounded unified diff exactly as Git produced it: the client
// parses it into rows (see rows.ts) but never re-derives alignment beyond
// pairing the lines the patch already orders.

/** One changed path in a bounded comparison (`git.DiffFile`). */
export interface DiffFile {
  /** The path after the change; for a deletion, the path that was removed. */
  readonly path: string
  /** The path before the change; differs from `path` for a rename or copy. */
  readonly oldPath: string
  /** The single-letter Git status: A, M, D, R, C, or T. */
  readonly status: string
  /** The same letter as `status`, kept because the Go struct carries both. */
  readonly changeType: string
  /** The file mode before the change, e.g. "100644"; "000000" when added. */
  readonly oldMode: string
  /** The file mode after the change; "000000" when deleted. */
  readonly newMode: string
  /** Rename similarity, 0–100; 0 when the change is not a rename or copy. */
  readonly renameScore: number
  readonly additions: number
  readonly deletions: number
  /**
   * The unified patch. Empty when the file is binary, a submodule, or was cut
   * by a cap: a truncated file deliberately carries no partial patch, so the
   * surface shows a labeled summary instead of half a diff.
   */
  readonly patch: string
  readonly patchBytes: number
  readonly binary: boolean
  readonly submodule: boolean
  readonly symlink: boolean
  readonly modeChanged: boolean
  /** A cap cut this file; `truncationReason` says which one. */
  readonly truncated: boolean
  /** One of file_bytes, total_bytes, file_count, time, unsafe_path, metadata_bytes; empty when not truncated. */
  readonly truncationReason: string
}

/** Files rendered before the reader asks for more (W3.4). */
export const DEFAULT_INITIAL_FILE_LIMIT = 25

/**
 * Patch size above which a file starts as a labeled summary with an explicit
 * load affordance instead of rendering its patch immediately (W3.4).
 */
export const DEFAULT_LARGE_FILE_PATCH_BYTES = 100_000

/**
 * The size a file's patch counts as for the large-file threshold. The
 * reported byte count wins when it is larger, but a patch that arrived
 * without one still counts by its own length, so an under-reported size
 * cannot smuggle a huge patch past the threshold.
 */
export function diffFilePatchSize(file: DiffFile): number {
  return Math.max(file.patchBytes, file.patch.length)
}

/**
 * Whether a file starts lazy: a summary plus a load affordance, with no
 * patch rendered until the reader asks. A file cut by a cap is always lazy,
 * whatever its size, so a truncated file is never presented as complete.
 * Binary, submodule, and symlink entries are never lazy — they have no patch
 * to load and keep their own summaries.
 */
export function needsLazyPatch(
  file: DiffFile,
  largeFilePatchBytes: number = DEFAULT_LARGE_FILE_PATCH_BYTES,
): boolean {
  if (file.binary || file.submodule || file.symlink) return false
  if (file.truncated) return true
  return diffFilePatchSize(file) > largeFilePatchBytes
}

/**
 * The complete metadata that fits within the configured limits
 * (`git.DiffResult`). The Go struct's `ChangedFiles` alias of `Files` is not
 * mirrored; there is one list.
 */
export interface DiffResult {
  readonly files: readonly DiffFile[]
  readonly fileCount: number
  readonly additions: number
  readonly deletions: number
  readonly totalBytes: number
  /** At least one file, patch, or the computation itself was bounded. */
  readonly truncated: boolean
  readonly timedOut: boolean
  readonly truncationReason: string
}

// The theme system for the interactive surfaces.
//
// A theme is a named set of design-token values in `styles.css`, selected by
// the `data-theme` attribute on the document element. Adding a theme is
// adding one token block there and one entry to `THEMES` here; components
// only ever reference tokens, never a theme by name, so no component changes
// when a theme is added or replaced.
//
// The choice persists in `localStorage`. That is a display preference, not a
// credential, so it does not fall under the no-tokens-in-localStorage rule in
// `docs/architecture/frontend.md`. A stored value that names no known theme
// is ignored rather than applied, so a stale or hand-edited entry cannot
// leave the page unstyled.

/** The themes a reader can choose. `system` follows the operating system. */
export const THEMES = ['system', 'github', 'github-dark'] as const

export type ThemeName = (typeof THEMES)[number]

/** The theme applied when the reader has not chosen one: follow the system,
 * which resolves to the GitHub light or dark palette. */
export const DEFAULT_THEME: ThemeName = 'system'

/** The localStorage key the choice is kept under. */
export const THEME_STORAGE_KEY = 'gitnest-theme'

function isThemeName(value: string | null): value is ThemeName {
  return value !== null && (THEMES as readonly string[]).includes(value)
}

/** The stored choice, or the default when there is none worth honouring. */
export function readStoredTheme(storage: Pick<Storage, 'getItem'> = localStorage): ThemeName {
  try {
    const stored = storage.getItem(THEME_STORAGE_KEY)
    return isThemeName(stored) ? stored : DEFAULT_THEME
  } catch {
    // Storage can be unavailable (private mode, a disabled store). The theme
    // is cosmetic; failing to read it must not fail the page.
    return DEFAULT_THEME
  }
}

/**
 * Applies a theme: sets `data-theme` on the document element, which is the
 * whole mechanism — the token blocks in `styles.css` key off it — and records
 * the choice so the next page load starts from it.
 */
export function applyTheme(
  theme: ThemeName,
  root: HTMLElement = document.documentElement,
  storage: Pick<Storage, 'setItem'> = localStorage,
): void {
  root.dataset.theme = theme
  try {
    storage.setItem(THEME_STORAGE_KEY, theme)
  } catch {
    // As above: an unwritable store loses persistence, not the theme.
  }
}

/**
 * Applies the stored (or default) theme without recording anything. Called
 * before the first render so the page does not paint in one theme and then
 * switch to another.
 */
export function initTheme(root: HTMLElement = document.documentElement): ThemeName {
  const theme = readStoredTheme()
  root.dataset.theme = theme
  return theme
}

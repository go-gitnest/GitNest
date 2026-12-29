import { beforeEach, describe, expect, it } from 'vitest'
import {
  applyTheme,
  DEFAULT_THEME,
  initTheme,
  readStoredTheme,
  THEME_STORAGE_KEY,
} from './theme'

beforeEach(() => {
  localStorage.clear()
  delete document.documentElement.dataset.theme
})

describe('the theme choice', () => {
  it('defaults to following the system when nothing is stored', () => {
    expect(readStoredTheme()).toBe(DEFAULT_THEME)
    expect(initTheme()).toBe('system')
    expect(document.documentElement.dataset.theme).toBe('system')
  })

  it('applies a chosen theme and persists it', () => {
    applyTheme('github-dark')

    expect(document.documentElement.dataset.theme).toBe('github-dark')
    expect(localStorage.getItem(THEME_STORAGE_KEY)).toBe('github-dark')
    // The next load starts from the stored choice.
    delete document.documentElement.dataset.theme
    expect(initTheme()).toBe('github-dark')
    expect(document.documentElement.dataset.theme).toBe('github-dark')
  })

  it('ignores a stored value that names no known theme', () => {
    localStorage.setItem(THEME_STORAGE_KEY, 'solarized-ultra')

    expect(readStoredTheme()).toBe(DEFAULT_THEME)
  })

  it('still applies the theme when storage is unwritable', () => {
    const storage = {
      setItem() {
        throw new Error('denied')
      },
    }

    applyTheme('system', document.documentElement, storage)

    expect(document.documentElement.dataset.theme).toBe('system')
  })
})

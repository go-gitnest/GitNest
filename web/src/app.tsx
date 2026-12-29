import { useState , type ReactElement } from 'react'
import { setCSRFToken } from './api'
import type { BootPayload } from './boot'
import { CreateRepository } from './features/create'
import { DiffViewer } from './features/diff'
import { RepositorySettings } from './features/settings'
import { SignIn } from './features/signin'
import { createTranslator } from './messages'
import { applyTheme, readStoredTheme, THEMES, type ThemeName } from './theme'

export interface AppProps {
  readonly boot: BootPayload
}

/**
 * App is the root of one interactive surface.
 *
 * The session is tracked here rather than in each feature, because signing in
 * changes what every surface may do: a create form without a session is a form
 * that cannot work, and it is the shell's job to know that.
 */
export function App({ boot }: AppProps): ReactElement {
  const t = createTranslator(boot.messages)
  const [account, setAccount] = useState(boot.account)
  const [theme, setTheme] = useState<ThemeName>(() => readStoredTheme())

  function chooseTheme(next: ThemeName): void {
    setTheme(next)
    applyTheme(next)
  }

  function signedIn(username: string, csrfToken: string): void {
    setCSRFToken(csrfToken)
    setAccount(username)
  }

  function signedOut(): void {
    setCSRFToken(undefined)
    setAccount(undefined)
  }

  return (
    <div className="app">
      <header className="app-header">
        <span className="app-logo" aria-hidden="true">
          <svg viewBox="0 0 16 16" width="32" height="32" fill="currentColor">
            <path d="M8 0a8 8 0 1 0 0 16A8 8 0 0 0 8 0Zm3.7 6.3c-.2-.6-.7-1-1.3-1.1A4.6 4.6 0 0 0 8 4.4c-.9 0-1.7.3-2.4.8-.6.1-1.1.5-1.3 1.1-.3.9.1 1.9.9 2.4-.1.3-.1.6 0 .9L4.6 11c-.1.4.3.7.6.5L7 10.6c.3.1.6.1 1 .1s.7 0 1-.1l1.8.9c.3.2.7-.1.6-.5l-.6-1.4c.1-.3.1-.6 0-.9.8-.5 1.2-1.5.9-2.4Z" />
          </svg>
        </span>
        <h1 className="app-breadcrumb">
          {account ? t('app.signed_in_as', account) : t('app.name')}
          {boot.area === 'settings' && boot.owner && boot.repo ? (
            <span className="breadcrumb-repo">
              {' / '}
              <strong>{boot.repo}</strong>
            </span>
          ) : null}
        </h1>
        <div className="app-header-actions">
          <label className="theme-picker">
            {t('app.theme.label')}
            <select
              value={theme}
              onChange={(event) => chooseTheme(event.target.value as ThemeName)}
            >
              {THEMES.map((name) => (
                <option key={name} value={name}>
                  {t(`app.theme.${name.replace('-', '_')}`)}
                </option>
              ))}
            </select>
          </label>
          {account && boot.area !== 'diff' ? (
            <button type="button" onClick={signedOut}>
              {t('app.sign_out')}
            </button>
          ) : null}
        </div>
      </header>

      {boot.area === 'settings' || boot.area === 'diff' ? (
        <nav className="repo-tabs" aria-hidden="true">
          <span className="repo-tab">{t('app.tab.code')}</span>
          <span className="repo-tab">{t('app.tab.issues')}</span>
          <span className={`repo-tab${boot.area === 'diff' ? ' is-active' : ''}`}>
            {t('app.tab.pull_requests')}
          </span>
          <span className={`repo-tab${boot.area === 'settings' ? ' is-active' : ''}`}>
            {t('app.tab.settings')}
          </span>
        </nav>
      ) : null}

      {boot.area === 'create' ? (
        <>
          {account ? null : <SignIn t={t} onSignedIn={signedIn} />}
          <CreateRepository t={t} signedIn={account !== undefined} {...(account ? { account } : {})} />
        </>
      ) : null}

      {boot.area === 'settings' ? (
        <>
          {account ? null : <SignIn t={t} onSignedIn={signedIn} />}
          <RepositorySettings
            t={t}
            signedIn={account !== undefined}
            owner={boot.owner ?? ''}
            repo={boot.repo ?? ''}
            confirmationWord={boot.confirmation_word ?? ''}
          />
        </>
      ) : null}
      {boot.area === 'diff' ? (
        <DiffViewer
          t={t}
          files={boot.diff?.files ?? []}
          truncated={boot.diff?.truncated ?? false}
        />
      ) : null}
    </div>
  )
}
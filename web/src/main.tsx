import './styles.css'

import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { App } from './app'
import { readBoot } from './boot'
import { initTheme } from './theme'

// Apply the stored theme before the first paint, so the page does not
// render in one theme and then switch to another.
initTheme()

// The shell guarantees the element exists; a missing one is a wiring fault, and
// failing loudly is better than rendering nothing.
const container = document.getElementById('root')
if (!container) {
  throw new Error('the mount element #root is missing')
}

createRoot(container).render(
  <StrictMode>
    <App boot={readBoot()} />
  </StrictMode>,
)
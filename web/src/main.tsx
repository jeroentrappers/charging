import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import 'leaflet/dist/leaflet.css'
import './styles.css'
import './i18n'
import App from './App'
import { ErrorBoundary } from './ErrorBoundary'
import { UpdateToast } from './UpdateToast'
import { registerPWA } from './pwa'

registerPWA()

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <ErrorBoundary>
      <App />
    </ErrorBoundary>
    <UpdateToast />
  </StrictMode>,
)

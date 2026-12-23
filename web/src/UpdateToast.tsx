import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { applyUpdate, onUpdateReady } from './pwa'

// Offers the new version instead of reloading under the user's hands.
export function UpdateToast() {
  const { t } = useTranslation()
  const [show, setShow] = useState(false)
  useEffect(() => onUpdateReady(() => setShow(true)), [])
  if (!show) return null
  return (
    <div className="update-toast" role="status">
      <span>{t('app.updateReady')}</span>
      <button className="btn primary" onClick={() => applyUpdate(true)}>{t('app.reload')}</button>
      <button className="dest-x" onClick={() => setShow(false)} aria-label={t('detail.close')}>✕</button>
    </div>
  )
}

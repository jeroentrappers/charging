// Imported by the service worker. Pages from before the update prompt can't ask a
// waiting worker to take over, so while such a page may be open (no 'pwa-prompt'
// cache yet, see src/pwa.ts) activate at once, as those versions expected.
self.addEventListener('install', (event) => {
  event.waitUntil(caches.has('pwa-prompt').then((has) => (has ? undefined : self.skipWaiting())))
})

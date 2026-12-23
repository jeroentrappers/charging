import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import { VitePWA } from 'vite-plugin-pwa'

// Installable PWA. The API lives on a separate origin (VITE_API_BASE); API and
// OSM tile responses are runtime-cached so the app stays fast and works briefly
// offline.
export default defineConfig({
  plugins: [
    react(),
    VitePWA({
      // A new version waits until the user accepts it; src/pwa.ts registers the
      // worker and offers the update.
      registerType: 'prompt',
      injectRegister: false,
      includeAssets: ['icon.svg'],
      manifest: {
        name: 'Charging — cheapest EV charger nearby',
        short_name: 'Charging',
        description: 'Find the cheapest available public EV charger near you.',
        theme_color: '#15803d',
        background_color: '#0b1220',
        display: 'standalone',
        start_url: '/',
        icons: [
          { src: 'icon.svg', sizes: 'any', type: 'image/svg+xml', purpose: 'any maskable' },
        ],
      },
      workbox: {
        navigateFallback: '/index.html',
        // The API is served same-origin under /api (reverse proxy). Without this,
        // the SW's SPA fallback would intercept browser navigations to /api/docs,
        // /api/openapi.yaml, /api/export/… and render the PWA shell instead.
        // /admin must come from the server: it has its own Content-Security-Policy.
        navigateFallbackDenylist: [/^\/api\//, /^\/admin$/],
        importScripts: ['/sw-migrate.js'],
        // config.js is generated at container startup, so it must NOT be
        // precached (its build-time bytes are a dev placeholder). The charts and
        // the admin page are large or rare: fetched (and then cached) on use.
        globIgnores: ['**/config.js', '**/sw-migrate.js', '**/PriceChart-*.js', '**/AdminAnalyticsPage-*.js'],
        runtimeCaching: [
          {
            urlPattern: ({ url }) => url.pathname === '/config.js',
            handler: 'StaleWhileRevalidate',
            options: { cacheName: 'runtime-config' },
          },
          {
            // Hashed, so never stale. Only reached for what isn't precached.
            urlPattern: ({ url, sameOrigin }) => sameOrigin && url.pathname.startsWith('/assets/'),
            handler: 'CacheFirst',
            options: { cacheName: 'assets', expiration: { maxEntries: 20 } },
          },
          {
            // Not the searches: the page keeps those itself, with their time (src/saved.ts).
            urlPattern: ({ url }) => /\/(chargers|sessions|stats)\b/.test(url.pathname) && !/\/(nearby|along-route)$/.test(url.pathname),
            handler: 'NetworkFirst',
            options: { cacheName: 'api', networkTimeoutSeconds: 5, expiration: { maxAgeSeconds: 300, maxEntries: 200 } },
          },
          {
            // Exchange rates: without them, prices in other currencies are missing.
            urlPattern: ({ url, sameOrigin }) => sameOrigin && url.pathname === '/api/fx',
            handler: 'NetworkFirst',
            options: { cacheName: 'fx', networkTimeoutSeconds: 5, expiration: { maxAgeSeconds: 60 * 60 * 24 * 7 } },
          },
          {
            // Style, fonts and icons of the map; the map itself is kept by src/tileCache.ts.
            urlPattern: ({ url, sameOrigin }) => !sameOrigin && /^\/(styles|fonts|sprites)\//.test(url.pathname),
            handler: 'StaleWhileRevalidate',
            options: { cacheName: 'map-style', expiration: { maxEntries: 60, maxAgeSeconds: 60 * 60 * 24 * 30 } },
          },
          {
            urlPattern: ({ url }) => url.host.includes('tile.openstreetmap.org'),
            handler: 'CacheFirst',
            options: { cacheName: 'osm-tiles', expiration: { maxEntries: 600, maxAgeSeconds: 60 * 60 * 24 * 7 } },
          },
        ],
      },
    }),
  ],
})

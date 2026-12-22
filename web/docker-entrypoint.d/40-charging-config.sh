#!/bin/sh
# Generate /config.js from the VITE_API_BASE env var at container startup.
# nginx:alpine runs every /docker-entrypoint.d/*.sh before starting nginx.
set -eu

: "${VITE_API_BASE:=http://localhost:8080}"
: "${VITE_TILES_URL:=}"
: "${VITE_TILES_KEY:=}"
export VITE_API_BASE VITE_TILES_URL VITE_TILES_KEY

# Only substitute our known tokens (leave any other $tokens untouched).
envsubst '${VITE_API_BASE} ${VITE_TILES_URL} ${VITE_TILES_KEY}' \
  < /etc/charging/config.template.js \
  > /usr/share/nginx/html/config.js

# Content-Security-Policy, built from the same settings so the origins cannot
# drift apart. Beyond our own origin the app uses: the API (and its websocket),
# the tile server, openfreemap (relief images in the map styles), OSM raster tiles
# (fallback basemap) and Nominatim (place search). MapLibre runs its workers from
# blob: URLs; map pins carry style attributes.
origin() { printf '%s' "$1" | sed -n 's|^\(https\{0,1\}://[^/]*\).*|\1|p'; }
API_ORIGIN=$(origin "$VITE_API_BASE")
WS_ORIGIN=$(printf '%s' "$API_ORIGIN" | sed 's|^http|ws|')
TILES_ORIGIN=$(origin "${VITE_TILES_URL:-https://tiles.appmire.be}")
RELIEF=https://tiles.openfreemap.org
csp() {
  printf "default-src 'self'; script-src 'self'%s; style-src 'self' 'unsafe-inline'; " "$1"
  printf "img-src 'self' data: blob: %s %s https://*.tile.openstreetmap.org; font-src 'self' data:; " "$TILES_ORIGIN" "$RELIEF"
  printf "connect-src 'self' data: blob: %s %s %s %s https://nominatim.openstreetmap.org; " "$API_ORIGIN" "$WS_ORIGIN" "$TILES_ORIGIN" "$RELIEF"
  printf "worker-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'"
}
{
  printf 'map "" $charging_csp { default "%s"; }\n' "$(csp '')"
  printf 'map "" $charging_csp_admin { default "%s"; }\n' "$(csp " 'unsafe-inline'")"
} > /etc/nginx/conf.d/00-csp.conf

echo "charging: config.js apiBase=${VITE_API_BASE} tilesUrl=${VITE_TILES_URL} tilesKey=${VITE_TILES_KEY:+set}"

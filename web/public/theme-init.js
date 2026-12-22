// Apply the saved theme before first paint, to avoid a light flash. A file and
// not an inline script, so the Content-Security-Policy can forbid those.
try {
  var t = localStorage.getItem('charging.theme') || 'system'
  var dark = t === 'dark' || (t === 'system' && matchMedia('(prefers-color-scheme: dark)').matches)
  document.documentElement.dataset.theme = dark ? 'dark' : 'light'
  if (dark) document.querySelector('meta[name="theme-color"]').setAttribute('content', '#0b1220')
} catch (e) {}

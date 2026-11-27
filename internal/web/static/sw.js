// Caches the app shell only. API responses and job output are never cached.
const SHELL = 'cc-shell-v4';
const FILES = ['/', '/style.css', '/app.js', '/manifest.json', '/icon.svg', '/vendor/xterm.js', '/vendor/xterm.css', '/vendor/addon-fit.js'];
self.addEventListener('install', e => e.waitUntil(caches.open(SHELL).then(c => c.addAll(FILES)).then(() => self.skipWaiting())));
self.addEventListener('activate', e => e.waitUntil(caches.keys().then(ks => Promise.all(ks.filter(k => k !== SHELL).map(k => caches.delete(k)))).then(() => self.clients.claim())));
self.addEventListener('fetch', e => {
  const u = new URL(e.request.url);
  if (e.request.method !== 'GET' || u.pathname.startsWith('/api/') || u.pathname.startsWith('/ws/') || u.pathname === '/metrics' || u.pathname.startsWith('/healthz') || u.pathname.startsWith('/readyz')) return;
  e.respondWith(fetch(e.request).catch(() => caches.match(e.request)));
});

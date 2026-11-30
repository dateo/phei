// phei's service worker: shows the push notifications phei sends (see
// drivers/webpush) and answers yes/no and short choice questions right from
// their buttons.

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));

self.addEventListener('push', e => {
  let m;
  try { m = e.data.json(); } catch { return; }
  e.waitUntil(show(m));
});

async function show(m) {
  if (m.type === 'close') {
    // The question was settled: quietly replace its notification, if it
    // is still there; else leave things be.
    const open = await self.registration.getNotifications({ tag: m.tag });
    if (!open.length) return;
    return self.registration.showNotification(m.title, { tag: m.tag, body: m.body || '', silent: true, data: { url: m.url } });
  }
  const opts = { body: m.body || '', tag: m.tag, renotify: true, data: m, requireInteraction: !!m.urgent };
  // Buttons only if all choices fit (Chrome: 2; Firefox and Safari: none);
  // else a click opens the answer page.
  const max = (self.Notification && Notification.maxActions) || 0;
  if (m.actions && m.actions.length && m.actions.length <= max) opts.actions = m.actions.map(a => ({ action: a.id, title: a.title }));
  return self.registration.showNotification(m.title, opts);
}

self.addEventListener('notificationclick', e => {
  const n = e.notification, m = n.data || {};
  n.close();
  const a = e.action && (m.actions || []).find(x => x.id === e.action);
  e.waitUntil(a && m.answer ? answer(m, a) : open(m.url || '/'));
});

async function answer(m, a) {
  let r;
  try {
    r = await fetch(m.answer, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ value: a.value }) });
  } catch {
    return open(m.url);
  }
  if (r.ok) return;
  const err = (await r.json().catch(() => null))?.error || r.statusText;
  return self.registration.showNotification(m.title, { tag: m.tag, body: 'Not answered: ' + err, data: { url: m.url } });
}

async function open(url) {
  const target = new URL(url, self.location.origin).href;
  const wins = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  for (const w of wins) if (w.url === target && 'focus' in w) return w.focus();
  return self.clients.openWindow(target);
}

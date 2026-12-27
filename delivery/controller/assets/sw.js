// Replay service worker.
// Requests to the clone's own origin go straight to the replay server.
// Everything else (CDNs, APIs, asset hosts) is rerouted to it, so the page
// never talks to the internet and runs entirely from the cloned files.

self.addEventListener('install', function () {
  self.skipWaiting();
});

self.addEventListener('activate', function (event) {
  event.waitUntil(self.clients.claim());
});

self.addEventListener('fetch', function (event) {
  var url = new URL(event.request.url);
  if (url.origin === self.location.origin) return;
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return;
  event.respondWith(replay(event.request));
});

async function replay(request) {
  var init = { method: request.method, headers: {}, credentials: 'omit' };
  var range = request.headers.get('range');
  if (range) init.headers['Range'] = range;
  if (request.method !== 'GET' && request.method !== 'HEAD') {
    init.body = await request.arrayBuffer();
    var type = request.headers.get('content-type');
    if (type) init.headers['Content-Type'] = type;
  }
  try {
    return await fetch('/__cloner__/r?u=' + encodeURIComponent(request.url), init);
  } catch (err) {
    return new Response('', { status: 502, statusText: 'cloner replay failed' });
  }
}

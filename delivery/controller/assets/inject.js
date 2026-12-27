// Injected as the first script of every replayed page.
// window.__CLONER__ = { origin: "<original site origin>" } is prepended by the server.
(function () {
  var config = window.__CLONER__ || {};
  var container = navigator.serviceWorker;

  if (container) {
    // The cloned site must not replace the replay service worker with its own
    var register = container.register.bind(container);
    ServiceWorkerContainer.prototype.register = function () {
      return container.ready;
    };

    if (!container.controller) {
      // First visit: nothing is intercepting requests yet. Install the worker
      // and load the page again so every request goes through the clone.
      var attempts = 0;
      try {
        attempts = Number(sessionStorage.getItem('__cloner_boot__') || 0);
        sessionStorage.setItem('__cloner_boot__', String(attempts + 1));
      } catch (e) {}
      if (attempts < 3) {
        try { window.stop(); } catch (e) {}
        register('/__cloner__/sw.js', { scope: '/' })
          .then(function () { return container.ready; })
          .then(function () { location.reload(); });
        return;
      }
    } else {
      try { sessionStorage.removeItem('__cloner_boot__'); } catch (e) {}
    }
  }

  // Absolute links to the original site stay inside the clone
  document.addEventListener('click', function (event) {
    var link = event.target && event.target.closest && event.target.closest('a[href]');
    if (!link || !config.origin) return;
    var url;
    try { url = new URL(link.href); } catch (e) { return; }
    if (url.origin === config.origin && url.origin !== location.origin) {
      link.href = location.origin + url.pathname + url.search + url.hash;
    }
  }, true);
})();

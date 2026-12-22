// dansal v2 design (#2284): behaviour the v2 templates need on top of
// base.js (which keeps the shared ones: data-fn dispatch, save gate, required
// marks, maps via attachTileLayer, watchlist). Pure functions are attached to
// V2 and exported for node tests at the bottom; DOM code only runs in a
// browser.
var V2 = (typeof window !== 'undefined' && window.V2) || {};

(function () {
  if (typeof document === 'undefined') return;

  // Header popovers (<details class="v2-pop">): close on outside click,
  // Escape, and when another one opens.
  document.addEventListener('click', function (e) {
    var pops = document.querySelectorAll('details.v2-pop[open]');
    for (var i = 0; i < pops.length; i++) {
      if (!(e.target instanceof Element) || !pops[i].contains(e.target)) pops[i].open = false;
    }
  });
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    var pops = document.querySelectorAll('details.v2-pop[open]');
    for (var i = 0; i < pops.length; i++) {
      pops[i].open = false;
      var s = pops[i].querySelector('summary');
      if (s) s.focus();
    }
  });
  document.addEventListener('toggle', function (e) {
    var d = e.target;
    if (!(d instanceof Element) || !d.matches('details.v2-pop') || !d.open) return;
    var pops = document.querySelectorAll('details.v2-pop[open]');
    for (var i = 0; i < pops.length; i++) if (pops[i] !== d) pops[i].open = false;
  }, true);

  // v2Dialog ("Fenster"): the page's one quick-view window. open(d) fills it
  // from d = {id, cls, kind, title, when, where, text, href} and shows it as a
  // modal; native <dialog> traps focus, closes on Escape and returns focus.
  var dlg = null;
  function el(sel) { return dlg.querySelector(sel); }
  V2.dialog = {
    open: function (d) {
      dlg = dlg || document.getElementById('v2-dialog');
      if (!dlg || typeof dlg.showModal !== 'function') {
        if (d.href) location.href = d.href;
        return;
      }
      var kind = el('.v2-dialog-kind');
      kind.className = 'k v2-dialog-kind ' + (d.cls || '');
      kind.textContent = d.kind || '';
      kind.hidden = !d.kind;
      el('.v2-dialog-title').textContent = d.title || '';
      el('.v2-dialog-when span').textContent = d.when || '';
      el('.v2-dialog-when').hidden = !d.when;
      el('.v2-dialog-where span').textContent = d.where || '';
      el('.v2-dialog-where').hidden = !d.where;
      el('.v2-dialog-text').textContent = d.text || '';
      el('.v2-dialog-text').hidden = !d.text;
      el('.v2-dialog-go').href = d.href || '/';
      var wl = el('.v2-dialog-wl');
      wl.hidden = !d.id;
      wl.setAttribute('data-wl-star', String(d.id || 0));
      wl.setAttribute('data-fn', 'watchlistToggle');
      wl.setAttribute('data-args', JSON.stringify([d.id || 0]));
      if (typeof watchlistUI === 'function') watchlistUI();
      dlg.showModal();
    },
    close: function () { if (dlg && dlg.open) dlg.close(); }
  };
  document.addEventListener('click', function (e) {
    if (!dlg || !dlg.open || !(e.target instanceof Element)) return;
    // A click on the backdrop lands on the <dialog> itself.
    if (e.target === dlg || e.target.closest('[data-v2-close]')) dlg.close();
  });
  document.addEventListener('click', function (e) {
    if (!(e.target instanceof Element)) return;
    var b = e.target.closest('.v2-dialog-wl');
    if (b && typeof watchlistUI === 'function') setTimeout(watchlistUI, 0);
  });
})();

if (typeof module !== 'undefined' && module.exports) module.exports = V2;

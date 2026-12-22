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


// ── Home page (#2285) ─────────────────────────────────────────────────────
// Pure parts first (node-tested in v2_js_test.go).

// isoDay formats a Date as local YYYY-MM-DD.
V2.isoDay = function (d) {
  function p(n) { return (n < 10 ? '0' : '') + n; }
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate());
};

// quickRange returns the [from, to] ISO day range of a date quick filter:
// "today", or "weekend" = the coming Friday..Sunday (the current one from
// Friday on; on Sunday just that day's weekend).
V2.quickRange = function (kind, now) {
  var d = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  if (kind === 'today') return [V2.isoDay(d), V2.isoDay(d)];
  if (kind !== 'weekend') return null;
  var wd = d.getDay(); // 0 Sunday
  var from = new Date(d), to = new Date(d);
  if (wd === 0) { from.setDate(d.getDate() - 2); }
  else if (wd === 6) { from.setDate(d.getDate() - 1); to.setDate(d.getDate() + 1); }
  else { from.setDate(d.getDate() + (5 - wd)); to.setDate(d.getDate() + (7 - wd)); }
  if (from < d) from = d;
  return [V2.isoDay(from), V2.isoDay(to)];
};

// fold lowercases and strips diacritics for the text search.
V2.fold = function (s) {
  return String(s || '').normalize('NFD').replace(/[\u0300-\u036f]/g, '').toLowerCase();
};

// rowMatches decides whether an event row passes the filter state st.
// r: {date, end, country, region, town, dances[], kinds[], tags[], text}
// st: {kinds: {key: bool} (false = hidden), country, region, town, dance,
//      q (folded), range: [from, to] | null, tag, kind}
V2.rowMatches = function (r, st) {
  if (r.kinds.length && st.kinds) {
    var any = false;
    for (var i = 0; i < r.kinds.length; i++) if (st.kinds[r.kinds[i]] !== false) { any = true; break; }
    if (!any) return false;
  }
  if (st.kind && r.kinds.indexOf(st.kind) < 0) return false;
  if (st.tag && r.tags.indexOf(st.tag) < 0) return false;
  if (st.country && r.country !== st.country) return false;
  if (st.region && r.region !== st.region) return false;
  if (st.town && r.town !== st.town) return false;
  if (st.dance && r.dances.indexOf(st.dance) < 0) return false;
  if (st.range && (r.date > st.range[1] || (r.end || r.date) < st.range[0])) return false;
  if (st.q) {
    var words = st.q.split(/\s+/);
    for (var w = 0; w < words.length; w++) if (words[w] && r.text.indexOf(words[w]) < 0) return false;
  }
  return true;
};

(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('DOMContentLoaded', function () {
    var cfg = document.getElementById('v2-home');
    if (!cfg) return;
    var tbody = document.getElementById('v2-tbody');
    var total = parseInt(cfg.getAttribute('data-total'), 10) || 0;
    var geo = {};
    function addGeo(list) { (list || []).forEach(function (e) { geo[e.id] = e; }); }
    try { addGeo(JSON.parse(document.getElementById('events-geo').textContent)); } catch (e) { /* no map data */ }

    var st = { kinds: {}, country: '', region: '', town: '', dance: '', q: '', range: null, tag: '', kind: '' };
    var qfDate = '', bounds = false, map = null, markers = {};
    var rows = [];
    function readRows() {
      rows = Array.prototype.map.call(tbody.querySelectorAll('tr.v2-row'), function (tr) {
        var d = tr.dataset;
        return {
          el: tr, id: +d.id, start: d.start, date: d.date, end: d.endDate, country: d.country, region: d.region, town: d.town,
          dances: d.dances ? d.dances.split('|').filter(Boolean) : [],
          kinds: (d.kinds || '').split(' ').filter(Boolean), tags: (d.tags || '').split(' ').filter(Boolean),
          text: V2.fold(d.text)
        };
      });
    }
    readRows();

    // Selects: options from the loaded rows; region/town narrowed by the
    // choice above them.
    var selC = document.getElementById('v2-f-country'), selR = document.getElementById('v2-f-region'),
        selT = document.getElementById('v2-f-town'), selD = document.getElementById('v2-f-dance');
    function fill(sel, values) {
      var cur = sel.value, first = sel.options[0];
      sel.textContent = ''; sel.appendChild(first);
      values.forEach(function (v) { var o = document.createElement('option'); o.textContent = v; o.value = v; sel.appendChild(o); });
      sel.value = values.indexOf(cur) >= 0 ? cur : '';
    }
    function uniq(f, pred) {
      var seen = {}, out = [];
      rows.forEach(function (r) { var v = f(r); if (v && !seen[v] && (!pred || pred(r))) { seen[v] = 1; out.push(v); } });
      return out.sort(function (a, b) { return a.localeCompare(b); });
    }
    function fillSelects() {
      fill(selC, uniq(function (r) { return r.country; }));
      st.country = selC.value;
      fill(selR, uniq(function (r) { return r.region; }, function (r) { return !st.country || r.country === st.country; }));
      st.region = selR.value;
      fill(selT, uniq(function (r) { return r.town; }, function (r) {
        return (!st.country || r.country === st.country) && (!st.region || r.region === st.region);
      }));
      st.town = selT.value;
      selR.closest('.v2-fld').hidden = selR.options.length < 2;
    }

    var count = document.getElementById('v2-count'), empty = document.getElementById('v2-empty');
    function inBounds(r) {
      if (!bounds || !map) return true;
      var g = geo[r.id];
      return !!(g && g.lat && map.getBounds().contains([g.lat, g.lng]));
    }
    function apply() {
      var n = 0;
      rows.forEach(function (r) {
        var ok = V2.rowMatches(r, st);
        var m = markers[r.id];
        if (m && map) { if (ok) { if (!map.hasLayer(m)) m.addTo(map); } else if (map.hasLayer(m)) map.removeLayer(m); }
        ok = ok && inBounds(r);
        r.el.hidden = !ok;
        if (ok) n++;
      });
      empty.hidden = n > 0;
      count.textContent = (count.getAttribute('data-fmt') || '%d').replace('%d', n);
      document.dispatchEvent(new CustomEvent('v2:filtered'));
    }
    V2.homeRows = function () { return rows.filter(function (r) { return !r.el.hidden; }); };

    // Load more: same /events-more endpoint as v1; the rows come back
    // rendered by this page's "event-row".
    var more = document.getElementById('v2-more'), done = rows.length >= total, busy = null;
    function lastStart() { return rows.length ? Math.floor(new Date(rows[rows.length - 1].start).getTime() / 1000) : 0; }
    function loadMore(targetDay) {
      if (done) return Promise.resolve();
      if (busy) return busy;
      var url = '/events-more?after=' + lastStart();
      if (targetDay) url += '&target=' + Math.floor(new Date(targetDay + 'T23:59:59').getTime() / 1000);
      more.disabled = true;
      busy = fetch(url, { credentials: 'same-origin' }).then(function (r) { return r.json(); }).then(function (data) {
        if (data.rows_html) tbody.insertAdjacentHTML('beforeend', data.rows_html);
        addGeo(data.geo);
        if (typeof data.total === 'number') total = data.total;
        readRows();
        done = data.done || rows.length >= total;
        addMarkers();
        fillSelects();
        if (typeof watchlistUI === 'function') watchlistUI();
        apply();
      }).catch(function () { done = true; }).then(function () {
        busy = null; more.disabled = false; more.hidden = done;
      });
      return busy;
    }
    more.addEventListener('click', function () { loadMore(); });

    // Filters.
    [[selC, 'country'], [selR, 'region'], [selT, 'town'], [selD, 'dance']].forEach(function (p) {
      p[0].addEventListener('change', function () { st[p[1]] = p[0].value; if (p[1] !== 'dance') fillSelects(); apply(); });
    });
    var kindBtns = document.querySelectorAll('[data-kind]');
    Array.prototype.forEach.call(kindBtns, function (b) {
      b.addEventListener('click', function () {
        var key = b.getAttribute('data-kind'), on = st.kinds[key] === false;
        st.kinds[key] = on;
        Array.prototype.forEach.call(document.querySelectorAll('[data-kind="' + key + '"]'), function (x) { x.setAttribute('aria-pressed', on ? 'true' : 'false'); });
        apply();
      });
    });
    Array.prototype.forEach.call(document.querySelectorAll('[data-qf]'), function (b) {
      b.addEventListener('click', function () {
        var qf = b.getAttribute('data-qf'), on = b.getAttribute('aria-pressed') !== 'true';
        b.setAttribute('aria-pressed', on ? 'true' : 'false');
        if (qf === 'today' || qf === 'weekend') {
          var other = document.querySelector('[data-qf="' + (qf === 'today' ? 'weekend' : 'today') + '"]');
          if (other) other.setAttribute('aria-pressed', 'false');
          st.range = on ? V2.quickRange(qf, new Date()) : null;
          if (st.range) loadMore(st.range[1]);
        } else if (qf === 'beginners') st.tag = on ? 'beginners' : '';
        else if (qf === 'festival') st.kind = on ? 'festival' : '';
        apply();
      });
    });
    var ft = document.querySelector('.v2-filters-toggle');
    ft.addEventListener('click', function () {
      var open = ft.getAttribute('aria-expanded') !== 'true';
      ft.setAttribute('aria-expanded', open ? 'true' : 'false');
      document.getElementById('v2-filter-fields').classList.toggle('is-open', open);
    });

    // Search: filters the list as you type; submit jumps to the list and
    // keeps ?q= in the address.
    var q = document.getElementById('v2-q'), qTimer = null;
    var initQ = new URLSearchParams(location.search).get('q');
    if (initQ) { q.value = initQ; st.q = V2.fold(initQ.trim()); }
    q.addEventListener('input', function () {
      clearTimeout(qTimer);
      qTimer = setTimeout(function () { st.q = V2.fold(q.value.trim()); apply(); }, 150);
    });
    document.getElementById('v2-search').addEventListener('submit', function (e) {
      e.preventDefault();
      st.q = V2.fold(q.value.trim());
      var u = new URL(location.href);
      if (q.value.trim()) u.searchParams.set('q', q.value.trim()); else u.searchParams.delete('q');
      history.replaceState(null, '', u);
      apply();
      document.getElementById('termine').scrollIntoView();
    });

    // Map.
    var COL = { f: '#FF8A7A', b: '#B79CFF', c: '#5FD0B8', w: '#F2C14E', s: '#7FB0FF', n: '#D5D9EA' };
    var kindCls = {};
    Array.prototype.forEach.call(document.querySelectorAll('.v2-type-row [data-kind]'), function (b) {
      kindCls[b.getAttribute('data-kind')] = { cls: b.className.replace(/^k\s*/, ''), label: b.textContent.trim() };
    });
    var toEvent = cfg.getAttribute('data-to-event');
    var fmtDate = new Intl.DateTimeFormat(document.documentElement.lang || undefined, { weekday: 'long', day: 'numeric', month: 'numeric' });
    function popup(r, g) {
      var box = document.createElement('div'); box.className = 'v2-pop-card';
      var k = kindCls[r.kinds[0]];
      if (k) { var chip = document.createElement('span'); chip.className = 'k ' + k.cls; chip.textContent = k.label; box.appendChild(chip); }
      var t = document.createElement('strong'); t.textContent = g.t; box.appendChild(t);
      var w = document.createElement('span');
      w.textContent = fmtDate.format(new Date(g.s)) + ' · ' + [g.sn || g.loc, g.town].filter(Boolean).join(', ');
      box.appendChild(w);
      var a = document.createElement('a'); a.href = '/events/' + r.id; a.textContent = toEvent + ' →'; box.appendChild(a);
      return box;
    }
    function addMarkers() {
      if (!map) return;
      rows.forEach(function (r) {
        var g = geo[r.id];
        if (markers[r.id] || !g || !g.lat) return;
        var k = kindCls[r.kinds[0]];
        var m = L.circleMarker([g.lat, g.lng], {
          radius: 8, weight: 2, color: '#fff', fillOpacity: 1, fillColor: COL[(k && k.cls) || 'n'] || COL.n, keyboard: false
        });
        m.bindPopup(function () { return popup(r, g); }, { className: 'v2-popup', maxWidth: 300 });
        markers[r.id] = m;
      });
    }
    function initMap() {
      var el = document.getElementById('v2-map');
      if (!el || typeof L === 'undefined') return;
      if (typeof dansalLeafletCss === 'function') dansalLeafletCss();
      map = L.map(el, { zoomControl: true, scrollWheelZoom: false }).setView([50.5, 8], 5);
      attachTileLayer(map);
      addMarkers();
      var pts = [];
      rows.forEach(function (r) { var g = geo[r.id]; if (g && g.lat) pts.push([g.lat, g.lng]); });
      if (pts.length) map.fitBounds(pts, { padding: [30, 30], maxZoom: 9 });
      map.on('moveend', function () { if (bounds) apply(); });
      apply();
    }

    // Bounds toggle and geolocation.
    var bBtn = document.getElementById('v2-bounds');
    function setBounds(on) { bounds = on; bBtn.setAttribute('aria-pressed', on ? 'true' : 'false'); apply(); }
    bBtn.addEventListener('click', function () { setBounds(!bounds); });
    var near = document.getElementById('v2-near'), loc = document.getElementById('v2-map-locate'), hint = document.getElementById('v2-geo-hint');
    if (navigator.geolocation && window.isSecureContext) {
      near.hidden = false; loc.hidden = false;
      var locate = function () {
        navigator.geolocation.getCurrentPosition(function (p) {
          if (!map) return;
          map.setView([p.coords.latitude, p.coords.longitude], 9);
          setBounds(true);
        }, function () { hint.hidden = false; }, { timeout: 10000, maximumAge: 600000 });
      };
      near.addEventListener('click', locate);
      loc.addEventListener('click', locate);
    }

    fillSelects();
    apply();
    initMap();
  });
})();


// ── Event page (#2287) ────────────────────────────────────────────────────
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('click', function (e) {
    if (e.target instanceof Element && e.target.closest('[data-v2-print]')) window.print();
  });
  document.addEventListener('DOMContentLoaded', function () {
    // Site-plan markers: positions come as data attributes (no inline style=).
    Array.prototype.forEach.call(document.querySelectorAll('.siteplan-marker[data-plan-x]'), function (m) {
      m.style.left = m.getAttribute('data-plan-x') + '%';
      m.style.top = m.getAttribute('data-plan-y') + '%';
    });
  });
})();

if (typeof module !== 'undefined' && module.exports) module.exports = V2;

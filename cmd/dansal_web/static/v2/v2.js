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

// ── Week calendar (#2286): pure layout ───────────────────────────────────
// Days are ISO "YYYY-MM-DD" strings; date math in UTC so DST never shifts a day.
V2.dayNum = function (iso) { var p = iso.split('-'); return Date.UTC(+p[0], +p[1] - 1, +p[2]) / 864e5; };
V2.fromNum = function (n) { return new Date(n * 864e5).toISOString().slice(0, 10); };
V2.addDays = function (iso, n) { return V2.fromNum(V2.dayNum(iso) + n); };
// weekStart: the Monday of iso's week.
V2.weekStart = function (iso) {
  var n = V2.dayNum(iso), wd = (new Date(n * 864e5).getUTCDay() + 6) % 7;
  return V2.fromNum(n - wd);
};
// isoWeek: ISO 8601 week number and week-year of iso.
V2.isoWeek = function (iso) {
  var n = V2.dayNum(iso), wd = (new Date(n * 864e5).getUTCDay() + 6) % 7;
  var thu = n - wd + 3, year = new Date(thu * 864e5).getUTCFullYear();
  return { week: Math.floor((thu - Date.UTC(year, 0, 1) / 864e5) / 7) + 1, year: year };
};

// weekPlan lays out the week starting weekStart (a Monday): one row per
// region (empty region → country), each with lanes of bars. items:
// [{id, date, end, region, country}] (end '' = one day). A bar is
// {id, from, to} as day indexes 0–6, openL/openR when the event goes on
// before/after the week (square edge). Rows are ordered by their first bar.
V2.weekPlan = function (items, weekStart) {
  var w0 = V2.dayNum(weekStart), rows = {}, order = [];
  items.forEach(function (it) {
    var s = V2.dayNum(it.date) - w0, e = V2.dayNum(it.end && it.end > it.date ? it.end : it.date) - w0;
    if (e < 0 || s > 6) return;
    var key = (it.region || '') + '|' + (it.country || '');
    if (!rows[key]) { rows[key] = { region: it.region || it.country || '', country: it.region ? (it.country || '') : '', bars: [] }; order.push(key); }
    rows[key].bars.push({ id: it.id, from: Math.max(s, 0), to: Math.min(e, 6), openL: s < 0, openR: e > 6 });
  });
  var out = order.map(function (k) {
    var r = rows[k];
    r.bars.sort(function (a, b) { return a.from - b.from || (b.to - b.from) - (a.to - a.from) || a.id - b.id; });
    var lanes = [];
    r.bars.forEach(function (b) {
      for (var i = 0; i < lanes.length; i++) {
        if (lanes[i][lanes[i].length - 1].to < b.from) { lanes[i].push(b); return; }
      }
      lanes.push([b]);
    });
    return { region: r.region, country: r.country, first: r.bars[0].from, lanes: lanes };
  });
  out.sort(function (a, b) { return a.first - b.first || a.region.localeCompare(b.region); });
  out.forEach(function (r) { delete r.first; });
  return out;
};

// dayPlan is the phone view of the same week: 7 days, each with its
// events grouped by region, and a note for multi-day events: {t:'cont',
// end} started before the week, {t:'beyond', start} runs past it, {t:'day',
// k, n} day k of n, else null.
V2.dayPlan = function (items, weekStart) {
  var w0 = V2.dayNum(weekStart), days = [];
  for (var d = 0; d < 7; d++) days.push({ date: V2.fromNum(w0 + d), items: [] });
  items.forEach(function (it) {
    var sN = V2.dayNum(it.date), end = it.end && it.end > it.date ? it.end : it.date, eN = V2.dayNum(end);
    for (var d = Math.max(sN - w0, 0); d <= Math.min(eN - w0, 6); d++) {
      var note = null;
      if (sN < w0) note = { t: 'cont', end: end };
      else if (eN > w0 + 6) note = { t: 'beyond', start: it.date };
      else if (eN > sN) note = { t: 'day', k: w0 + d - sN + 1, n: eN - sN + 1 };
      days[d].items.push({ id: it.id, region: it.region || it.country || '', note: note });
    }
  });
  days.forEach(function (day) {
    var first = {};
    day.items.forEach(function (x, i) { if (!(x.region in first)) first[x.region] = i; });
    day.items.sort(function (a, b) { return first[a.region] - first[b.region]; });
  });
  return days;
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
          text: V2.fold(d.text), title: d.title || '', place: d.place || ''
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
    function countText(n) { return n === 1 ? count.getAttribute('data-one') : (count.getAttribute('data-fmt') || '%d').replace('%d', n); }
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
      count.textContent = countText(n);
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

    // Week calendar (#2286): the filtered rows of one week, bars per region
    // on desktop, a day list on phones; a click opens the dialog.
    var cal = document.getElementById('v2-cal'), list = document.getElementById('v2-list'),
        foot = document.querySelector('.v2-list-foot'), head = document.getElementById('v2-events-h');
    var view = new URLSearchParams(location.search).get('view') === 'calendar' ? 'calendar' : 'list';
    var week = V2.weekStart(V2.isoDay(new Date()));
    var lang = document.documentElement.lang || undefined;
    var fmtDM = new Intl.DateTimeFormat(lang, { day: '2-digit', month: '2-digit', timeZone: 'UTC' });
    var fmtWd = new Intl.DateTimeFormat(lang, { weekday: 'short', timeZone: 'UTC' });
    var fmtLong = new Intl.DateTimeFormat(lang, { weekday: 'short', day: 'numeric', month: 'short', year: 'numeric', timeZone: 'UTC' });
    function utc(iso) { return new Date(V2.dayNum(iso) * 864e5); }
    function dm(iso) { return fmtDM.format(utc(iso)); }
    function wdDm(iso) { return fmtWd.format(utc(iso)) + ' ' + dm(iso); }
    function sf(key) { return cal.getAttribute('data-' + key) || ''; }
    function fmtS(f) { var a = Array.prototype.slice.call(arguments, 1), i = 0; return f.replace(/%[sd]/g, function () { return a[i++]; }); }
    var byId = {};
    function kindOf(r) { var k = kindCls[r.kinds[0]]; return k || { cls: 'n', label: '' }; }
    function openEvent(id) {
      var r = byId[id]; if (!r) return;
      var k = kindOf(r), end = r.end && r.end > r.date ? r.end : r.date;
      var n = V2.dayNum(end) - V2.dayNum(r.date) + 1;
      var when = fmtLong.format(utc(r.date)) + (n > 1 ? ' – ' + fmtLong.format(utc(end)) + ' · ' + fmtS(sf('days'), n) : '');
      V2.dialog.open({ id: r.id, cls: k.cls, kind: k.label, title: r.title, when: when,
        where: [r.place, r.region || r.country].filter(Boolean).join(' · '), href: '/events/' + r.id });
    }
    function bar(r, b, cls) {
      var k = kindOf(r), el = document.createElement('button');
      el.type = 'button';
      el.className = cls + ' k ' + k.cls + (b && b.openL ? ' open-l' : '') + (b && b.openR ? ' open-r' : '');
      el.setAttribute('data-cal-id', r.id);
      return el;
    }
    function render() {
      var items = rows.filter(function (r) { return !r.el.hidden; });
      byId = {};
      items.forEach(function (r) { byId[r.id] = r; });
      var plan = V2.weekPlan(items, week), last = V2.addDays(week, 6), wk = V2.isoWeek(week);
      document.getElementById('v2-cal-range').textContent = dm(week) + ' – ' + dm(last) + (utc(last).getUTCFullYear() !== new Date().getFullYear() ? (/\.$/.test(dm(last)) ? '' : ' ') + utc(last).getUTCFullYear() : '');
      document.getElementById('v2-cal-kw').textContent = fmtS(sf('week'), wk.week);
      document.getElementById('v2-cal-empty').hidden = plan.length > 0;
      // Desktop grid.
      var grid = document.getElementById('v2-cal-grid');
      grid.textContent = '';
      grid.hidden = !plan.length;
      var headRow = document.createElement('div'); headRow.className = 'v2-cal-row v2-cal-head';
      headRow.appendChild(document.createElement('div'));
      var today = V2.isoDay(new Date());
      for (var d = 0; d < 7; d++) {
        var iso = V2.addDays(week, d), h = document.createElement('div');
        h.className = 'v2-cal-day' + (iso === today ? ' is-today' : '');
        var w = document.createElement('span'); w.textContent = fmtWd.format(utc(iso));
        var t = document.createElement('strong'); t.textContent = dm(iso);
        h.appendChild(w); h.appendChild(t); headRow.appendChild(h);
      }
      grid.appendChild(headRow);
      plan.forEach(function (row) {
        var el = document.createElement('div'); el.className = 'v2-cal-row';
        var lab = document.createElement('div'); lab.className = 'v2-cal-region';
        var rn = document.createElement('strong'); rn.textContent = row.region; lab.appendChild(rn);
        if (row.country) { var cn = document.createElement('span'); cn.textContent = row.country; lab.appendChild(cn); }
        el.appendChild(lab);
        var lanes = document.createElement('div'); lanes.className = 'v2-cal-lanes';
        row.lanes.forEach(function (lane, li) {
          lane.forEach(function (b) {
            var r = byId[b.id], btn = bar(r, b, 'v2-bar');
            btn.style.gridColumn = (b.from + 1) + ' / ' + (b.to + 2);
            btn.style.gridRow = String(li + 1);
            btn.textContent = r.title;
            btn.title = r.title + (r.place ? ' · ' + r.place : '');
            lanes.appendChild(btn);
          });
        });
        el.appendChild(lanes);
        grid.appendChild(el);
      });
      // Phone day list.
      var daysEl = document.getElementById('v2-cal-days');
      daysEl.textContent = '';
      V2.dayPlan(items, week).forEach(function (day) {
        if (!day.items.length) return;
        var card = document.createElement('section'); card.className = 'v2-card v2-cal-daycard';
        var hd = document.createElement('h3');
        var wd = document.createElement('span'); wd.textContent = fmtWd.format(utc(day.date)) + ' ';
        hd.appendChild(wd); hd.appendChild(document.createTextNode(dm(day.date)));
        var cnt = document.createElement('span'); cnt.className = 'v2-muted';
        cnt.textContent = countText(day.items.length);
        var top = document.createElement('div'); top.className = 'v2-cal-dayhead'; top.appendChild(hd); top.appendChild(cnt);
        card.appendChild(top);
        var lastRegion = null;
        day.items.forEach(function (x) {
          if (x.region !== lastRegion) {
            var rg = document.createElement('p'); rg.className = 'v2-cal-dayregion'; rg.textContent = x.region; card.appendChild(rg);
            lastRegion = x.region;
          }
          var r = byId[x.id], btn = bar(r, null, 'v2-cal-entry');
          var tt = document.createElement('strong'); tt.textContent = r.title; btn.appendChild(tt);
          var sub = [r.town];
          if (x.note && x.note.t === 'day') sub.push(fmtS(sf('day-n'), x.note.k, x.note.n));
          else if (x.note && x.note.t === 'cont') sub.push(fmtS(sf('cont'), wdDm(x.note.end)));
          else if (x.note && x.note.t === 'beyond') sub.push(fmtS(sf('beyond'), wdDm(x.note.start)));
          var sb = document.createElement('span'); sb.textContent = sub.filter(Boolean).join(' · '); btn.appendChild(sb);
          card.appendChild(btn);
        });
        daysEl.appendChild(card);
      });
    }
    cal.addEventListener('click', function (e) {
      var b = e.target instanceof Element && e.target.closest('[data-cal-id]');
      if (b) openEvent(+b.getAttribute('data-cal-id'));
      var step = e.target instanceof Element && e.target.closest('[data-week-step]');
      if (!step) return;
      var n = +step.getAttribute('data-week-step');
      week = n === 0 ? V2.weekStart(V2.isoDay(new Date())) : V2.addDays(week, 7 * n);
      render();
      loadMore(V2.addDays(week, 6));
    });
    function setView(v) {
      view = v;
      Array.prototype.forEach.call(document.querySelectorAll('[data-view]'), function (b) { b.setAttribute('aria-pressed', b.getAttribute('data-view') === v ? 'true' : 'false'); });
      var isCal = v === 'calendar';
      cal.hidden = !isCal; list.hidden = isCal; count.hidden = isCal; foot.hidden = isCal;
      head.textContent = head.getAttribute(isCal ? 'data-cal-title' : 'data-list-title');
      var u = new URL(location.href);
      if (isCal) u.searchParams.set('view', 'calendar'); else u.searchParams.delete('view');
      history.replaceState(null, '', u);
      if (isCal) { render(); loadMore(V2.addDays(week, 6)); }
    }
    Array.prototype.forEach.call(document.querySelectorAll('[data-view]'), function (b) {
      b.addEventListener('click', function () { setView(b.getAttribute('data-view')); });
    });
    document.addEventListener('v2:filtered', function () { if (view === 'calendar') render(); });

    fillSelects();
    apply();
    initMap();
    if (view === 'calendar') setView('calendar');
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

// ── Directory pages: organizations, towns, musicians (#2319–#2321) ───────
// Pure: does item it ({text, upcoming}) pass the search q and the
// "only upcoming" switch; and the comparator for a sort key.
V2.dirMatch = function (it, q, upcomingOnly) {
  if (upcomingOnly && !it.upcoming) return false;
  return !q || V2.fold(it.text).indexOf(V2.fold(q).trim()) >= 0;
};
V2.dirCompare = function (key) {
  function byName(a, b) { return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }); }
  if (key === 'count') return function (a, b) { return (b.count - a.count) || byName(a, b); };
  if (key === 'next') return function (a, b) {
    if (a.next === b.next) return byName(a, b);
    if (!a.next) return 1;
    if (!b.next) return -1;
    return a.next < b.next ? -1 : 1;
  };
  return byName;
};

(function () {
  if (typeof document === 'undefined') return;
  // A directory: [data-v2-dir] with items [data-dir-item] (data-text,
  // data-name, data-count, data-next, data-upcoming="0|1") in
  // [data-dir-list]; optional search [data-dir-q], sort buttons
  // [data-dir-sort], switch [data-dir-upcoming], count [data-dir-count]
  // (data-fmt with %d, data-one), empty note [data-dir-empty], view buttons
  // [data-dir-view] for panels [data-dir-panel], and a map [data-dir-map]
  // drawn from the JSON in #<data-pins> when its panel is first shown.
  function initDir(root) {
    var list = root.querySelector('[data-dir-list]');
    var data = Array.prototype.map.call(root.querySelectorAll('[data-dir-item]'), function (el) {
      return {
        el: el, text: el.getAttribute('data-text') || el.textContent, name: el.getAttribute('data-name') || '',
        count: +(el.getAttribute('data-count') || 0), next: el.getAttribute('data-next') || '',
        upcoming: el.getAttribute('data-upcoming') !== '0'
      };
    });
    var q = root.querySelector('[data-dir-q]'), up = root.querySelector('[data-dir-upcoming]');
    var count = root.querySelector('[data-dir-count]'), empty = root.querySelector('[data-dir-empty]');
    function apply() {
      var n = 0;
      data.forEach(function (d) { var ok = V2.dirMatch(d, q ? q.value : '', up && up.checked); d.el.hidden = !ok; if (ok) n++; });
      if (count) count.textContent = n === 1 ? count.getAttribute('data-one') : (count.getAttribute('data-fmt') || '%d').replace('%d', n);
      if (empty) empty.hidden = n > 0;
    }
    if (q) q.addEventListener('input', apply);
    if (up) up.addEventListener('change', apply);
    root.querySelectorAll('[data-dir-sort]').forEach(function (b) {
      b.addEventListener('click', function () {
        root.querySelectorAll('[data-dir-sort]').forEach(function (o) { o.setAttribute('aria-pressed', o === b ? 'true' : 'false'); });
        data.sort(V2.dirCompare(b.getAttribute('data-dir-sort')));
        if (list) data.forEach(function (d) { list.appendChild(d.el); });
      });
    });
    var mapDone = false;
    function showView(v) {
      root.querySelectorAll('[data-dir-view]').forEach(function (o) { o.setAttribute('aria-pressed', o.getAttribute('data-dir-view') === v ? 'true' : 'false'); });
      root.querySelectorAll('[data-dir-panel]').forEach(function (p) { p.hidden = p.getAttribute('data-dir-panel') !== v; });
      if (v === 'map' && !mapDone) { mapDone = true; V2.pinMap(root.querySelector('[data-dir-map]')); }
    }
    root.querySelectorAll('[data-dir-view]').forEach(function (b) {
      b.addEventListener('click', function () { showView(b.getAttribute('data-dir-view')); });
    });
    var panels = root.querySelectorAll('[data-dir-panel]');
    if (!panels.length && root.querySelector('[data-dir-map]')) V2.pinMap(root.querySelector('[data-dir-map]'));
    apply();
  }
  // V2.pinMap draws the pins of #<el.data-pins> ([{lat, lng, …}]) on el:
  // title from data-pin-title (field name), link data-pin-url with {slug},
  // second line data-pin-sub (field name, through data-pin-sub-fmt with %d
  // when set), link text data-open.
  V2.pinMap = function (el) {
    if (!el || typeof L === 'undefined') return;
    var raw = document.getElementById(el.getAttribute('data-pins'));
    var pins = [];
    try { pins = JSON.parse(raw.textContent) || []; } catch (_) { return; }
    if (!pins.length) return;
    if (typeof dansalLeafletCss === 'function') dansalLeafletCss(true);
    var map = L.map(el, { scrollWheelZoom: false, maxZoom: 18 });
    attachTileLayer(map);
    var layer = typeof L.markerClusterGroup === 'function' ? L.markerClusterGroup({ maxClusterRadius: 40 }) : L.layerGroup();
    var tKey = el.getAttribute('data-pin-title'), sKey = el.getAttribute('data-pin-sub');
    var urlTpl = el.getAttribute('data-pin-url') || '', open = el.getAttribute('data-open') || '', subFmt = el.getAttribute('data-pin-sub-fmt');
    if (urlTpl) {
      var safeTpl = false;
      if (/^(\/(?!\/)|\.\/|\.\.\/|#)/.test(urlTpl)) safeTpl = true;
      else {
        try {
          var parsedTpl = new URL(urlTpl, window.location.origin);
          safeTpl = parsedTpl.protocol === 'http:' || parsedTpl.protocol === 'https:';
        } catch (_) { safeTpl = false; }
      }
      if (!safeTpl) urlTpl = '';
    }
    var pts = [];
    pins.forEach(function (p) {
      if (typeof p.lat !== 'number' || typeof p.lng !== 'number') return;
      pts.push([p.lat, p.lng]);
      var m = L.circleMarker([p.lat, p.lng], { radius: 9, weight: 2, color: '#fff', fillColor: p.muted ? '#8C8799' : (el.getAttribute('data-pin-color') || '#1F4E8C'), fillOpacity: 1 });
      m.bindPopup(function () {
        var box = document.createElement('div'); box.className = 'v2-pop-card';
        var t = document.createElement('strong'); t.textContent = p[tKey] || ''; box.appendChild(t);
        if (sKey && p[sKey] !== undefined && p[sKey] !== '') { var s = document.createElement('span'); s.textContent = subFmt ? subFmt.replace('%d', p[sKey]) : String(p[sKey]); box.appendChild(s); }
        if (urlTpl && p.slug) { var a = document.createElement('a'); a.href = urlTpl.replace('{slug}', encodeURIComponent(p.slug)); a.textContent = open + ' →'; box.appendChild(a); }
        return box;
      }, { className: 'v2-popup', maxWidth: 280 });
      layer.addLayer(m);
    });
    map.addLayer(layer);
    if (pts.length === 1) map.setView(pts[0], 11);
    else map.fitBounds(pts, { padding: [30, 30], maxZoom: 9 });
  };
  document.addEventListener('DOMContentLoaded', function () {
    // Year timeline bars (#2322): position from data-s / data-d / data-n.
    document.querySelectorAll('[data-fest-bar]').forEach(function (b) {
      var n = +b.getAttribute('data-n') || 365;
      b.style.setProperty('--s', (100 * (+b.getAttribute('data-s') || 0) / n) + '%');
      b.style.setProperty('--d', Math.max(100 * (+b.getAttribute('data-d') || 1) / n, 0.8) + '%');
    });
    var past = document.getElementById('v2-fest-past');
    if (past) {
      var showPast = function () { document.querySelectorAll('[data-fest-past]').forEach(function (r) { r.hidden = !past.checked; }); };
      past.addEventListener('change', showPast);
      showPast();
    }
    document.querySelectorAll('[data-v2-dir]').forEach(initDir);
    // A single place (venue page #2326): [data-v2-point] with data-lat/-lng.
    document.querySelectorAll('[data-v2-point]').forEach(function (el) {
      var lat = parseFloat(el.getAttribute('data-lat')), lng = parseFloat(el.getAttribute('data-lng'));
      if (isNaN(lat) || isNaN(lng) || typeof L === 'undefined') return;
      if (typeof dansalLeafletCss === 'function') dansalLeafletCss();
      var map = L.map(el, { scrollWheelZoom: false, maxZoom: 18 }).setView([lat, lng], 15);
      attachTileLayer(map);
      L.circleMarker([lat, lng], { radius: 10, weight: 3, color: '#1B2340', fillColor: '#F2A93B', fillOpacity: 1, keyboard: false }).addTo(map);
    });
  });
})();

// ── Venue maps on profile pages (#2343, #2344, #2353) ───────────────────
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('DOMContentLoaded', function () {
    document.querySelectorAll('[data-v2-pinmap]').forEach(function (el) { V2.pinMap(el); });
  });
})();

// ── Town quick filters (#2344): rows carry data-quick tokens ─────────────
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('change', function (e) {
    var t = e.target;
    if (t instanceof HTMLInputElement && t.hasAttribute('data-v2-submit') && t.form) t.form.submit();
  });
  document.addEventListener('click', function (e) {
    var b = e.target instanceof Element && e.target.closest('[data-v2-quick]');
    if (!b) return;
    var root = b.closest('[data-v2-quick-root]');
    if (!root) return;
    var want = b.getAttribute('data-v2-quick'), n = 0;
    root.querySelectorAll('[data-v2-quick]').forEach(function (x) { x.setAttribute('aria-pressed', x === b ? 'true' : 'false'); });
    root.querySelectorAll('tr.v2-row').forEach(function (r) {
      var ok = !want || (' ' + (r.getAttribute('data-quick') || '') + ' ').indexOf(' ' + want + ' ') !== -1;
      r.hidden = !ok;
      if (ok) n++;
    });
    var empty = root.querySelector('[data-v2-quick-empty]');
    if (empty) empty.hidden = n > 0;
  });
})();

// ── Series dates (#2359): hide past dates unless asked ──────────────────
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('DOMContentLoaded', function () {
    var root = document.querySelector('[data-v2-series]');
    if (!root) return;
    var box = root.querySelector('[data-series-past]'), now = Date.now();
    var rows = root.querySelectorAll('[data-start]');
    function apply() {
      rows.forEach(function (r) { r.hidden = new Date(r.getAttribute('data-start')).getTime() < now && !box.checked; });
    }
    if (box) { box.addEventListener('change', apply); apply(); }
  });
})();

// ── Help (#2350): search over the topics, open the one a link points to ──
(function () {
  if (typeof document === 'undefined') return;
  function openHash() {
    var id = decodeURIComponent(location.hash.slice(1));
    var el = id && document.getElementById(id);
    if (el && el.matches('details[data-help-topic]')) el.open = true;
  }
  window.addEventListener('hashchange', openHash);
  document.addEventListener('DOMContentLoaded', function () {
    var root = document.querySelector('[data-v2-help]');
    if (!root) return;
    openHash();
    var q = root.querySelector('[data-help-q]'), empty = root.querySelector('[data-help-empty]');
    var topics = Array.prototype.slice.call(root.querySelectorAll('[data-help-topic]'));
    if (!q) return;
    q.addEventListener('input', function () {
      var term = q.value, n = 0;
      topics.forEach(function (t) {
        var ok = V2.dirMatch({ text: t.textContent, upcoming: true }, term, false);
        t.hidden = !ok;
        if (ok) { n++; if (term.trim()) t.open = true; }
      });
      if (empty) empty.hidden = n > 0;
    });
  });
})();

// ── Small helpers: reload button (offline #2354), QR codes (booking #2357) ─
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('click', function (e) {
    if (e.target instanceof Element && e.target.closest('[data-v2-reload]')) location.reload();
  });
  document.addEventListener('DOMContentLoaded', function () {
    document.querySelectorAll('[data-v2-qr]').forEach(function (el) {
      if (typeof QRCode === 'undefined') return;
      new QRCode(el, { text: el.getAttribute('data-v2-qr'), width: 220, height: 220, correctLevel: QRCode.CorrectLevel.M });
    });
  });
})();

if (typeof module !== 'undefined' && module.exports) module.exports = V2;

// ── Bulletin board (#2288) ──────────────────────────────────────────────
(function () {
  if (typeof document === 'undefined') return;
  document.addEventListener('DOMContentLoaded', function () {
    var board = document.querySelector('.v2-board');
    if (!board) return;
    var posts = board.querySelectorAll('.v2-post'), empty = document.getElementById('v2-board-empty');
    var st = { cat: '', dir: '' };
    function apply() {
      var shown = 0;
      Array.prototype.forEach.call(posts, function (p) {
        var ok = (!st.cat || p.getAttribute('data-cat') === st.cat) && (!st.dir || p.getAttribute('data-dir') === st.dir);
        p.hidden = !ok;
        if (ok) shown++;
      });
      if (posts.length) empty.hidden = shown > 0;
    }
    function group(attr, key) {
      board.querySelectorAll('[' + attr + ']').forEach(function (b) {
        b.addEventListener('click', function () {
          st[key] = b.getAttribute(attr);
          board.querySelectorAll('[' + attr + ']').forEach(function (o) { o.setAttribute('aria-pressed', o === b ? 'true' : 'false'); });
          apply();
        });
      });
    }
    group('data-bcat', 'cat');
    group('data-bdir', 'dir');

    // One-time form tokens are fetched when a form is first used (#1486)
    // and kept fresh afterwards, as on the v1 board.
    function token(form) {
      var ti = form.querySelector('input[name="_form_token"]');
      if (!ti || ti.value || ti.dataset.loading) return;
      ti.dataset.loading = '1';
      fetch('/api-internal/refresh-form-token', { credentials: 'same-origin' })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (d) {
          if (d && d.token) ti.value = d.token;
          if (typeof keepFormTokensFresh === 'function') keepFormTokensFresh([ti]);
        })
        .catch(function () {})
        .then(function () { delete ti.dataset.loading; });
    }
    document.querySelectorAll('.v2-board form').forEach(function (f) {
      f.addEventListener('focusin', function () { token(f); });
    });
    // Email or Telegram: the other field is hidden, and data-disable-hidden
    // (base.js) switches it off so it is neither checked nor sent.
    function way(form, w) {
      form.querySelectorAll('[data-way]').forEach(function (el) { el.hidden = el.getAttribute('data-way') !== w; });
    }
    board.addEventListener('click', function (e) {
      var b = e.target instanceof Element && e.target.closest('[data-reply]');
      if (!b) return;
      var f = document.getElementById('bgc-cf-' + b.getAttribute('data-reply'));
      if (!f) return;
      f.hidden = !f.hidden;
      b.setAttribute('aria-expanded', f.hidden ? 'false' : 'true');
      if (!f.hidden) { token(f); var first = f.querySelector('input:not([type=hidden]):not([type=radio]):not(:disabled), textarea'); if (first) first.focus(); }
    });
    board.addEventListener('change', function (e) {
      var t = e.target;
      if (!(t instanceof Element)) return;
      if (t.matches('[data-reply-way]')) way(t.form, t.value);
      if (t.matches('[data-post-tg]')) way(t.form, t.checked ? 'telegram' : 'email');
    });
    // A page restored from history keeps checked boxes without a change event.
    window.addEventListener('pageshow', function () {
      board.querySelectorAll('[data-reply-way]:checked').forEach(function (r) { way(r.form, r.value); });
      board.querySelectorAll('[data-post-tg]').forEach(function (c) { way(c.form, c.checked ? 'telegram' : 'email'); });
    });
  });
})();

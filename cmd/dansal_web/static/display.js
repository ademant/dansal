// Display mode for screens (#2035): rotates through the events embedded in
// #display-data (or pages through them as a list), refreshes them from
// data-feed every 10 minutes and reloads the whole page every 4 hours, so a
// screen left on picks up changes and new releases.
(function () {
  'use strict';
  var stage = document.getElementById('display-stage');
  var dataEl = document.getElementById('display-data');
  if (!stage || !dataEl) return;
  var mode = stage.getAttribute('data-mode');
  if (mode !== 'list' && mode !== 'timetable') mode = 'rotate';
  var raw = null;
  try { raw = JSON.parse(dataEl.textContent); } catch (e) { raw = null; }
  // mode=timetable (#2104) gets {title, days}; the others a list of events.
  var tt = mode === 'timetable' ? (raw && raw.days ? raw : { days: [] }) : null;
  var items = tt ? [] : (Array.isArray(raw) ? raw : []);
  var seconds = Math.max(5, parseInt(stage.getAttribute('data-seconds'), 10) || 20);
  var feed = stage.getAttribute('data-feed');
  var msgCancelled = stage.getAttribute('data-msg-cancelled') || '';
  var msgNone = stage.getAttribute('data-msg-none') || '';
  var pos = 0;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }
  function qr(url, cls) {
    var box = el('div', cls || 'd-qr');
    if (window.QRCode && url) {
      new QRCode(box, { text: url, width: 256, height: 256, correctLevel: QRCode.CorrectLevel.M });
    }
    return box;
  }
  function tagList(it) {
    var w = el('div', 'd-tags');
    (it.tags || []).forEach(function (t) {
      var b = el('span', 'd-tag', (t.emoji ? t.emoji + ' ' : '') + t.name);
      if (/^#[0-9a-fA-F]{3}([0-9a-fA-F]{3})?$/.test(t.color || '')) b.style.setProperty('--tag', t.color);
      w.appendChild(b);
    });
    return w;
  }
  function slide(it) {
    var s = el('article', 'd-slide' + (it.cancelled ? ' is-cancelled' : ''));
    var fig = el('div', 'd-img');
    var img = el('img');
    img.alt = '';
    img.decoding = 'async';
    img.src = it.image;
    fig.appendChild(img);
    if (it.cancelled) fig.appendChild(el('span', 'd-cancel', msgCancelled));
    var body = el('div', 'd-body');
    body.appendChild(el('p', 'd-when', it.day + ' · ' + it.time));
    body.appendChild(el('h1', 'd-title', it.title));
    if (it.venue) body.appendChild(el('p', 'd-venue', '📍 ' + it.venue));
    if (it.musicians) body.appendChild(el('p', 'd-people', '🎻 ' + it.musicians));
    if (it.instructors) body.appendChild(el('p', 'd-people', '🎓 ' + it.instructors));
    if (it.tags && it.tags.length) body.appendChild(tagList(it));
    if (it.description) body.appendChild(el('p', 'd-desc', it.description));
    body.appendChild(qr(it.url));
    s.appendChild(fig);
    s.appendChild(body);
    return s;
  }
  function row(it) {
    var r = el('div', 'd-row' + (it.cancelled ? ' is-cancelled' : ''));
    var d = el('div', 'd-date');
    d.appendChild(el('div', '', it.day));
    d.appendChild(el('div', '', it.cancelled ? msgCancelled : it.time));
    var t = el('div', '');
    t.appendChild(el('h2', 'd-title', it.title));
    if (it.venue) t.appendChild(el('p', 'd-venue', '📍 ' + it.venue));
    var people = [];
    if (it.musicians) people.push('🎻 ' + it.musicians);
    if (it.instructors) people.push('🎓 ' + it.instructors);
    if (people.length) t.appendChild(el('p', 'd-people', people.join(' · ')));
    r.appendChild(d);
    r.appendChild(t);
    r.appendChild(qr(it.url));
    return r;
  }
  function pageSize() { return window.innerHeight > window.innerWidth ? 8 : 5; }
  function preload(it) { if (it && it.image) { var i = new Image(); i.src = it.image; } }

  // The description fills what the slide has left: clamp it to the whole
  // lines that fit, so the ellipsis lands at the end of a line (#2105).
  function clampDesc() {
    var d = stage.querySelector('.d-desc');
    if (!d) return;
    d.style.webkitLineClamp = 'none';
    var lh = parseFloat(getComputedStyle(d).lineHeight) || 1;
    var lines = Math.floor(d.clientHeight / lh);
    if (lines < 1) { d.hidden = true; return; }
    d.style.webkitLineClamp = String(lines);
  }

  // Page bars (#2100): one per page from two pages on; the current one
  // fills over the page's time.
  var pagesEl = document.getElementById('d-pages');
  function bars(count, current) {
    if (!pagesEl) return;
    pagesEl.replaceChildren();
    pagesEl.hidden = count < 2;
    if (count < 2) return;
    pagesEl.style.setProperty('--d-secs', seconds + 's');
    for (var i = 0; i < count; i++) {
      var b = el('span', 'd-bar' + (i === current ? ' is-current' : ''));
      if (i === current) b.appendChild(el('i'));
      pagesEl.appendChild(b);
    }
  }

  // ── timetable mode (#2104) ──────────────────────────────────────────
  var headDay = document.getElementById('d-head-day');
  function pct(v) { return (v * 100).toFixed(3) + '%'; }
  function ttState(e, now) { return e.end_at <= now ? ' is-past' : (e.start_at <= now ? ' is-now' : ''); }
  function ttLastEnd(day) {
    var end = 0;
    day.columns.forEach(function (c) { c.entries.forEach(function (e) { end = Math.max(end, e.end_at); }); });
    return end;
  }
  function ttGrid(day, now) {
    var wrap = el('div', 'd-tt');
    var heads = el('div', 'd-tt-heads');
    day.columns.forEach(function (c) { heads.appendChild(el('div', 'd-tt-head', c.label)); });
    wrap.appendChild(heads);
    var body = el('div', 'd-tt-body');
    var axis = el('div', 'd-tt-axis');
    (day.marks || []).forEach(function (m) {
      var mk = el('span', 'd-tt-mark', m.label);
      mk.style.top = pct(m.top);
      axis.appendChild(mk);
    });
    body.appendChild(axis);
    var cols = el('div', 'd-tt-cols');
    day.columns.forEach(function (c) {
      var col = el('div', 'd-tt-col');
      (day.marks || []).forEach(function (m) {
        var ln = el('div', 'd-tt-line');
        ln.style.top = pct(m.top);
        col.appendChild(ln);
      });
      c.entries.forEach(function (e) {
        var box = el('div', 'd-tt-e' + (e.kind ? ' k-' + e.kind : '') + ttState(e, now));
        box.style.top = pct(e.top);
        box.style.height = pct(e.height);
        box.style.left = pct(e.left);
        box.style.width = pct(e.width);
        box.appendChild(el('span', 't', e.start + '–' + e.end));
        box.appendChild(el('b', '', e.title));
        if (e.who) box.appendChild(el('span', 'w', e.who));
        col.appendChild(box);
      });
      cols.appendChild(col);
    });
    if (now >= day.start_at && now < day.end_at) {
      var line = el('div', 'd-tt-now');
      line.style.top = pct((now - day.start_at) / (day.end_at - day.start_at));
      cols.appendChild(line);
    }
    body.appendChild(cols);
    wrap.appendChild(body);
    return wrap;
  }
  function ttList(day, now) {
    var list = el('div', 'd-tt-list');
    day.columns[0].entries.forEach(function (e) {
      var r = el('div', 'd-tt-row' + (e.kind ? ' k-' + e.kind : '') + ttState(e, now));
      r.appendChild(el('span', 't', e.start + '–' + e.end));
      var t = el('div', '');
      t.appendChild(el('b', '', e.title));
      var sub = [e.who, e.room].filter(Boolean).join(' · ');
      if (sub) t.appendChild(el('span', 'w', sub));
      r.appendChild(t);
      list.appendChild(r);
    });
    return list;
  }
  // Scroll a long list so the running (or next) slot is at the top.
  function ttScroll() {
    var list = stage.querySelector('.d-tt-list');
    if (!list) return;
    var first = list.querySelector('.d-tt-row:not(.is-past)');
    list.scrollTop = first ? first.offsetTop - list.offsetTop : list.scrollHeight;
  }
  function showTimetable() {
    var now = Date.now() / 1000;
    var days = tt.days.filter(function (d) { return ttLastEnd(d) > now; });
    if (!days.length) {
      bars(0, 0);
      if (headDay) headDay.textContent = '';
      stage.appendChild(el('p', 'd-empty', msgNone));
      return;
    }
    if (pos >= days.length) pos = 0;
    var day = days[pos];
    if (headDay) headDay.textContent = '· ' + day.label;
    stage.appendChild(day.columns.length > 1 ? ttGrid(day, now) : ttList(day, now));
    ttScroll();
    bars(days.length, pos);
    pos++;
  }

  function show() {
    stage.replaceChildren();
    if (tt) { showTimetable(); return; }
    if (!items.length) { bars(0, 0); stage.appendChild(el('p', 'd-empty', msgNone)); return; }
    if (mode === 'list') {
      var n = pageSize();
      if (pos >= items.length) pos = 0;
      var list = el('div', 'd-list');
      items.slice(pos, pos + n).forEach(function (it) { list.appendChild(row(it)); });
      stage.appendChild(list);
      bars(Math.ceil(items.length / n), Math.floor(pos / n));
      pos += n;
    } else {
      if (pos >= items.length) pos = 0;
      stage.appendChild(slide(items[pos]));
      clampDesc();
      pos++;
      preload(items[pos % items.length]);
    }
  }

  function refresh() {
    if (!feed) return;
    fetch(feed, { headers: { Accept: 'application/json' }, cache: 'no-store' })
      .then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); })
      .then(function (d) {
        if (tt) { if (d && Array.isArray(d.days)) tt = d; return; }
        if (Array.isArray(d)) { items = d; if (pos > items.length) pos = 0; }
      })
      .catch(function () { /* keep showing the last set */ });
  }

  var clock = document.getElementById('d-clock');
  function tick() {
    if (clock) clock.textContent = new Date().toLocaleTimeString(document.documentElement.lang || undefined, { hour: '2-digit', minute: '2-digit' });
  }

  var cursorTimer = null;
  function wake() {
    document.body.classList.remove('hide-cursor');
    clearTimeout(cursorTimer);
    cursorTimer = setTimeout(function () { document.body.classList.add('hide-cursor'); }, 3000);
  }

  // #2129: full screen on a click/tap of the button, a double-click or
  // double-tap on the stage, or the f key. Browsers only allow it after a
  // user action; screens nobody touches use kiosk mode or the installed
  // /display app (its manifest asks for full screen) instead.
  var fsBtn = document.getElementById('d-fs');
  var root = document.documentElement;
  function fsActive() { return !!(document.fullscreenElement || document.webkitFullscreenElement); }
  function toggleFullscreen() {
    var p;
    if (fsActive()) {
      p = (document.exitFullscreen || document.webkitExitFullscreen).call(document);
    } else {
      var req = root.requestFullscreen || root.webkitRequestFullscreen;
      if (!req) return;
      p = req.call(root);
    }
    if (p && p.catch) p.catch(function () {});
  }
  function fsLabel() {
    var on = fsActive();
    var label = fsBtn.getAttribute(on ? 'data-label-exit' : 'data-label-enter');
    fsBtn.textContent = on ? '\u2715' : '\u26F6';
    fsBtn.setAttribute('aria-label', label);
    fsBtn.title = label;
  }
  if (fsBtn && (document.fullscreenEnabled || document.webkitFullscreenEnabled)) {
    fsBtn.hidden = false;
    fsLabel();
    fsBtn.addEventListener('click', function (ev) { ev.stopPropagation(); toggleFullscreen(); });
    document.addEventListener('fullscreenchange', fsLabel);
    document.addEventListener('webkitfullscreenchange', fsLabel);
    stage.addEventListener('dblclick', toggleFullscreen);
    document.addEventListener('keydown', function (ev) {
      if ((ev.key === 'f' || ev.key === 'F') && !ev.ctrlKey && !ev.metaKey && !ev.altKey) toggleFullscreen();
    });
  }

  show();
  tick();
  wake();
  setInterval(show, seconds * 1000);
  setInterval(tick, 15000);
  setInterval(refresh, 10 * 60 * 1000);
  setTimeout(function () { location.reload(); }, 4 * 60 * 60 * 1000);
  document.addEventListener('mousemove', wake);
  document.addEventListener('pointerdown', wake); // #2129: a tap shows the button again
  window.addEventListener('resize', clampDesc);
})();

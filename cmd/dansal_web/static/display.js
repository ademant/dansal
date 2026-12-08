// Display mode for screens (#2035): rotates through the events embedded in
// #display-data (or pages through them as a list), refreshes them from
// data-feed every 10 minutes and reloads the whole page every 4 hours, so a
// screen left on picks up changes and new releases.
(function () {
  'use strict';
  var stage = document.getElementById('display-stage');
  var dataEl = document.getElementById('display-data');
  if (!stage || !dataEl) return;
  var items = [];
  try { items = JSON.parse(dataEl.textContent) || []; } catch (e) { items = []; }
  var mode = stage.getAttribute('data-mode') === 'list' ? 'list' : 'rotate';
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
    if (it.tags && it.tags.length) body.appendChild(tagList(it));
    if (it.excerpt) body.appendChild(el('p', 'd-excerpt', it.excerpt));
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
    r.appendChild(d);
    r.appendChild(t);
    r.appendChild(qr(it.url));
    return r;
  }
  function pageSize() { return window.innerHeight > window.innerWidth ? 8 : 5; }
  function preload(it) { if (it && it.image) { var i = new Image(); i.src = it.image; } }

  function show() {
    stage.replaceChildren();
    if (!items.length) { stage.appendChild(el('p', 'd-empty', msgNone)); return; }
    if (mode === 'list') {
      var n = pageSize();
      if (pos >= items.length) pos = 0;
      var list = el('div', 'd-list');
      items.slice(pos, pos + n).forEach(function (it) { list.appendChild(row(it)); });
      stage.appendChild(list);
      pos += n;
    } else {
      if (pos >= items.length) pos = 0;
      stage.appendChild(slide(items[pos]));
      pos++;
      preload(items[pos % items.length]);
    }
  }

  function refresh() {
    if (!feed) return;
    fetch(feed, { headers: { Accept: 'application/json' }, cache: 'no-store' })
      .then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); })
      .then(function (d) { if (Array.isArray(d)) { items = d; if (pos > items.length) pos = 0; } })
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

  show();
  tick();
  wake();
  setInterval(show, seconds * 1000);
  setInterval(tick, 15000);
  setInterval(refresh, 10 * 60 * 1000);
  setTimeout(function () { location.reload(); }, 4 * 60 * 60 * 1000);
  document.addEventListener('mousemove', wake);
})();

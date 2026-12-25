/* v2 admin frame (#2368): the side menu as a drawer on phones. The button
   toggles html.v2a-open; Escape, a click outside the menu, or following a
   link closes it and returns focus to the button. */
(function(){
  var btn=document.getElementById('v2a-menu-btn'), side=document.getElementById('v2a-side'), html=document.documentElement;
  if(!btn||!side)return;
  function set(open){
    html.classList.toggle('v2a-open',open);
    btn.setAttribute('aria-expanded',open?'true':'false');
    if(open){var a=side.querySelector('a');if(a)a.focus();}
  }
  btn.addEventListener('click',function(){set(!html.classList.contains('v2a-open'));});
  document.addEventListener('keydown',function(e){if(e.key==='Escape'&&html.classList.contains('v2a-open')){set(false);btn.focus();}});
  document.addEventListener('click',function(e){if(html.classList.contains('v2a-open')&&!side.contains(e.target)&&!btn.contains(e.target))set(false);});
})();

/* List pattern on phones (#2373): copy each column header into its cells'
   data-label so the CSS can show rows as cards. Only simple tables: one
   header row, no colspan, every body row as wide as the header. */
(function(){
  document.querySelectorAll('main table.event-table,main table.plain-table,main table[data-sortable]').forEach(function(t){
    if(!t.tHead||t.tHead.rows.length!==1||t.querySelector('[colspan]'))return;
    var labels=[].map.call(t.tHead.rows[0].cells,function(th){return th.textContent.trim();});
    var rows=[].slice.call(t.tBodies.length?t.tBodies[0].rows:[]);
    if(rows.some(function(tr){return tr.cells.length!==labels.length;}))return;
    rows.forEach(function(tr){[].forEach.call(tr.cells,function(td,i){if(labels[i]&&!td.hasAttribute('data-label'))td.setAttribute('data-label',labels[i]);});});
    t.classList.add('v2a-cards');
  });
})();

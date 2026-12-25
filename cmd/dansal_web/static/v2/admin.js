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

// The phone inbox for the portfolio's dead drop. Same origin as the API, so nothing
// crosses sites; the key lives only in this phone's localStorage.
(() => {
  const KEY = 'dead-drop-inbox-key';
  const API = './admin/drops';
  const $ = (s) => document.querySelector(s);
  const unlock = $('#unlock'), inbox = $('#inbox'), list = $('#list'), status = $('#status');

  const ago = (unix) => {
    const s = Math.max(0, Math.round(Date.now() / 1000 - unix));
    if (s < 60) return 'just now';
    if (s < 3600) return `${Math.round(s / 60)} min ago`;
    if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
    return `${Math.floor(s / 86400)} d ago`;
  };
  const at = (unix) => {
    const d = new Date(unix * 1000), t = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    return d.toDateString() === new Date().toDateString() ? t : `${t} tomorrow`;
  };
  const LABEL = { unread: 'unread', read: 'read, no reply yet', replied: 'replied, waiting to be collected', collected: 'reply collected' };

  async function api(path, opts = {}) {
    const res = await fetch(path, {
      ...opts,
      cache: 'no-store',
      headers: { Authorization: `Bearer ${localStorage.getItem(KEY) || ''}`, ...(opts.body ? { 'Content-Type': 'application/json' } : {}) },
    });
    const data = await res.json().catch(() => ({}));
    if (res.status === 401) { showUnlock('That key does not open this inbox.'); throw new Error('locked'); }
    if (!res.ok) throw new Error(data.error || `the server answered ${res.status}`);
    return data;
  }

  function showUnlock(msg = '') {
    localStorage.removeItem(KEY);
    inbox.hidden = true; $('#refresh').hidden = true; unlock.hidden = false;
    $('#unlock-error').textContent = msg;
    $('#key').focus();
  }

  async function load() {
    status.textContent = 'Loading...';
    let drops;
    try {
      ({ drops } = await api(API));
    } catch (e) {
      if (e.message !== 'locked') status.textContent = `Could not load: ${e.message}.`;
      return;
    }
    unlock.hidden = true; inbox.hidden = false; $('#refresh').hidden = false;
    list.textContent = '';
    const order = { unread: 0, read: 1, replied: 2, collected: 3 };
    drops.sort((a, b) => order[a.state] - order[b.state] || b.created_at - a.created_at);
    const unread = drops.filter((d) => d.state === 'unread').length;
    status.textContent = drops.length ? `${unread} unread, ${drops.length} in all.` : 'The drop is empty.';
    for (const d of drops) list.append(item(d));
  }

  function item(d) {
    const li = $('#item').content.firstElementChild.cloneNode(true);
    li.dataset.state = d.state;
    li.querySelector('.state').textContent = `#${d.id} ${LABEL[d.state] || d.state}`;
    li.querySelector('.when').textContent = `${ago(d.created_at)}${d.chars ? `, ${d.chars} characters` : ''}`;
    const read = li.querySelector('.read'), text = li.querySelector('.text'), note = li.querySelector('.note'), keep = li.querySelector('.keep');
    const form = li.querySelector('.reply'), area = form.querySelector('textarea');
    form.querySelector('label').htmlFor = area.id = `reply-${d.id}`;
    // Text is kept only 10 minutes after the first read; a reply can be left once a message is read.
    read.hidden = !d.chars;
    form.hidden = d.state !== 'read';
    if (d.state === 'read' && !d.chars) { note.hidden = false; note.textContent = 'The text is gone now. You can still reply.'; }
    if (d.kept_until && d.chars) { note.hidden = false; note.textContent = `Kept until ${at(d.kept_until)}, then deleted.`; }
    const showKept = (until) => { keep.hidden = true; note.hidden = false; note.textContent = `Kept until ${at(until)}, then deleted.`; };

    read.addEventListener('click', async () => {
      read.disabled = true;
      try {
        const { message, deleted_at: gone } = await api(`${API}/${d.id}/read`, { method: 'POST' });
        text.textContent = message; text.hidden = false; read.hidden = true;
        note.hidden = false;
        if (d.kept_until) note.textContent = `Kept until ${at(gone)}, then deleted.`;
        else { note.textContent = `Deleted from the server at ${at(gone)}, 10 minutes after you first read it.`; keep.hidden = false; }
        if (d.state === 'unread' || d.state === 'read') form.hidden = false;
      } catch (e) {
        read.disabled = false;
        if (e.message !== 'locked') { note.hidden = false; note.textContent = e.message; }
      }
    });
    keep.addEventListener('click', async () => {
      keep.disabled = true;
      try {
        const { kept_until: until } = await api(`${API}/${d.id}/keep`, { method: 'POST' });
        d.kept_until = until;
        showKept(until);
      } catch (e) {
        keep.disabled = false;
        if (e.message !== 'locked') { note.hidden = false; note.textContent = e.message; }
      }
    });
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      const btn = form.querySelector('button');
      btn.disabled = true;
      try {
        await api(`${API}/${d.id}/reply`, { method: 'POST', body: JSON.stringify({ reply: area.value }) });
        note.hidden = false; note.textContent = 'Reply saved. The sender reads it with their ticket, once.';
        form.hidden = true; keep.hidden = true;
        li.dataset.state = 'replied';
        li.querySelector('.state').textContent = `#${d.id} ${LABEL.replied}`;
      } catch (err) {
        btn.disabled = false;
        if (err.message !== 'locked') { note.hidden = false; note.textContent = err.message; }
      }
    });
    return li;
  }

  unlock.addEventListener('submit', (e) => {
    e.preventDefault();
    localStorage.setItem(KEY, $('#key').value.trim());
    $('#key').value = '';
    load();
  });
  $('#refresh').addEventListener('click', load);
  $('#forget').addEventListener('click', () => showUnlock('This phone no longer has the key.'));
  document.addEventListener('visibilitychange', () => { if (!document.hidden && localStorage.getItem(KEY)) load(); });

  // A pairing link from the laptop (deploy/drop.sh pair): trade its one-time code for the
  // key, then drop the code from the address bar.
  async function pair(code) {
    history.replaceState(null, '', location.pathname);
    status.textContent = '';
    try {
      const res = await fetch('./inbox/pair', {
        method: 'POST', cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || `the server answered ${res.status}`);
      localStorage.setItem(KEY, data.key);
      load();
    } catch (e) {
      if (localStorage.getItem(KEY)) load();
      else showUnlock(`${e.message[0].toUpperCase()}${e.message.slice(1)}. Run deploy/drop.sh pair on the laptop for a new link.`);
    }
  }

  const code = (location.hash.match(/^#pair=([a-z2-7]{26})$/i) || [])[1];
  if (code) pair(code);
  else if (localStorage.getItem(KEY)) load();
  else showUnlock();
})();

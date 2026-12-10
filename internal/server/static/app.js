// issuer front end: keyboard navigation, the command palette, quick menus,
// the new-issue dialog, inline property edits and drag to reorder. No build
// step and no dependencies; pages work without it, only slower.
(() => {
  'use strict';
  const boot = JSON.parse(document.getElementById('boot').textContent || '{}');
  const $ = (s, el = document) => el.querySelector(s);
  const $$ = (s, el = document) => [...el.querySelectorAll(s)];

  async function api(method, path, body) {
    const res = await fetch('/api/v1' + path, {
      method,
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': boot.csrf },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || res.status + ' ' + res.statusText);
    return data;
  }

  function toast(msg, bad) {
    $$('.toast').forEach((t) => t.remove());
    const t = document.createElement('div');
    t.className = 'toast' + (bad ? ' bad' : '');
    t.textContent = msg;
    document.body.append(t);
    setTimeout(() => t.remove(), bad ? 6000 : 1800);
  }

  // Reload keeping the scroll position and the selected row.
  function refresh() {
    try {
      sessionStorage.setItem('issuer.restore', JSON.stringify({ path: location.pathname, y: scrollY, key: current() && current().dataset.key }));
    } catch (e) { /* storage may be unavailable */ }
    location.reload();
  }

  async function change(key, patch, quiet) {
    try {
      await api('PATCH', '/issues/' + key + '/', patch);
      if (!quiet) refresh();
      return true;
    } catch (e) {
      toast(e.message, true);
      return false;
    }
  }

  // ---- rows and selection ----
  const rows = () => $$('.issue[data-key]').filter((r) => !r.dataset.single && !r.closest('.compact'));
  const single = () => $('.issue[data-single]');
  let cur = null;
  function current() { return single() || cur; }
  function select(row, scroll) {
    if (cur) cur.classList.remove('cur');
    cur = row;
    if (!row) return;
    row.classList.add('cur');
    if (scroll) row.scrollIntoView({ block: 'nearest' });
  }
  function step(d) {
    const rs = rows();
    if (!rs.length) return;
    const i = rs.indexOf(cur);
    select(rs[Math.max(0, Math.min(rs.length - 1, i < 0 ? 0 : i + d))], true);
  }
  document.addEventListener('mousemove', (e) => {
    const r = e.target.closest && e.target.closest('.issue[data-key]');
    if (r && r !== cur && !r.dataset.single && !r.closest('.compact')) select(r);
  });

  // ---- generic picker (status, priority, assignee) ----
  const menu = $('#menu'), menuQ = $('#menu-q'), menuList = $('#menu-list');
  let menuItems = [], menuIdx = 0, menuPick = null, menuFree = null;
  function drawMenu() {
    let q = menuQ.value.trim().toLowerCase();
    // Items marked neg (hide a tag) show only when the query starts with "-".
    const neg = q.startsWith('-');
    if (neg && menuItems.some((it) => it.neg)) q = q.slice(1);
    const shown = menuItems.filter((it) => (menuItems.some((x) => x.neg) ? !!it.neg === neg : true) && (!q || (it.match || it.label).toLowerCase().includes(q)));
    if (menuFree && q && !shown.some((it) => it.label.toLowerCase() === q)) shown.push({ label: menuFree(menuQ.value.trim()), value: menuQ.value.trim(), free: true });
    menuIdx = Math.max(0, Math.min(menuIdx, shown.length - 1));
    menuList.replaceChildren(...shown.map((it, i) => {
      const li = document.createElement('li');
      li.textContent = it.label;
      if (i === menuIdx) li.className = 'cur';
      li.addEventListener('click', () => { menu.close(); menuPick(it.value); });
      return li;
    }));
    menuList._shown = shown;
  }
  function pick(placeholder, items, onPick, free) {
    menuItems = items; menuPick = onPick; menuFree = free || null; menuIdx = 0;
    menuQ.value = ''; menuQ.placeholder = placeholder;
    drawMenu();
    menu.showModal();
  }
  menuQ.addEventListener('input', () => { menuIdx = 0; drawMenu(); });
  menuQ.addEventListener('keydown', (e) => {
    const shown = menuList._shown || [];
    if (e.key === 'ArrowDown') { menuIdx++; drawMenu(); e.preventDefault(); }
    else if (e.key === 'ArrowUp') { menuIdx--; drawMenu(); e.preventDefault(); }
    else if (e.key === 'Enter') { e.preventDefault(); if (shown[menuIdx]) { menu.close(); menuPick(shown[menuIdx].value); } }
  });

  const userLabel = (u) => (u.name && u.name !== u.email.split('@')[0] ? u.name + ' · ' : '') + u.email;
  const actions = {
    status(row) {
      pick('Set status…', boot.statuses.map((s) => ({ label: boot.statusNames[s], value: s })), (v) => change(row.dataset.key, { status: v }));
    },
    priority(row) {
      pick('Set priority…', boot.priorities.map((p, i) => ({ label: p, value: i })), (v) => change(row.dataset.key, { priority: v }));
    },
    assign(row) {
      pick('Assign to…', [{ label: 'Unassigned', value: '' }].concat(boot.users.map((u) => ({ label: userLabel(u), value: u.email }))), (v) => change(row.dataset.key, { assignee: v }));
    },
    // Toggle a tag on the issue: ✓ marks the ones it has.
    label(row) {
      const has = (row.dataset.labels || '').split(',').filter(Boolean);
      projectTags(row.dataset.project).then((ls) => {
        const names = ls.map((l) => l.name);
        has.forEach((h) => { if (!names.includes(h)) names.unshift(h); });
        const items = names.map((n) => ({ label: (has.includes(n) ? '✓ ' : '   ') + n, match: n, value: n }));
        pick('Add or remove a tag…', items,
          (v) => change(row.dataset.key, has.includes(v) ? { remove_labels: [v] } : { add_labels: [v] }),
          (t) => 'Create tag “' + t.toLowerCase() + '”');
      }).catch((err) => toast(err.message, true));
    },
    me(row) { change(row.dataset.key, { assignee: boot.me }); },
    delegate(row) { change(row.dataset.key, { delegate: row.dataset.delegate !== 'true' }); },
  };

  // ---- tags ----
  // Tag colours come from data-tc (the CSP does not allow style attributes).
  for (const el of $$('[data-tc]')) {
    if (/^#[0-9a-f]{6}$/.test(el.dataset.tc)) { el.style.setProperty('--tc', el.dataset.tc); el.classList.add('tc'); }
  }
  function projectTags(key) {
    return api('GET', key ? '/projects/' + encodeURIComponent(key) + '/labels' : '/labels')
      .then((ls) => ls.map((l) => (typeof l === 'string' ? { name: l, open: '' } : l)));
  }
  // The current URL with tag t in list ("tag", "not") or out of both ("").
  function tagURL(t, list) {
    const u = new URL(location.href), q = u.searchParams;
    for (const l of q.getAll('label')) q.append('tag', l);
    q.delete('label');
    for (const k of ['tag', 'not']) {
      const keep = q.getAll(k).filter((v) => v !== t);
      q.delete(k);
      keep.forEach((v) => q.append(k, v));
    }
    if (list) q.append(list, t);
    if (q.getAll('tag').length < 2) q.delete('any');
    return u.pathname + (q.toString() ? '?' + q : '');
  }
  function tagFilter() {
    const m = location.pathname.match(/^\/p\/([^/]+)/);
    projectTags(m && m[1]).then((ls) => {
      const items = ls.map((l) => ({ label: l.name + (l.open !== '' ? '  ·  ' + l.open : ''), match: l.name, value: l.name }))
        .concat(ls.map((l) => ({ label: 'Hide ' + l.name, match: l.name, value: '-' + l.name, neg: true })));
      pick('Filter by tag… (-tag hides one)', items, (v) => {
        location.href = v.startsWith('-') ? tagURL(v.slice(1), 'not') : tagURL(v, 'tag');
      });
    }).catch((err) => toast(err.message, true));
  }
  // ⌥-click on a tag in a list hides that tag instead of filtering on it.
  document.addEventListener('click', (e) => {
    const a = e.target.closest && e.target.closest('.issue a.label');
    if (a && e.altKey) { e.preventDefault(); location.href = tagURL(a.textContent.trim(), 'not'); }
  }, true);
  // Forms that ask before they submit.
  document.addEventListener('submit', (e) => {
    const f = e.target.closest('form[data-confirm]');
    if (f && !window.confirm(f.dataset.confirm)) e.preventDefault();
  });

  // ---- command palette ----
  const pal = $('#palette'), palQ = $('#palette-q'), palList = $('#palette-list');
  let palItems = [], palIdx = 0, palSeq = 0;
  function commands() {
    const c = [
      { label: 'New issue', hint: 'C', run: openNew },
      { label: 'Go to My issues', hint: 'G M', href: '/my' },
      { label: 'Go to Triage', hint: 'G T', href: '/triage' },
      { label: 'Projects', href: '/projects' },
      { label: 'Connect Claude Code', href: '/install' },
      { label: 'Access tokens', href: '/access' },
      { label: 'Keyboard shortcuts', hint: '?', run: () => $('#help').showModal() },
    ];
    for (const p of boot.projects || []) {
      c.push({ label: p.key + ' · ' + p.name + ': active', href: '/p/' + p.key });
      c.push({ label: p.key + ' · ' + p.name + ': backlog', href: '/p/' + p.key + '/backlog' });
      c.push({ label: p.key + ' · ' + p.name + ': board', href: '/p/' + p.key + '/board' });
    }
    return c;
  }
  function drawPal() {
    palIdx = Math.max(0, Math.min(palIdx, palItems.length - 1));
    if (!palItems.length) {
      const li = document.createElement('li');
      li.className = 'none';
      li.textContent = 'Nothing matches.';
      palList.replaceChildren(li);
      return;
    }
    palList.replaceChildren(...palItems.map((it, i) => {
      const li = document.createElement('li');
      if (i === palIdx) li.className = 'cur';
      if (it.status) {
        const st = document.createElement('span');
        st.className = 'st st-' + it.status;
        const k = document.createElement('span');
        k.className = 'key';
        k.textContent = it.key;
        li.append(st, k);
      }
      const t = document.createElement('span');
      t.textContent = it.label;
      li.append(t);
      if (it.hint) {
        const h = document.createElement('span');
        h.className = 'hint2';
        h.textContent = it.hint;
        li.append(h);
      }
      li.addEventListener('click', () => runPal(it));
      return li;
    }));
    const c = $('li.cur', palList);
    if (c) c.scrollIntoView({ block: 'nearest' });
  }
  function runPal(it) {
    pal.close();
    if (it.run) it.run(); else if (it.href) location.href = it.href;
  }
  async function fillPal() {
    const q = palQ.value.trim();
    const seq = ++palSeq;
    const cmds = commands().filter((c) => !q || c.label.toLowerCase().includes(q.toLowerCase()));
    palItems = cmds; palIdx = 0;
    drawPal();
    if (q.length < 2) return;
    try {
      const is = await api('GET', '/issues?limit=12&q=' + encodeURIComponent(q));
      if (seq !== palSeq) return;
      palItems = is.map((i) => ({ label: i.title, key: i.key, status: i.status, href: '/issue/' + i.key }))
        .concat(cmds, [{ label: 'Search all issues for “' + q + '”', href: '/search?q=' + encodeURIComponent(q) }]);
      drawPal();
    } catch (e) { /* keep the commands */ }
  }
  let palTimer = 0;
  palQ.addEventListener('input', () => { clearTimeout(palTimer); palTimer = setTimeout(fillPal, 120); });
  palQ.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') { palIdx++; drawPal(); e.preventDefault(); }
    else if (e.key === 'ArrowUp') { palIdx--; drawPal(); e.preventDefault(); }
    else if (e.key === 'Enter') { e.preventDefault(); if (palItems[palIdx]) runPal(palItems[palIdx]); }
  });
  function openPalette() { palQ.value = ''; fillPal(); pal.showModal(); }

  // ---- new issue ----
  const dlgNew = $('#new'), formNew = $('#new-form');
  function fillUsers(sel, value) {
    for (const u of boot.users || []) {
      const o = document.createElement('option');
      o.value = u.email;
      o.textContent = userLabel(u);
      sel.append(o);
    }
    sel.value = value || '';
  }
  fillUsers(formNew.elements.assignee, '');
  function openNew() {
    if (!(boot.projects || []).length) { location.href = '/projects'; return; }
    $('#new-err').hidden = true;
    // New issues land where the user is looking.
    const g = cur && cur.dataset.status;
    const path = location.pathname;
    formNew.elements.status.value = path === '/triage' ? 'triage' : /\/backlog$/.test(path) ? 'backlog' : g && g !== 'done' && g !== 'canceled' ? g : /^\/p\/[^/]+$/.test(path) ? 'todo' : 'backlog';
    dlgNew.showModal();
    formNew.elements.title.focus();
  }
  formNew.addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = formNew.elements;
    try {
      const i = await api('POST', '/issues', {
        project: f.project.value, title: f.title.value, description: f.description.value, status: f.status.value,
        priority: +f.priority.value, assignee: f.assignee.value, delegate: f.delegate.checked,
        labels: f.labels.value.split(',').map((s) => s.trim()).filter(Boolean),
      });
      formNew.reset();
      dlgNew.close();
      if (single() || !rows().length || !location.pathname.includes('/p/' + i.project)) location.href = '/issue/' + i.key;
      else refresh();
    } catch (err) {
      $('#new-err').textContent = err.message;
      $('#new-err').hidden = false;
    }
  });

  // ---- issue page properties ----
  for (const el of $$('.props [data-field]')) {
    const row = el.closest('.issue') || single();
    if (el.dataset.field === 'assignee') fillUsers(el, el.dataset.value);
    el.addEventListener('change', async () => {
      const key = row.dataset.key, f = el.dataset.field, v = el.value.trim();
      const list = (s) => s.split(',').map((x) => x.trim()).filter(Boolean);
      if (f === 'blocked_by') {
        const was = list(el.dataset.value || '').map((x) => x.toUpperCase()), now = list(v).map((x) => x.toUpperCase());
        try {
          for (const b of now.filter((x) => !was.includes(x))) await api('POST', '/issues/' + key + '/blocks', { blocked_by: b });
          for (const b of was.filter((x) => !now.includes(x))) await api('POST', '/issues/' + key + '/blocks', { blocked_by: b, remove: true });
          refresh();
        } catch (e) { toast(e.message, true); }
        return;
      }
      const patch = {};
      if (f === 'priority') patch.priority = +v;
      else if (f === 'delegate') patch.delegate = el.checked;
      else if (f === 'estimate') patch.estimate = v === '' ? -1 : +v;
      else if (f === 'labels') patch.labels = list(v);
      else patch[f] = v;
      change(key, patch);
    });
  }

  // ---- delete, after asking ----
  const del = $('#del');
  let delRow = null;
  function askDelete(row) {
    delRow = row;
    $('#del-key').textContent = row.dataset.key;
    const t = row.querySelector('.title, .issuetitle') || $('.issuetitle');
    $('#del-title').textContent = t ? t.textContent.trim() : '';
    $('#del-agent').textContent = row.dataset.ref ? ' It was synced by an agent (ref ' + row.dataset.ref + '); the agent is told on its next sync and will not create it again.' : '';
    del.querySelector('[name=reason]').value = '';
    del.showModal();
    del.querySelector('button.danger').focus();
  }
  $('#del-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const row = delRow, key = row.dataset.key, project = row.dataset.project;
    try {
      await api('DELETE', '/issues/' + key + '/', { reason: del.querySelector('[name=reason]').value });
      del.close();
      if (single()) { location.href = '/p/' + project; return; }
      const next = rows()[rows().indexOf(row) + 1] || rows()[rows().indexOf(row) - 1];
      try { sessionStorage.setItem('issuer.restore', JSON.stringify({ path: location.pathname, y: scrollY, key: next && next.dataset.key })); } catch (err) { /* ignore */ }
      location.reload();
    } catch (err) { toast(err.message, true); }
  });

  // ---- clicks on data-action ----
  document.addEventListener('click', async (e) => {
    const b = e.target.closest('[data-action]');
    if (!b) return;
    const a = b.dataset.action;
    if (a === 'new') openNew();
    else if (a === 'palette') openPalette();
    else if (a === 'help') $('#help').showModal();
    else if (a === 'close') b.closest('dialog').close();
    else if (a === 'copy') {
      try { await navigator.clipboard.writeText(b.dataset.copy || b.textContent.trim()); toast('Copied'); } catch (err) { toast('Could not copy', true); }
    } else if (a === 'tagfilter') {
      tagFilter();
    } else if (a === 'tag') {
      if (single()) actions.label(single());
    } else if (a === 'untag') {
      if (single()) change(single().dataset.key, { remove_labels: [b.dataset.tag] });
    } else if (a === 'delete') {
      if (single()) askDelete(single());
    } else if (a === 'release') {
      try { await api('POST', '/issues/' + single().dataset.key + '/release', {}); refresh(); } catch (err) { toast(err.message, true); }
    }
  });
  // A click on the backdrop closes a dialog.
  for (const d of $$('dialog')) d.addEventListener('click', (e) => { if (e.target === d) d.close(); });

  // ---- keyboard ----
  let gPending = 0;
  const projectKey = () => { const r = current(); const m = location.pathname.match(/^\/p\/([^/]+)/); return m ? m[1] : r ? r.dataset.project : (boot.projects[0] || {}).key; };
  document.addEventListener('keydown', (e) => {
    const t = e.target;
    const typing = t.matches && t.matches('input, textarea, select, [contenteditable]');
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); if (pal.open) pal.close(); else openPalette(); return; }
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter' && typing && t.form) { e.preventDefault(); t.form.requestSubmit(); return; }
    // Alt+↑/↓ moves the selected issue up or down the backlog.
    if (e.altKey && !typing && !$('dialog[open]') && (e.key === 'ArrowUp' || e.key === 'ArrowDown') && cur && !single()) {
      e.preventDefault();
      const rs = rows().filter((r) => r.dataset.project === cur.dataset.project && r.dataset.status === cur.dataset.status);
      const i = rs.indexOf(cur), up = e.key === 'ArrowUp', n = rs[up ? i - 1 : i + 1];
      if (n) api('POST', '/issues/' + cur.dataset.key + '/move', up ? { before: n.dataset.key } : { after: n.dataset.key })
        .then(refresh).catch((err) => toast(err.message, true));
      return;
    }
    if (typing || $('dialog[open]') || e.metaKey || e.ctrlKey || e.altKey) return;
    const k = e.key.length === 1 ? e.key.toLowerCase() : e.key;
    if (gPending && Date.now() - gPending < 1200) {
      gPending = 0;
      const p = projectKey();
      const to = { m: '/my', t: '/triage', p: '/projects', a: p && '/p/' + p, b: p && '/p/' + p + '/backlog', o: p && '/p/' + p + '/board' }[k];
      if (to) { e.preventDefault(); location.href = to; }
      return;
    }
    const row = current();
    const need = (fn) => { if (row) { e.preventDefault(); fn(row); } };
    switch (k) {
      case 'g': gPending = Date.now(); break;
      case 'c': e.preventDefault(); openNew(); break;
      case '/': e.preventDefault(); openPalette(); break;
      case '?': e.preventDefault(); $('#help').showModal(); break;
      case 'j': case 'ArrowDown': if (rows().length) { e.preventDefault(); step(1); } break;
      case 'k': case 'ArrowUp': if (rows().length) { e.preventDefault(); step(-1); } break;
      case 'Enter': if (cur && !single()) { e.preventDefault(); location.href = '/issue/' + cur.dataset.key; } break;
      case 's': need(actions.status); break;
      case 'p': need(actions.priority); break;
      case 'a': need(actions.assign); break;
      case 'i': need(actions.me); break;
      case 'd': need(actions.delegate); break;
      case 'l': need(actions.label); break;
      case 't': if ($('.tagbar')) { e.preventDefault(); tagFilter(); } break;
      case 'Backspace': case 'Delete': need(askDelete); break;
      case 'e': { const l = $('#edit-link'); if (l) { e.preventDefault(); location.href = l.href; } break; }
      case 'Escape': { const b = $('#back'); if (b) location.href = b.href; break; }
    }
  });

  // ---- drag: reorder rows, move cards between columns ----
  let dragged = null;
  document.addEventListener('dragstart', (e) => {
    const r = e.target.closest && e.target.closest('.issue[draggable]');
    if (!r) return;
    dragged = r;
    r.classList.add('dragging');
    e.dataTransfer.effectAllowed = 'move';
    e.dataTransfer.setData('text/plain', r.dataset.key);
  });
  document.addEventListener('dragend', () => {
    if (dragged) dragged.classList.remove('dragging');
    $$('.over').forEach((x) => x.classList.remove('over'));
    dragged = null;
  });
  const dropTarget = (e) => {
    if (!dragged) return null;
    const row = e.target.closest('.issue[data-key]');
    if (row && row !== dragged && row.dataset.project === dragged.dataset.project) return row;
    return e.target.closest('.col[data-status]');
  };
  document.addEventListener('dragover', (e) => {
    const t = dropTarget(e);
    $$('.over').forEach((x) => { if (x !== t) x.classList.remove('over'); });
    if (!t) return;
    e.preventDefault();
    t.classList.add('over');
  });
  document.addEventListener('drop', async (e) => {
    const t = dropTarget(e);
    if (!t) return;
    e.preventDefault();
    // dragend clears `dragged` while the requests below are in flight.
    const src = dragged, key = src.dataset.key;
    try {
      if (t.matches('.issue')) {
        // The lower half of a row drops after it, so the last place is reachable.
        const box = t.getBoundingClientRect();
        const after = e.clientY > box.top + box.height / 2;
        await api('POST', '/issues/' + key + '/move', after ? { after: t.dataset.key } : { before: t.dataset.key });
        if (t.dataset.status !== src.dataset.status) await api('PATCH', '/issues/' + key + '/', { status: t.dataset.status });
      } else if (t.dataset.status !== src.dataset.status) {
        await api('PATCH', '/issues/' + key + '/', { status: t.dataset.status });
      }
      refresh();
    } catch (err) { toast(err.message, true); }
  });

  // ---- restore position after a refresh ----
  try {
    const r = JSON.parse(sessionStorage.getItem('issuer.restore') || 'null');
    sessionStorage.removeItem('issuer.restore');
    if (r && r.path === location.pathname) {
      scrollTo(0, r.y);
      const row = r.key && rows().find((x) => x.dataset.key === r.key);
      if (row) select(row);
    }
  } catch (e) { /* ignore */ }
})();

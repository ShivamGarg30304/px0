// web/src/compare.js
// Commit-to-commit / ref-to-ref compare modal.
// Offers 1-click presets (Full PR, Since last review, HEAD~1 -> HEAD), commit &
// branch pickers, live file filtering, and opens clean split/unified diffs
// pinned to base..head.
import { $, esc, S, api } from './state.js';
import { showToast } from './ui.js';
import { openFile } from './tabs.js';
import { COMMIT_STATUS } from './commitfiles.js';

let cmpState = null; // { base, head, files: [] }
let cmpRefsCache = null;

function cmpShortRef(ref) {
  if (!ref) return '';
  return /^[0-9a-f]{12,40}$/i.test(ref) ? ref.slice(0, 7) : ref;
}

export function isCompareOpen() {
  const m = $('#compare-modal');
  return !!(m && !m.hidden);
}

export function closeCompare() {
  const modal = $('#compare-modal');
  if (modal) modal.hidden = true;
}

async function cmpLoadRefs() {
  try {
    cmpRefsCache = await api('/api/compare/refs');
  } catch {
    cmpRefsCache = { presets: [], commits: [], branches: [], tags: [] };
  }
  cmpRenderPickers();
}

function cmpRenderPickers() {
  const data = cmpRefsCache || { presets: [], commits: [], branches: [], tags: [] };
  const presetsEl = $('#cmp-presets');
  if (presetsEl) {
    const presets = data.presets || [];
    presetsEl.hidden = presets.length === 0;
    presetsEl.innerHTML = presets.map((p, idx) =>
      `<button type="button" class="vfy-sug-chip cmp-preset-chip" data-cmp-preset="${idx}" title="${esc(p.base)}..${esc(p.head)}">${esc(p.label)}</button>`
    ).join('');
  }

  const buildSelectOpts = (placeholder) => {
    const groups = [`<option value="">${esc(placeholder)}</option>`];
    if (data.commits?.length) {
      groups.push('<optgroup label="Recent Commits">' +
        data.commits.map(c => {
          const subj = (c.subject || '(no message)').slice(0, 52);
          return `<option value="${esc(c.full || c.hash)}">${esc(c.hash)} · ${esc(subj)} (${esc(c.date || '')})</option>`;
        }).join('') + '</optgroup>');
    }
    if (data.branches?.length) {
      groups.push('<optgroup label="Branches">' +
        data.branches.map(b => `<option value="${esc(b)}">${esc(b)}</option>`).join('') + '</optgroup>');
    }
    if (data.tags?.length) {
      groups.push('<optgroup label="Tags">' +
        data.tags.map(t => `<option value="${esc(t)}">${esc(t)}</option>`).join('') + '</optgroup>');
    }
    return groups.join('');
  };

  const baseSel = $('#cmp-base-select');
  const headSel = $('#cmp-head-select');
  if (baseSel) baseSel.innerHTML = buildSelectOpts('Pick base commit / branch…');
  if (headSel) headSel.innerHTML = buildSelectOpts('Pick head commit / branch…');

  const dl = $('#cmp-refs-list');
  if (dl) {
    const opts = [];
    for (const c of data.commits || []) {
      opts.push(`<option value="${esc(c.hash)}">${esc(c.subject || '')}</option>`);
    }
    for (const b of data.branches || []) {
      opts.push(`<option value="${esc(b)}"></option>`);
    }
    for (const t of data.tags || []) {
      opts.push(`<option value="${esc(t)}"></option>`);
    }
    dl.innerHTML = opts.join('');
  }
}

function cmpRenderFiles() {
  const listEl = $('#cmp-files');
  const sumEl = $('#cmp-summary');
  if (!listEl) return;
  if (!cmpState) {
    listEl.innerHTML = '<div class="cmp-empty">Choose two refs or a preset above and click <b>Compare</b>.</div>';
    return;
  }
  const { base, head, files } = cmpState;
  const q = ($('#cmp-filter')?.value || '').trim().toLowerCase();
  const filtered = q ? files.filter(f => f.path.toLowerCase().includes(q)) : files;

  let totalAdd = 0, totalDel = 0;
  for (const f of files) {
    totalAdd += f.add || 0;
    totalDel += f.del || 0;
  }
  if (sumEl) {
    sumEl.textContent = `${cmpShortRef(base)} → ${cmpShortRef(head)} · ${files.length} file${files.length === 1 ? '' : 's'} (+${totalAdd} −${totalDel})`;
  }
  if (!filtered.length) {
    listEl.innerHTML = files.length
      ? '<div class="cmp-empty">No files match your filter.</div>'
      : '<div class="cmp-empty">No differences between these two refs.</div>';
    return;
  }
  listEl.innerHTML = filtered.map(f => {
    const st = COMMIT_STATUS[f.status] || ['git-M', f.status || 'modified'];
    const name = f.path.split('/').pop();
    const dir = f.path.slice(0, f.path.length - name.length).replace(/\/$/, '');
    const stat = f.binary
      ? '<span class="up-file-bin">bin</span>'
      : (f.add ? `<span class="up-file-add">+${f.add}</span>` : '') + (f.del ? `<span class="up-file-del">−${f.del}</span>` : '');
    return `<div class="cmp-file-row" data-path="${esc(f.path)}" role="button" tabindex="0" title="Inspect diff for ${esc(f.path)} (${esc(cmpShortRef(base))} → ${esc(cmpShortRef(head))})">` +
      `<span class="gs ${st[0]}" title="${esc(st[1])}">${esc(f.status || 'M')}</span>` +
      `<span class="cmp-file-name">${esc(name)}</span>` +
      (dir ? `<span class="cmp-file-dir">${esc(dir)}</span>` : '') +
      `<span class="grow"></span>` +
      `<span class="cmp-file-stat">${stat}</span>` +
    `</div>`;
  }).join('');
}

async function runCommitCompare() {
  const base = $('#cmp-base-input')?.value.trim() || '';
  const head = $('#cmp-head-input')?.value.trim() || '';
  const errEl = $('#cmp-err');
  const listEl = $('#cmp-files');
  const sumEl = $('#cmp-summary');
  if (errEl) errEl.hidden = true;
  if (!base || !head) {
    if (errEl) {
      errEl.hidden = false;
      errEl.textContent = 'Enter or select both a base ref and a head ref.';
    }
    return;
  }
  if (sumEl) sumEl.textContent = `Comparing ${cmpShortRef(base)} → ${cmpShortRef(head)}…`;
  if (listEl) listEl.innerHTML = '<div class="cmp-empty">Loading changed files…</div>';
  try {
    const j = await api('/api/compare/files', { base, head });
    cmpState = { base, head, files: j.files || [] };
    cmpRenderFiles();
  } catch (e) {
    cmpState = null;
    if (sumEl) sumEl.textContent = 'Compare failed';
    if (errEl) {
      errEl.hidden = false;
      errEl.textContent = e.message || 'Compare failed';
    }
    if (listEl) listEl.innerHTML = '';
  }
}

export async function openCompareDialog(defaultBase = '', defaultHead = '') {
  const modal = $('#compare-modal');
  if (!modal) return;
  if (!S.meta?.git && !S.meta?.pr) {
    showToast('!', 'Commit compare requires a git repository or PR session');
    return;
  }
  modal.hidden = false;
  const errEl = $('#cmp-err');
  if (errEl) errEl.hidden = true;
  const filterEl = $('#cmp-filter');
  if (filterEl) filterEl.value = '';

  await cmpLoadRefs();

  const baseEl = $('#cmp-base-input');
  const headEl = $('#cmp-head-input');
  const firstPreset = cmpRefsCache?.presets?.[0];
  const initBase = defaultBase || cmpState?.base || firstPreset?.base || 'HEAD~1';
  const initHead = defaultHead || cmpState?.head || firstPreset?.head || 'HEAD';
  if (baseEl) baseEl.value = initBase;
  if (headEl) headEl.value = initHead;

  if ((defaultBase && defaultHead) || firstPreset) {
    await runCommitCompare();
  } else {
    cmpRenderFiles();
    baseEl?.focus();
    baseEl?.select();
  }
}

export function syncCompareTopButton() {
  const btn = $('#btn-top-compare');
  if (btn) btn.hidden = !(S.meta?.git || S.meta?.pr);
}

export function initCompare() {
  $('#btn-top-compare')?.addEventListener('click', () => openCompareDialog());
  $('#git-compare-open')?.addEventListener('click', () => openCompareDialog());
  $('#pr-compare-open')?.addEventListener('click', () => openCompareDialog());
  $('#cmp-close')?.addEventListener('click', closeCompare);
  $('#compare-modal')?.addEventListener('click', e => {
    if (e.target.id === 'compare-modal') closeCompare();
  });

  $('#cmp-presets')?.addEventListener('click', e => {
    const chip = e.target.closest('[data-cmp-preset]');
    if (!chip) return;
    const p = cmpRefsCache?.presets?.[+chip.dataset.cmpPreset];
    if (!p) return;
    const b = $('#cmp-base-input');
    const h = $('#cmp-head-input');
    if (b) b.value = p.base;
    if (h) h.value = p.head;
    runCommitCompare();
  });

  $('#cmp-base-select')?.addEventListener('change', e => {
    const v = e.currentTarget.value;
    if (!v) return;
    const inp = $('#cmp-base-input');
    if (inp) inp.value = v;
    e.currentTarget.value = '';
    if ($('#cmp-head-input')?.value.trim()) runCommitCompare();
  });
  $('#cmp-head-select')?.addEventListener('change', e => {
    const v = e.currentTarget.value;
    if (!v) return;
    const inp = $('#cmp-head-input');
    if (inp) inp.value = v;
    e.currentTarget.value = '';
    if ($('#cmp-base-input')?.value.trim()) runCommitCompare();
  });

  $('#cmp-run')?.addEventListener('click', runCommitCompare);
  $('#cmp-swap')?.addEventListener('click', () => {
    const b = $('#cmp-base-input');
    const h = $('#cmp-head-input');
    if (!b || !h) return;
    const tmp = b.value;
    b.value = h.value;
    h.value = tmp;
    if (b.value.trim() && h.value.trim()) runCommitCompare();
  });
  $('#cmp-filter')?.addEventListener('input', cmpRenderFiles);

  for (const id of ['#cmp-base-input', '#cmp-head-input', '#cmp-filter']) {
    $(id)?.addEventListener('keydown', e => {
      e.stopPropagation();
      if (e.key === 'Enter' && id !== '#cmp-filter') { e.preventDefault(); runCommitCompare(); }
      else if (e.key === 'Escape') closeCompare();
    });
  }

  $('#cmp-files')?.addEventListener('click', e => {
    const row = e.target.closest('.cmp-file-row');
    if (!row || !cmpState) return;
    const label = `${cmpShortRef(cmpState.base)} → ${cmpShortRef(cmpState.head)}`;
    closeCompare();
    openFile(row.dataset.path, {
      base: cmpState.base,
      ref: cmpState.head,
      turnFiles: cmpState.files.map(f => f.path),
      compareLabel: label,
      view: 'diff',
    });
  });
}

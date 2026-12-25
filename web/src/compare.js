// web/src/compare.js
// Commit-to-commit / ref-to-ref compare view in the sidebar git panel.
// Lets the user compare any two commits or refs (e.g. HEAD~3..HEAD, main..feat)
// and click any changed file to inspect its pinned split/unified diff.
import { $, esc, S, api } from './state.js';
import { showToast } from './ui.js';
import { openFile } from './tabs.js';
import { COMMIT_STATUS } from './commitfiles.js';

let cmpState = null; // { base, head, files: [] }

export function openCompareDialog(defaultBase = '', defaultHead = '') {
  const box = $('#git-compare-box');
  if (!box) return;
  if (!S.meta?.git) {
    showToast('!', 'Commit compare requires a git repository');
    return;
  }
  box.hidden = false;
  const gp = $('#git-panel');
  gp?.classList.remove('collapsed');
  const baseEl = $('#git-compare-base');
  const headEl = $('#git-compare-head');
  if (baseEl) baseEl.value = defaultBase || cmpState?.base || 'HEAD~1';
  if (headEl) headEl.value = defaultHead || cmpState?.head || 'HEAD';
  if (defaultBase && defaultHead) {
    runCommitCompare();
  } else {
    baseEl?.focus();
    baseEl?.select();
  }
}

export function closeCompare() {
  cmpState = null;
  const box = $('#git-compare-box');
  if (box) box.hidden = true;
  const list = $('#git-compare-files');
  if (list) list.innerHTML = '';
}

async function runCommitCompare() {
  const base = $('#git-compare-base')?.value.trim() || '';
  const head = $('#git-compare-head')?.value.trim() || '';
  const listEl = $('#git-compare-files');
  const statusEl = $('#git-compare-status');
  if (!base || !head) {
    showToast('!', 'Enter both base and head refs to compare');
    return;
  }
  if (statusEl) statusEl.textContent = 'Comparing…';
  if (listEl) listEl.innerHTML = '';
  try {
    const j = await api('/api/compare/files', { base, head });
    const files = j.files || [];
    cmpState = { base, head, files };
    if (statusEl) {
      statusEl.textContent = `${base.slice(0, 12)}..${head.slice(0, 12)} · ${files.length} file${files.length === 1 ? '' : 's'}`;
    }
    if (!listEl) return;
    if (!files.length) {
      listEl.innerHTML = '<div class="git-compare-empty">No differences between these refs.</div>';
      return;
    }
    listEl.innerHTML = files.map(f => {
      const cls = COMMIT_STATUS[f.status] || 'git-M';
      const counts = f.binary
        ? '<span class="up-bin">bin</span>'
        : (f.add ? `<span class="up-add">+${f.add}</span>` : '') + (f.del ? `<span class="up-del">−${f.del}</span>` : '');
      return `<div class="up-file cmp-file" data-path="${esc(f.path)}" title="Compare ${esc(f.path)} (${esc(base)}..${esc(head)})">` +
        `<span class="gs ${cls}">${esc(f.status || 'M')}</span>` +
        `<span class="up-fpath">${esc(f.path)}</span>` +
        `<span class="up-fstat">${counts}</span>` +
      `</div>`;
    }).join('');
  } catch (e) {
    if (statusEl) statusEl.textContent = '';
    showToast('!', e.message || 'Compare failed');
  }
}

export function initCompare() {
  $('#git-compare-open')?.addEventListener('click', () => openCompareDialog());
  $('#git-compare-run')?.addEventListener('click', runCommitCompare);
  $('#git-compare-swap')?.addEventListener('click', () => {
    const b = $('#git-compare-base');
    const h = $('#git-compare-head');
    if (!b || !h) return;
    const tmp = b.value;
    b.value = h.value;
    h.value = tmp;
    if (cmpState) runCommitCompare();
  });
  $('#git-compare-close')?.addEventListener('click', closeCompare);

  for (const id of ['#git-compare-base', '#git-compare-head']) {
    $(id)?.addEventListener('keydown', e => {
      e.stopPropagation();
      if (e.key === 'Enter') { e.preventDefault(); runCommitCompare(); }
      else if (e.key === 'Escape') closeCompare();
    });
  }

  $('#git-compare-files')?.addEventListener('click', e => {
    const row = e.target.closest('.cmp-file');
    if (!row || !cmpState) return;
    openFile(row.dataset.path, {
      base: cmpState.base,
      ref: cmpState.head,
      turnFiles: cmpState.files.map(f => f.path),
      turnLabel: cmpState.base.slice(0, 7) + '..' + cmpState.head.slice(0, 7),
      view: 'diff',
    });
  });
}

// web/src/ai-review.js
// Diff Selection Quick-Ask Popover (Alt+Q), Suggest-and-Insert PR Comments,
// and Full PR / File AI Review Pass. Works across all 4 forges and in -fast mode.
import { $, $$, esc, S, doc_, api, apiPostJson } from './state.js';
import { showToast } from './ui.js';
import { openFile } from './tabs.js';
import { registerAgentPicker, openAgentEdit } from './agent.js';
import { showRightInspector } from './inspector.js';
import { newThread } from './thread.js';
import { getActivePRFilter } from './prfilters.js';
import { setAskAIHandler, hideSelectionBar } from './selbar.js';
import { diffview } from './diff.js';

let airPopTarget = null;    // { path, l1, l2, side, text, fromDiff }
let airActiveRun = null;    // latest AIReviewRun
let airPollTimer = 0;
const airInsertedIds = new Set();

let airDraftInserter = null; // registered by pr.js so ai-review never creates a cycle
export function setAIDraftInserter(fn) { airDraftInserter = fn; }

function airSelectedHarness(fromPopover = false) {
  const hEl = $(fromPopover ? '#ask-ai-harness' : '#air-harness');
  const mEl = $(fromPopover ? '#ask-ai-model' : '#air-model');
  return {
    harness: (hEl && !hEl.disabled && hEl.value) || S.meta?.agent || '',
    model: (mEl && !mEl.hidden && mEl.value) || S.meta?.agentModel || '',
  };
}

function airSyncTopButton() {
  const btn = $('#btn-top-aireview');
  const badge = $('#top-aireview-badge');
  if (!btn) return;
  btn.hidden = !S.meta?.pr;
  if (!badge) return;
  const run = airActiveRun;
  if (run?.running) {
    badge.hidden = false;
    badge.textContent = '…';
  } else if (run?.suggestions?.length) {
    badge.hidden = false;
    badge.textContent = String(run.suggestions.length);
  } else {
    badge.hidden = true;
  }
}

/* ---------- Quick-Ask Selection Popover (Alt+Q) ---------- */

export function closeAskAIPopover() {
  const pop = $('#ask-ai-popover');
  if (pop) pop.hidden = true;
  airPopTarget = null;
}

export function openAskAIPopover(info) {
  const pop = $('#ask-ai-popover');
  if (!pop || !info?.path) return;
  airPopTarget = info;
  const refEl = $('#ask-ai-ref');
  if (refEl) {
    const range = info.l1 === info.l2 ? `L${info.l1}` : `L${info.l1}-L${info.l2}`;
    refEl.textContent = `${info.path}:${range}`;
  }
  const input = $('#ask-ai-input');
  if (input) input.value = '';
  const suggestBtn = pop.querySelector('[data-air-preset="suggest-comments"]');
  if (suggestBtn) suggestBtn.hidden = !S.meta?.pr;
  const fixBtn = pop.querySelector('[data-air-preset="suggest-fix"]');
  if (fixBtn) fixBtn.hidden = !!S.meta?.pr?.fastMode;

  pop.hidden = false;
  // Position near current selection if available, otherwise top-center of viewport.
  const sel = window.getSelection();
  let left = Math.max(24, (window.innerWidth - 440) / 2);
  let top = 96;
  if (sel && !sel.isCollapsed && sel.rangeCount) {
    const rect = sel.getRangeAt(0).getBoundingClientRect();
    if (rect.width || rect.height) {
      left = Math.min(window.innerWidth - 460, Math.max(16, rect.left));
      top = Math.min(window.innerHeight - 290, Math.max(64, rect.bottom + 8));
    }
  }
  pop.style.left = left + 'px';
  pop.style.top = top + 'px';
  hideSelectionBar();
  input?.focus();
}

function airDispatchThreadQuestion(target, question) {
  closeAskAIPopover();
  newThread(target);
  const ta = $('#thr-input');
  if (ta) {
    ta.value = question;
    $('#thr-send')?.click();
  }
}

async function airRunPreset(preset, customText = '') {
  const target = airPopTarget;
  if (!target) return;
  const rangeStr = target.l1 === target.l2 ? `line ${target.l1}` : `lines ${target.l1}-${target.l2}`;
  if (preset === 'why') {
    airDispatchThreadQuestion(target, `Why is this change at ${target.path} (${rangeStr}) here? Explain its purpose, how it fits the rest of the PR/codebase, and whether anything looks unexpected.`);
    return;
  }
  if (preset === 'edge-cases') {
    airDispatchThreadQuestion(target, `Check ${target.path} (${rangeStr}) for edge cases, error handling gaps, concurrency bugs, or subtle regressions.`);
    return;
  }
  if (preset === 'suggest-fix') {
    closeAskAIPopover();
    openAgentEdit(target);
    return;
  }
  if (preset === 'suggest-comments') {
    const picked = airSelectedHarness(true);
    closeAskAIPopover();
    await runAISuggestComments({
      scope: 'selection',
      path: target.path,
      l1: target.l1,
      l2: target.l2,
      side: target.side || 'RIGHT',
      snippet: target.text || '',
      instruction: customText,
      harness: picked.harness,
      model: picked.model,
    });
    return;
  }
  if (customText.trim()) {
    airDispatchThreadQuestion(target, customText.trim());
  }
}

/* ---------- Suggest PR Comments & Full PR / File AI Review ---------- */

export async function runAISuggestComments({
  scope = 'pr',
  path = '',
  l1 = 0,
  l2 = 0,
  side = 'RIGHT',
  snippet = '',
  instruction = '',
  harness = '',
  model = '',
  force = false,
} = {}) {
  showRightInspector('aireview');
  const excludeAssets = getActivePRFilter() !== 'assets';
  const picked = airSelectedHarness(false);
  const useHarness = harness || picked.harness;
  const useModel = model || picked.model;
  airRenderStatus('Starting AI review…', true);
  try {
    const run = await apiPostJson('/api/pr/ai/suggest-comments', {
      scope,
      path,
      l1,
      l2,
      side,
      snippet,
      instruction,
      harness: useHarness,
      model: useModel,
      excludeAssets,
      force,
    });
    airActiveRun = run;
    airRenderRun();
    if (run.running) airPollRun(run.id);
    else syncDiffAIFindings();
  } catch (e) {
    airActiveRun = null;
    airSyncTopButton();
    airRenderStatus(e.message || 'Could not start AI review', false, true);
    showToast('!', e.message || 'Could not start AI review');
  }
}

async function airCancelActiveRun() {
  if (!airActiveRun?.id || !airActiveRun.running) return;
  try {
    const j = await apiPostJson('/api/pr/ai/cancel', { id: airActiveRun.id });
    clearTimeout(airPollTimer);
    if (j?.run) airActiveRun = j.run;
    else airActiveRun.running = false;
    airRenderRun();
    showToast('✓', 'AI review stopped');
  } catch (e) {
    showToast('!', e.message || 'Could not stop AI review');
  }
}

function airPollRun(id) {
  clearTimeout(airPollTimer);
  const tick = async () => {
    try {
      const run = await api('/api/pr/ai/suggestions', { id });
      airActiveRun = run;
      airRenderRun();
      syncDiffAIFindings();
      if (run.running) {
        airPollTimer = setTimeout(tick, 700);
      } else if (run.error && run.error !== 'cancelled') {
        showToast('!', 'AI review error: ' + run.error);
      } else if (!run.error) {
        const n = (run.suggestions || []).length;
        showToast('✓', `AI review finished: ${n} suggestion${n === 1 ? '' : 's'}`);
      }
    } catch {
      // Stop polling on transient disconnect.
    }
  };
  airPollTimer = setTimeout(tick, 500);
}

function airRenderStatus(text, loading, isErr = false) {
  const list = $('#right-aireview-list');
  const badge = $('#right-aireview-badge');
  const cancelBtn = $('#air-cancel');
  if (badge) badge.textContent = loading ? '…' : '0';
  if (cancelBtn) cancelBtn.hidden = !loading;
  if (list && (!airActiveRun || loading || isErr)) {
    list.innerHTML = isErr
      ? `<div class="air-error"><strong>AI review failed</strong><p>${esc(text)}</p></div>`
      : `<div class="air-running"><span class="thr-spin"></span> ${esc(text)}</div>`;
  }
  airSyncTopButton();
}

function airRawDetailsHtml(rawOutput) {
  const txt = String(rawOutput || '').trim();
  if (!txt) return '';
  return `<details class="air-raw-details"><summary>View raw AI output</summary><pre class="air-raw-pre">${esc(txt)}</pre></details>`;
}

function airRenderRun() {
  const list = $('#right-aireview-list');
  const badge = $('#right-aireview-badge');
  const insertAllBtn = $('#air-insert-all');
  const cancelBtn = $('#air-cancel');
  const runPRBtn = $('#air-run-pr');
  const runFileBtn = $('#air-run-file');
  airSyncTopButton();
  if (!list) return;

  const run = airActiveRun;
  if (!run) {
    if (badge) badge.textContent = '0';
    if (insertAllBtn) insertAllBtn.hidden = true;
    if (cancelBtn) cancelBtn.hidden = true;
    if (runPRBtn) runPRBtn.disabled = false;
    if (runFileBtn) runFileBtn.disabled = false;
    list.innerHTML = '<div class="hint">Click <b>Review PR</b>, <b>Review File</b>, or select lines and press <b>Alt+Q</b> to generate structured PR comment suggestions you can edit and insert as drafts.</div>';
    return;
  }

  const sugs = run.suggestions || [];
  if (badge) badge.textContent = run.running ? '…' : String(sugs.length);
  if (cancelBtn) cancelBtn.hidden = !run.running;
  if (runPRBtn) runPRBtn.disabled = !!run.running;
  if (runFileBtn) runFileBtn.disabled = !!run.running;

  if (run.running) {
    if (insertAllBtn) insertAllBtn.hidden = true;
    const scopeLabel = run.scope === 'selection'
      ? `${run.path}:L${run.l1}-L${run.l2}`
      : run.scope === 'file' ? run.path : 'PR code changes';
    const sec = Math.max(0, Math.round((run.durationMs || 0) / 1000));
    list.innerHTML = `<div class="air-running"><span class="thr-spin"></span><div><div>Reviewing <b>${esc(scopeLabel)}</b> with <code>${esc(run.harness || 'agent')}</code>${run.model ? ` (${esc(run.model)})` : ''}…</div><div class="air-running-sub">${sec}s elapsed · click <b>Stop</b> to cancel</div></div></div>`;
    return;
  }

  if (run.error) {
    if (insertAllBtn) insertAllBtn.hidden = true;
    list.innerHTML = `<div class="air-error"><strong>${run.error === 'cancelled' ? 'AI review cancelled' : 'AI review failed'}</strong><p>${esc(run.error)}</p>${airRawDetailsHtml(run.rawOutput)}</div>`;
    return;
  }

  if (!sugs.length) {
    if (insertAllBtn) insertAllBtn.hidden = true;
    const dur = ((run.durationMs || 0) / 1000).toFixed(1);
    const note = run.rawOutput
      ? 'No structured inline issues were parsed from the response. Inspect the raw output below or try reviewing a single file.'
      : `No issues suggested for this scope (${run.harness || 'agent'}, ${dur}s).`;
    list.innerHTML = `<div class="air-empty-wrap"><div class="hint">${esc(note)}</div>${airRawDetailsHtml(run.rawOutput)}</div>`;
    return;
  }

  const remaining = sugs.filter(s => !airInsertedIds.has(s.id));
  if (insertAllBtn) {
    insertAllBtn.hidden = !S.meta?.pr || remaining.length === 0;
    insertAllBtn.textContent = `Insert all (${remaining.length})`;
  }

  const canFixLocal = !S.meta?.pr?.fastMode;
  const dur = ((run.durationMs || 0) / 1000).toFixed(1);
  const metaLine = `<div class="air-run-meta">${sugs.length} suggestion${sugs.length === 1 ? '' : 's'} · ${esc(run.harness || 'agent')}${run.model ? ` (${esc(run.model)})` : ''} · ${dur}s</div>`;
  list.innerHTML = metaLine + sugs.map(s => {
    const inserted = airInsertedIds.has(s.id);
    const loc = `${s.path}:${s.line}${s.side === 'LEFT' ? ' (base)' : ''}`;
    return `<article class="air-card${inserted ? ' inserted' : ''}" data-air-id="${esc(s.id)}">
      <div class="air-card-head">
        <span class="air-sev air-sev-${esc(s.severity)}">${esc(s.severity)}</span>
        <button type="button" class="air-loc" data-air-jump="1" data-path="${esc(s.path)}" data-line="${s.line}" title="Jump to ${esc(loc)}">${esc(loc)}</button>
      </div>
      <div class="air-card-title">${esc(s.title)}</div>
      <textarea class="air-card-body" rows="3" spellcheck="false">${esc(s.comment)}</textarea>
      ${s.suggestedFix ? `<div class="air-card-fix"><span>Fix hint:</span> ${esc(s.suggestedFix)}</div>` : ''}
      <div class="air-card-actions">
        ${S.meta?.pr ? `<button type="button" class="footer-btn air-insert-btn${inserted ? ' done' : ''}" data-air-insert="${esc(s.id)}"${inserted ? ' disabled' : ''}>${inserted ? 'Inserted ✓' : 'Insert as draft'}</button>` : ''}
        ${canFixLocal ? `<button type="button" class="footer-btn air-fix-btn" data-air-fix="${esc(s.id)}" title="Open inline agent edit at this location">Fix locally</button>` : ''}
      </div>
    </article>`;
  }).join('') + airRawDetailsHtml(run.rawOutput);
}

async function airInsertSuggestion(id) {
  const sug = (airActiveRun?.suggestions || []).find(s => s.id === id);
  if (!sug || airInsertedIds.has(id)) return false;
  const card = $(`#right-aireview-list .air-card[data-air-id="${CSS.escape(id)}"]`);
  const body = card?.querySelector('.air-card-body')?.value.trim() || sug.comment;
  if (!body) return false;
  if (!airDraftInserter) {
    showToast('!', 'Draft comments are only available in PR review mode');
    return false;
  }
  try {
    await airDraftInserter({
      path: sug.path,
      line: sug.line,
      side: sug.side || 'RIGHT',
      body,
    });
    airInsertedIds.add(id);
    airRenderRun();
    return true;
  } catch (e) {
    showToast('!', e.message || 'Could not insert draft comment');
    return false;
  }
}

export function syncDiffAIFindings() {
  if (!diffview || diffview.hidden) return;
  const d = doc_();
  if (!d) return;
  for (const el of diffview.querySelectorAll('.air-diff-mark')) el.remove();
  const sugs = (airActiveRun?.suggestions || []).filter(s => s.path === d.path);
  if (!sugs.length) return;
  const byKey = new Map();
  for (const s of sugs) {
    const key = (s.side || 'RIGHT') + ':' + s.line;
    if (!byKey.has(key)) byKey.set(key, []);
    byKey.get(key).push(s);
  }
  for (const el of diffview.querySelectorAll('[data-l]:not([data-reviewable="0"]), [data-old-l]:not([data-reviewable="0"])')) {
    const isOldOnly = el.dataset.oldL !== undefined && el.dataset.l === undefined;
    const side = isOldOnly ? 'LEFT' : 'RIGHT';
    const line = isOldOnly ? +el.dataset.oldL : +el.dataset.l;
    const hits = byKey.get(side + ':' + line);
    if (!hits?.length) continue;
    const badge = document.createElement('span');
    badge.className = 'air-diff-mark air-sev-' + hits[0].severity;
    badge.title = `AI finding: ${hits[0].title}`;
    badge.textContent = 'AI';
    badge.addEventListener('click', e => {
      e.stopPropagation();
      showRightInspector('aireview');
    });
    el.querySelector('.diff-code')?.before(badge);
  }
}

export function bootAIReviewUI() {
  airSyncTopButton();
}

export function initAIReview() {
  setAskAIHandler(openAskAIPopover);

  const pop = $('#ask-ai-popover');
  const popHarness = $('#ask-ai-harness');
  const popModel = $('#ask-ai-model');
  if (pop && popHarness && popModel) {
    registerAgentPicker({ el: pop, harnessSelect: popHarness, modelSelect: popModel });
  }

  const panelHead = $('#pane-right-aireview');
  const revHarness = $('#air-harness');
  const revModel = $('#air-model');
  if (panelHead && revHarness && revModel) {
    registerAgentPicker({ el: panelHead, harnessSelect: revHarness, modelSelect: revModel });
  }

  $('#ask-ai-close')?.addEventListener('click', closeAskAIPopover);
  pop?.addEventListener('click', e => {
    const preset = e.target.closest('[data-air-preset]');
    if (preset) {
      airRunPreset(preset.dataset.airPreset, $('#ask-ai-input')?.value || '');
    }
  });
  $('#ask-ai-send')?.addEventListener('click', () => {
    const q = $('#ask-ai-input')?.value.trim() || '';
    if (q) airRunPreset('custom', q);
  });
  $('#ask-ai-input')?.addEventListener('keydown', e => {
    e.stopPropagation();
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      const q = e.currentTarget.value.trim();
      if (q) airRunPreset('custom', q);
    } else if (e.key === 'Escape') {
      closeAskAIPopover();
    }
  });

  $('#btn-top-aireview')?.addEventListener('click', () => showRightInspector('aireview'));
  $('#pr-review-ai')?.addEventListener('click', () => runAISuggestComments({ scope: 'pr' }));
  $('#air-run-pr')?.addEventListener('click', () => runAISuggestComments({ scope: 'pr', force: true }));
  $('#air-run-file')?.addEventListener('click', () => {
    const d = doc_();
    if (!d?.path) {
      showToast('!', 'Open a file first to review it');
      return;
    }
    runAISuggestComments({ scope: 'file', path: d.path, force: true });
  });
  $('#air-cancel')?.addEventListener('click', airCancelActiveRun);
  $('#air-insert-all')?.addEventListener('click', async () => {
    const sugs = (airActiveRun?.suggestions || []).filter(s => !airInsertedIds.has(s.id));
    let count = 0;
    for (const s of sugs) {
      if (await airInsertSuggestion(s.id)) count++;
    }
    if (count > 0) showToast('✓', `Inserted ${count} draft comment${count === 1 ? '' : 's'}`);
  });

  $('#right-aireview-list')?.addEventListener('click', async e => {
    const jump = e.target.closest('[data-air-jump]');
    if (jump) {
      openFile(jump.dataset.path, { line: +jump.dataset.line || 1, view: 'diff' });
      return;
    }
    const ins = e.target.closest('[data-air-insert]');
    if (ins) {
      ins.disabled = true;
      const ok = await airInsertSuggestion(ins.dataset.airInsert);
      if (ok) showToast('✓', 'Inserted into PR drafts');
      else ins.disabled = false;
      return;
    }
    const fix = e.target.closest('[data-air-fix]');
    if (fix) {
      const sug = (airActiveRun?.suggestions || []).find(s => s.id === fix.dataset.airFix);
      if (sug) {
        await openFile(sug.path, { line: sug.line });
        openAgentEdit({ path: sug.path, l1: sug.line, l2: sug.line, text: sug.comment });
      }
    }
  });

  // Dismiss popover on outside click.
  document.addEventListener('mousedown', e => {
    if (!pop || pop.hidden) return;
    if (!pop.contains(e.target)) closeAskAIPopover();
  });
}

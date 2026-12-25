// web/src/verify.js
// Hands-free Verify Loop: run an approved test/build command in the PR
// worktree or workspace, stream status to a compact pill in the PR bar,
// optionally auto-verify after Batch Apply / Pull, and send failing logs to AI.
import { $, esc, S, api, apiPostJson } from './state.js';
import { showToast } from './ui.js';
import { newThread } from './thread.js';

let vfyStatus = null; // { available, command, autoRun, suggestions, run }
let vfyPollTimer = 0;

export async function refreshVerifyStatus() {
  try {
    vfyStatus = await api('/api/verify/status');
    vfyRenderPill();
    vfyRenderModal();
    if (vfyStatus?.run?.running) vfySchedulePoll();
  } catch {
    // Best-effort.
  }
}

function vfySchedulePoll() {
  clearTimeout(vfyPollTimer);
  vfyPollTimer = setTimeout(refreshVerifyStatus, 700);
}

function vfyRenderPill() {
  const btn = $('#pr-verify-btn');
  if (!btn) return;
  if (!S.meta?.pr || S.meta?.pr?.fastMode || (vfyStatus && !vfyStatus.available)) {
    btn.hidden = true;
    return;
  }
  btn.hidden = false;
  const run = vfyStatus?.run;
  btn.classList.remove('vfy-pass', 'vfy-fail', 'vfy-running');
  if (run?.running) {
    btn.classList.add('vfy-running');
    const sec = ((run.durationMs || 0) / 1000).toFixed(0);
    btn.textContent = `Tests: Running (${sec}s)`;
  } else if (run?.startedAt) {
    const sec = ((run.durationMs || 0) / 1000).toFixed(1);
    if (run.ok) {
      btn.classList.add('vfy-pass');
      btn.textContent = `Tests: PASS (${sec}s)`;
    } else {
      btn.classList.add('vfy-fail');
      btn.textContent = `Tests: FAIL (${sec}s)`;
    }
  } else {
    btn.textContent = vfyStatus?.command ? 'Verify' : 'Set Verify';
  }
}

function vfyRenderModal() {
  const modal = $('#verify-modal');
  if (!modal || modal.hidden || !vfyStatus) return;
  const input = $('#vfy-cmd-input');
  if (input && document.activeElement !== input && !input.value && vfyStatus.command) {
    input.value = vfyStatus.command;
  }
  const autoEl = $('#vfy-auto-run');
  if (autoEl) autoEl.checked = !!vfyStatus.autoRun;

  const sugsEl = $('#vfy-suggestions');
  if (sugsEl) {
    const sugs = vfyStatus.suggestions || [];
    sugsEl.innerHTML = sugs.length
      ? sugs.map(s => `<button type="button" class="vfy-sug-chip" data-vfy-cmd="${esc(s.command)}" title="From ${esc(s.source)}">${esc(s.label)}: <code>${esc(s.command)}</code></button>`).join('')
      : '<span class="vfy-faint">Enter any shell test/check command (e.g. go test ./..., npm test)</span>';
  }

  const run = vfyStatus.run || {};
  const runBtn = $('#vfy-run-btn');
  const cancelBtn = $('#vfy-cancel-btn');
  const fixBtn = $('#vfy-fix-ai-btn');
  const stateEl = $('#vfy-run-state');
  const logEl = $('#vfy-output');
  if (runBtn) runBtn.disabled = !!run.running;
  if (cancelBtn) cancelBtn.hidden = !run.running;
  if (fixBtn) fixBtn.hidden = !(!run.running && run.startedAt && !run.ok);
  if (stateEl) {
    if (run.running) stateEl.textContent = `Running: ${run.command}`;
    else if (run.startedAt) stateEl.textContent = `${run.ok ? 'PASS' : 'FAIL (exit ' + run.exitCode + ')'} · ${((run.durationMs || 0) / 1000).toFixed(1)}s`;
    else stateEl.textContent = 'Ready';
  }
  if (logEl) {
    logEl.textContent = run.output || (run.error ? run.error : 'No output yet.');
    logEl.scrollTop = logEl.scrollHeight;
  }
}

export function openVerifyModal() {
  const modal = $('#verify-modal');
  if (!modal) return;
  modal.hidden = false;
  refreshVerifyStatus();
  $('#vfy-cmd-input')?.focus();
}

export function closeVerifyModal() {
  const modal = $('#verify-modal');
  if (modal) modal.hidden = true;
}

export async function runVerifyCommand(commandOverride = '', { save = true, autoRun = undefined } = {}) {
  const cmd = (commandOverride || $('#vfy-cmd-input')?.value || vfyStatus?.command || '').trim();
  if (!cmd) {
    openVerifyModal();
    showToast('!', 'Configure a verify command first');
    return;
  }
  try {
    const payload = { command: cmd, save };
    if (autoRun !== undefined) payload.autoRun = !!autoRun;
    const j = await apiPostJson('/api/verify/run', payload);
    if (!vfyStatus) vfyStatus = { available: true, command: cmd, autoRun: !!autoRun, suggestions: [] };
    vfyStatus.command = cmd;
    if (autoRun !== undefined) vfyStatus.autoRun = !!autoRun;
    vfyStatus.run = j.run;
    vfyRenderPill();
    vfyRenderModal();
    vfySchedulePoll();
  } catch (e) {
    showToast('!', e.message || 'Could not run verify command');
  }
}

// Called after Batch Apply or Pull completes: runs only when the user explicitly
// configured a verify command AND enabled Auto-verify.
export async function maybeAutoVerify(reason = '') {
  if (!vfyStatus) await refreshVerifyStatus();
  if (!vfyStatus?.available || !vfyStatus?.autoRun || !vfyStatus?.command) return;
  showToast('⚙', `Auto-verifying (${reason || 'update'}): ${vfyStatus.command}`);
  await runVerifyCommand(vfyStatus.command, { save: false });
}

export function initVerify() {
  $('#pr-verify-btn')?.addEventListener('click', openVerifyModal);
  $('#vfy-close')?.addEventListener('click', closeVerifyModal);
  $('#verify-modal')?.addEventListener('click', e => {
    if (e.target.id === 'verify-modal') closeVerifyModal();
    const chip = e.target.closest('[data-vfy-cmd]');
    if (chip) {
      const inp = $('#vfy-cmd-input');
      if (inp) inp.value = chip.dataset.vfyCmd;
    }
  });
  $('#vfy-auto-run')?.addEventListener('change', async e => {
    const on_ = !!e.currentTarget.checked;
    if (vfyStatus) vfyStatus.autoRun = on_;
    try {
      await apiPostJson('/api/settings', { updates: { 'verify.autoRun': on_ } });
      showToast('✓', on_ ? 'Auto-verify enabled' : 'Auto-verify disabled');
    } catch {}
  });
  $('#vfy-run-btn')?.addEventListener('click', () => {
    runVerifyCommand($('#vfy-cmd-input')?.value || '', {
      save: true,
      autoRun: !!$('#vfy-auto-run')?.checked,
    });
  });
  $('#vfy-cancel-btn')?.addEventListener('click', async () => {
    try {
      await apiPostJson('/api/verify/cancel', {});
      await refreshVerifyStatus();
    } catch (e) {
      showToast('!', e.message || 'Cancel failed');
    }
  });
  $('#vfy-fix-ai-btn')?.addEventListener('click', () => {
    const run = vfyStatus?.run;
    if (!run) return;
    closeVerifyModal();
    newThread(null);
    const ta = $('#thr-input');
    if (ta) {
      const tail = (run.output || run.error || '').slice(-4000);
      ta.value = `The verify command \`${run.command}\` failed (exit ${run.exitCode}). Diagnose the failure and fix it:\n\n\`\`\`\n${tail}\n\`\`\``;
      $('#thr-send')?.click();
    }
  });
  $('#vfy-cmd-input')?.addEventListener('keydown', e => {
    e.stopPropagation();
    if (e.key === 'Enter') {
      e.preventDefault();
      runVerifyCommand(e.currentTarget.value, { save: true, autoRun: !!$('#vfy-auto-run')?.checked });
    } else if (e.key === 'Escape') {
      closeVerifyModal();
    }
  });
}

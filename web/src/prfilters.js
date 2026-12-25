// web/src/prfilters.js
// PR file category filters (All / Code / Assets / Tests) and incremental PR
// diff filter ("Changes since last review"). Keeps tree, diff stepping, viewed
// counters, and AI prompts aligned on which files are currently in focus.
import { $, S } from './state.js';
import { emit, on } from './bus.js';

const PRF_DEFAULT_ASSETS = '*.png, *.jpg, *.jpeg, *.webp, *.gif, *.svg, *.psd, *.tga, *.dds, *.fbx, *.obj, *.glb, *.gltf, *.blend, *.wav, *.mp3, *.ogg, *.mp4, *.unity, *.prefab, *.asset, *.mat, *.meta, *.uasset, *.umap, *.ttf, *.woff2, *.lock, package-lock.json, yarn.lock, pnpm-lock.yaml, go.sum, *.min.js, *.min.css';

let prfCategory = 'all'; // 'all' | 'code' | 'assets' | 'tests'
let prfIncrementalOn = false;
let prfIncrementalBase = '';
let prfIncrementalHead = '';
let prfIncrementalSet = null; // Set<string> when incremental diff mode is active

function prfGlobToRegex(glob) {
  const escRe = glob.replace(/[.+^${}()|[\]\\]/g, '\\$&')
    .replace(/\*\*/g, '.*')
    .replace(/\*/g, '[^/]*')
    .replace(/\?/g, '[^/]');
  return new RegExp('^' + escRe + '$', 'i');
}

let prfCachedPatternCSV = '';
let prfCompiledPatterns = [];

function prfGetPatterns() {
  const csv = S.meta?.pr?.assetPatterns || PRF_DEFAULT_ASSETS;
  if (csv === prfCachedPatternCSV && prfCompiledPatterns.length) return prfCompiledPatterns;
  prfCachedPatternCSV = csv;
  prfCompiledPatterns = csv.split(',')
    .map(s => s.trim().toLowerCase())
    .filter(Boolean)
    .map(pat => ({
      hasSlash: pat.includes('/'),
      re: prfGlobToRegex(pat.replace(/^\*\*\//, '')),
      fullRe: prfGlobToRegex(pat),
    }));
  return prfCompiledPatterns;
}

export function isAssetFile(filePath) {
  if (!filePath) return false;
  const clean = String(filePath).replace(/\\/g, '/').replace(/^\/+/, '').toLowerCase();
  const base = clean.split('/').pop() || clean;
  for (const p of prfGetPatterns()) {
    if (p.hasSlash ? (p.fullRe.test(clean) || p.re.test(base)) : p.re.test(base)) {
      return true;
    }
  }
  return false;
}

export function isTestFilePath(filePath) {
  if (!filePath) return false;
  const lower = String(filePath).replace(/\\/g, '/').toLowerCase();
  const base = lower.split('/').pop() || lower;
  return base.includes('_test.') || base.includes('.test.') || base.includes('.spec.') ||
    lower.startsWith('test/') || lower.startsWith('tests/') || lower.includes('/__tests__/');
}

export function classifyPRFile(filePath) {
  if (isAssetFile(filePath)) return 'assets';
  if (isTestFilePath(filePath)) return 'tests';
  return 'code';
}

export function getActivePRFilter() {
  return prfCategory;
}

export function isPRIncrementalActive() {
  return prfIncrementalOn && !!prfIncrementalSet;
}

export function getPRIncrementalRange() {
  if (!isPRIncrementalActive()) return null;
  return { base: prfIncrementalBase, head: prfIncrementalHead, files: prfIncrementalSet };
}

export function setPRIncrementalState(active, base = '', head = '', paths = null) {
  prfIncrementalOn = !!active && !!paths;
  prfIncrementalBase = base || '';
  prfIncrementalHead = head || '';
  prfIncrementalSet = paths ? new Set(paths) : null;
  applyPRFileFilterToTree();
  emit('pr:filter', { category: prfCategory, incremental: prfIncrementalOn });
}

export function matchesPRFilter(filePath) {
  if (!filePath) return false;
  if (prfIncrementalOn && prfIncrementalSet && !prfIncrementalSet.has(filePath)) {
    return false;
  }
  if (prfCategory === 'all') return true;
  return classifyPRFile(filePath) === prfCategory;
}

export function setActivePRFilter(cat) {
  if (!['all', 'code', 'assets', 'tests'].includes(cat)) cat = 'all';
  prfCategory = cat;
  renderPRFilterBar();
  applyPRFileFilterToTree();
  emit('pr:filter', { category: prfCategory, incremental: prfIncrementalOn });
}

export function prCategoryCounts() {
  const files = Object.keys(S.meta?.pr?.files || {});
  const src = (prfIncrementalOn && prfIncrementalSet)
    ? files.filter(f => prfIncrementalSet.has(f))
    : files;
  const counts = { all: src.length, code: 0, assets: 0, tests: 0 };
  for (const f of src) {
    counts[classifyPRFile(f)]++;
  }
  return counts;
}

export function renderPRFilterBar() {
  const bar = $('#pr-file-filters');
  if (!bar) return;
  const inPR = !!S.meta?.pr;
  const inGit = !!$('#tree')?.classList.contains('changed-only');
  bar.hidden = !(inPR && inGit);
  if (bar.hidden) return;
  const counts = prCategoryCounts();
  for (const btn of bar.querySelectorAll('button[data-cat]')) {
    const cat = btn.dataset.cat;
    const on_ = cat === prfCategory;
    btn.classList.toggle('active', on_);
    btn.setAttribute('aria-pressed', on_ ? 'true' : 'false');
    const nEl = btn.querySelector('.prf-n');
    if (nEl) nEl.textContent = String(counts[cat] ?? 0);
  }
}

export function applyPRFileFilterToTree() {
  const tree = $('#tree');
  if (!tree) return;
  const active = !!S.meta?.pr && tree.classList.contains('changed-only');
  const filtering = active && (prfCategory !== 'all' || isPRIncrementalActive());
  tree.classList.toggle('pr-cat-filtered', filtering);

  const rows = tree.querySelectorAll('.tr.file');
  for (const row of rows) {
    const path = row.dataset.file;
    const match = !filtering || matchesPRFilter(path);
    row.classList.toggle('prf-hidden', !match);
  }
  // Hide directory wrappers whose visible PR descendants are all filtered out.
  const wraps = Array.from(tree.querySelectorAll('.tw')).reverse();
  for (const tw of wraps) {
    if (!filtering) {
      tw.classList.remove('prf-hidden');
      continue;
    }
    const kids = tw.querySelector(':scope > .kids');
    const loaded = kids && kids.dataset.loaded === '1';
    if (!loaded) {
      // Check against S.meta.pr.files prefix so unloaded folders still show if they contain matches.
      const dir = tw.querySelector(':scope > .tr.dir')?.dataset.dir || '';
      const prefix = dir ? dir + '/' : '';
      const hasMatch = Object.keys(S.meta?.pr?.files || {}).some(p => p.startsWith(prefix) && matchesPRFilter(p));
      tw.classList.toggle('prf-hidden', !hasMatch);
    } else {
      const anyVisible = !!kids.querySelector('.tr.file:not(.prf-hidden)');
      tw.classList.toggle('prf-hidden', !anyVisible);
    }
  }
}

export function initPRFilters() {
  const bar = $('#pr-file-filters');
  if (bar) {
    bar.addEventListener('click', e => {
      const btn = e.target.closest('button[data-cat]');
      if (!btn) return;
      setActivePRFilter(btn.dataset.cat);
    });
  }
  on('sidebar:mode', () => {
    renderPRFilterBar();
    applyPRFileFilterToTree();
  });
}

export function bootPRFilters() {
  const def = S.meta?.pr?.defaultFilter || 'all';
  if (['all', 'code', 'assets', 'tests'].includes(def)) {
    prfCategory = def;
  }
  renderPRFilterBar();
  applyPRFileFilterToTree();
}

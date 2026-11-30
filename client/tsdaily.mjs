#!/usr/bin/env node
// tsdaily.mjs - per-day x app x model token & cost report, built on tokscale.
//
// Portability contract (why this runs anywhere):
//   * single file, Node >= 18, ZERO other deps (no jq, no bash, no PowerShell)
//   * resolves the tokscale binary itself: $TOKSCALE_CMD -> PATH -> npx fallback
//   * cwd-independent: safe to call by absolute path from any directory
//   * non-interactive and never blocks (stdin ignored, spinner disabled)
//   * ASCII-only output by default so a GBK/cp1252 console cannot mangle it
//   * clean ASCII table with proper borders, alignment and column widths (like ccusage)
//   * --md / --csv for machine- or chat-rendered consumers
//   * tokscale pinned to a verified release + schema self-check: an upstream field
//     rename fails loudly with a diagnostic instead of silently reporting zeros
//
// Trae integration (optional, zero-dependency, offline):
//   Trae (CN / SOLO) stores usage in a SQLCipher 4 db (AES-256-CBC + HMAC-SHA512,
//   page_size 4096, reserve 80). With the extracted raw key (decrypted_key.json ->
//   enc_key, 64 hex = 32 raw bytes) we page-decrypt in pure JS and read it via the
//   built-in node:sqlite. No Python / pycryptodome required. Set TRAE_KEY_FILE to
//   your decrypted_key.json (and TRAE_DB_PATH if non-default) to enable; when the
//   db or key is absent, Trae is silently skipped so tsusage keeps working elsewhere.
//
// Usage:
//   tsusage [today|daily|yesterday|week|month|year [YYYY]|<N>d] [-c app1,app2] [--md|--csv] [--sync]
//
// Timezone contract (handled purely inside this client; nothing system-wide is modified):
//   * Every date printed locally and every date uploaded to the Hub is an Asia/Shanghai (UTC+8) date.
//   * The machine's own timezone is only READ (Intl API + `tokscale config get timezone`). This script
//     never sets process.env.TZ, never runs `tokscale config set`, never modifies OS variables.
//   * Pipeline: read source tz -> normalize every raw record to UTC+8 -> THEN aggregate / render / upload.
//     The Hub only stores & displays UTC+8 data.
import { execFileSync, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import crypto from 'node:crypto';
import { DatabaseSync } from 'node:sqlite';
import { fileURLToPath } from 'node:url';

const isWin = process.platform === 'win32';
const SEP = ' '; // private-use separator for client+model map key (never in names)

// ============================================================================
// 配置区（不同电脑直接修改此处常量即可，无需配置任何系统环境变量）
// ============================================================================
const HUB_URL = '';                         // 云端 Hub 地址，如 'http://your-hub-host:3888'（留空仅本地统计不上报）
const MACHINE_NAME = '';                    // 当前电脑端名称，如 'MacBook-Pro' / 'Win-Desktop'（留空自动取 <OS>-<主机名>）
const AUTH_TOKEN = '';                      // 可选：Hub 鉴权 Token（服务端未开启 AUTH_TOKEN 时留空）
const TARGET_TZ = 'Asia/Shanghai';          // 统一统计与上报的目标时区（东八区）
const TARGET_TZ_LABEL = 'UTC+8';
const SYNC_DEFAULT_DAYS = 7;                // `--sync` 默认同步最近 N 天（东八区）
const REPLACE_WINDOW_DAYS = 7;              // Hub 仅重写最近 N 天记录，更早日期采用增量合并

// ============================================================================
// Timezone helpers: explicit-zone math via Intl (never mutates process.env.TZ)
// ============================================================================
const pad2 = (n) => String(n).padStart(2, '0');
const DTF_CACHE = new Map();
function zonedParts(ms, tz) {
  let f = DTF_CACHE.get(tz);
  if (!f) {
    f = new Intl.DateTimeFormat('en-US', {
      timeZone: tz,
      hourCycle: 'h23',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
    });
    DTF_CACHE.set(tz, f);
  }
  const o = {};
  for (const p of f.formatToParts(new Date(ms))) if (p.type !== 'literal') o[p.type] = Number(p.value);
  if (o.hour === 24) o.hour = 0;
  return o;
}
// minutes east of UTC for `tz` at instant `ms` (e.g. +480 for Asia/Shanghai)
function tzOffsetMin(ms, tz) {
  const p = zonedParts(ms, tz);
  const wall = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second);
  return Math.round((wall - Math.floor(ms / 1000) * 1000) / 60000);
}
function isoDateIn(ms, tz) {
  const p = zonedParts(ms, tz);
  return `${p.year}-${pad2(p.month)}-${pad2(p.day)}`;
}
// wall-clock time (YYYY-MM-DD hh:mm) in `tz` -> epoch ms
function zonedToUtcMs(isoDate, hour, minute, tz) {
  const [y, m, d] = isoDate.split('-').map(Number);
  const wall = Date.UTC(y, m - 1, d, hour || 0, minute || 0);
  let ms = wall - tzOffsetMin(wall, tz) * 60000;
  ms = wall - tzOffsetMin(ms, tz) * 60000; // second pass settles DST edges
  return ms;
}
function addDays(isoDate, n) {
  const [y, m, d] = isoDate.split('-').map(Number);
  return new Date(Date.UTC(y, m - 1, d + n)).toISOString().slice(0, 10);
}
function weekdayOf(isoDate) {
  const [y, m, d] = isoDate.split('-').map(Number);
  return new Date(Date.UTC(y, m - 1, d)).getUTCDay(); // 0 = Sunday
}
function isValidTz(tz) {
  if (!tz || typeof tz !== 'string') return false;
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: tz });
    return true;
  } catch {
    return false;
  }
}
function offsetLabel(min) {
  const a = Math.abs(min);
  return `UTC${min < 0 ? '-' : '+'}${Math.floor(a / 60)}${a % 60 ? ':' + pad2(a % 60) : ''}`;
}
// canonical (UTC+8) calendar date and timestamp of an instant
const targetIso = (ms = Date.now()) => isoDateIn(ms instanceof Date ? ms.getTime() : ms, TARGET_TZ);
function targetTimestamp(ms = Date.now()) {
  const t = ms instanceof Date ? ms.getTime() : ms;
  const p = zonedParts(t, TARGET_TZ);
  return `${p.year}-${pad2(p.month)}-${pad2(p.day)} ${pad2(p.hour)}:${pad2(p.minute)}:${pad2(p.second)}`;
}
// timezone this OS session reports (read-only)
const SYSTEM_TZ = (() => {
  try {
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return isValidTz(tz) ? tz : 'UTC';
  } catch {
    return 'UTC';
  }
})();

// Split one local calendar day (in `tz`) across the UTC+8 days it overlaps, weighted by elapsed time.
// For the local "today" only the part up to `nowMs` counts. Returns [{date, frac}];
// a single part with the same date means the zones agree for that day (identity).
function spreadLocalDay(localDate, tz, nowMs = Date.now()) {
  const start = zonedToUtcMs(localDate, 0, 0, tz);
  let end = zonedToUtcMs(addDays(localDate, 1), 0, 0, tz);
  if (nowMs > start && nowMs < end) end = nowMs;
  if (end <= start) return [{ date: targetIso(start), frac: 1 }];
  const segs = new Map();
  let t = start;
  while (t < end) {
    const d = targetIso(t);
    const next = Math.min(zonedToUtcMs(addDays(d, 1), 0, 0, TARGET_TZ), end);
    if (next <= t) break;
    segs.set(d, (segs.get(d) || 0) + (next - t));
    t = next;
  }
  const span = end - start;
  return [...segs].map(([date, w]) => ({ date, frac: w / span }));
}

// Whether `tz` has the exact same day boundaries as TARGET_TZ over [startIso, endIso].
function isZoneAlignedToTarget(tz, startIso, endIso) {
  if (tz === TARGET_TZ) return true;
  const sMs = zonedToUtcMs(startIso, 0, 0, TARGET_TZ);
  const eMs = zonedToUtcMs(addDays(endIso, 1), 0, 0, TARGET_TZ);
  const mMs = Math.floor((sMs + eMs) / 2);
  return (
    tzOffsetMin(sMs, tz) === tzOffsetMin(sMs, TARGET_TZ) &&
    tzOffsetMin(mMs, tz) === tzOffsetMin(mMs, TARGET_TZ) &&
    tzOffsetMin(eMs, tz) === tzOffsetMin(eMs, TARGET_TZ)
  );
}

// Apportion a usage cell by fractions; integer token fields use largest-remainder so sums stay exact.
const TOKEN_FIELDS = ['input', 'output', 'cr', 'cw', 'total'];
function apportionCell(cell, fracs) {
  const out = fracs.map((f) => ({ ...cell, cost: (cell.cost || 0) * f }));
  for (const k of TOKEN_FIELDS) {
    const v = Math.round(cell[k] || 0);
    const raw = fracs.map((f) => v * f);
    const ints = raw.map(Math.floor);
    let rem = v - ints.reduce((a, b) => a + b, 0);
    const order = raw.map((r, i) => [r - ints[i], i]).sort((a, b) => b[0] - a[0]);
    for (let j = 0; rem > 0 && order.length; j = (j + 1) % order.length, rem--) ints[order[j][1]]++;
    ints.forEach((x, i) => {
      out[i][k] = x;
    });
  }
  return out;
}
const isEmptyCell = (c) => !c.total && !c.input && !c.output && !c.cr && !c.cw && !c.cost;
// Re-date a cell into UTC+8 parts [{date, frac, last_active_at?}], dropping empty slivers.
function splitCellByDates(cell, parts) {
  if (parts.length === 1) {
    const p = parts[0];
    return [{ ...cell, date: p.date, last_active_at: p.last_active_at ?? cell.last_active_at ?? '' }];
  }
  return apportionCell(cell, parts.map((p) => p.frac))
    .map((c, i) => ({
      ...c,
      date: parts[i].date,
      last_active_at: parts[i].last_active_at ?? (cell.last_active_at?.startsWith(parts[i].date) ? cell.last_active_at : ''),
    }))
    .filter((c) => !isEmptyCell(c));
}

// ---------- arg parsing: subcommands (today/week/month/year/7d) + flags ----------
// Range arguments are NOT forwarded directly to tokscale: the UTC+8 range is computed here and tokscale
// is queried with a source-local window wide enough to cover it.
const argv = process.argv.slice(2);
const pass = []; // non-range passthrough args for tokscale (-c, --home, ...)
let days = null;
let fmt = 'table';
let isSyncOnly = false;
let noSync = false;
let replaceAll = false;
let rangeKind = null; // today | yesterday | week | month | year | days | custom
let yearArg = null;
let sinceArg = null;
let untilArg = null;

// Show help if requested
if (argv.includes('-h') || argv.includes('--help') || argv[0] === 'help') {
  console.log(`tsusage - AI token usage and cost report by day x app x model (dates in ${TARGET_TZ} / ${TARGET_TZ_LABEL})

Usage:
  tsusage [command] [options]

Subcommands:
  today            Show today's usage (default)
  daily            Show today's usage
  yesterday        Show yesterday's usage
  week             Show current natural week (Mon-Sun)
  month            Show current month usage
  year [YYYY]      Show a whole year (default: current year)
  <N>d             Show last N days (e.g. tsusage 7d, tsusage 30d)

Options:
  --today, --yesterday, --week, --month, --year [YYYY]
  --days <N>       Show last N days
  --since <DATE>   Start date (YYYY-MM-DD, ${TARGET_TZ_LABEL})
  --until <DATE>   End date (YYYY-MM-DD, ${TARGET_TZ_LABEL})
  --sync           Silently sync usage to the Hub and exit (default range: last ${SYNC_DEFAULT_DAYS} days)
  --no-sync        Show the local table only, do not upload
  --replace-all    Let the Hub fully rewrite this machine's rows for the whole range
                   (default: only the last ${REPLACE_WINDOW_DAYS} days are rewritten, older days are upsert-only)
  -c, --client     Filter by client(s), comma-separated (e.g. -c workbuddy,codex); disables upload
  --md, --markdown Output as Markdown table
  --csv            Output as CSV
  --table          Output as ASCII boxed table (default)
  --home <PATH>    Override home directory for logs

Timezone:
  All dates (local display and upload) are ${TARGET_TZ} (${TARGET_TZ_LABEL}). This machine's zone and
  tokscale's pinned zone are only read, never changed; data is re-bucketed inside this script.

Hub (multi-machine, configured directly at top of tsdaily.mjs - no env vars needed):
  HUB_URL      = ${HUB_URL || '(empty - edit HUB_URL at top of tsdaily.mjs to enable sync)'}
  MACHINE_NAME = ${MACHINE_NAME || '(auto: <Win|Mac|Linux>-<hostname>)'}
  AUTH_TOKEN   = ${AUTH_TOKEN ? '(set)' : '(empty)'}

Trae (offline) options:
  TRAE_KEY_FILE    Path to decrypted_key.json (raw 32-byte SQLCipher key, 64 hex)
  TRAE_DB_PATH     Path to Trae's encrypted database.db (default: auto-detect)
  TRAE_CLIENT_LABEL App label for Trae rows (default: trae-solo)
  TRAE_NO_COST=1   Zero out Trae cost (no built-in price table applied)

Cindy (offline) options:
  CINDY_MODE       'agent' (default: attribute to pi/claude/codex, best with tokscale extraScanPaths),
                   'cindy' (attribute Cindy-owned sessions to 'cindy'), or 'off' (skip Cindy dirs/DB)
  CINDY_DB_PATH    Path to Cindy's cindy-*.db (default: auto-detect in %APPDATA%/CindyGlobal)
  CINDY_DIR        Override CindyGlobal directory (also used for pi-agent-home / codex-home)
  CINDY_CLIENT_LABEL App label when CINDY_MODE=cindy or non-CLI fallback (default: cindy)
  CINDY_NO_COST=1  Zero out estimated Cindy cost when cost_amount is 0
  CLAUDE_CONFIG_DIR Override Claude Code config dir (default: ~/.claude)
  MAGPIE_DIR       Override Magpie config dir for ACP deduplication (default: ~/.config/magpie)
  TSDAILY_NO_DEDUP=1 Disable Cindy session / Magpie ACP deduplication (debug)

ChatGPT Work (offline) options:
  NO_CHATGPT_WORK=1  Keep 'codex' label (do not rename to chatgpt-work)
  CHATGPT_WORK_LABEL App label for ChatGPT Work rows (default: chatgpt-work)

Live model prices (models.dev, used by Trae/Cindy fallback estimates):
  TSDAILY_NO_LIVE_PRICES=1  Disable fetching; use only the built-in price table
  TSDAILY_PRICE_URL     Override price source (default: https://models.dev/api.json)
  TSDAILY_PRICE_TTL_MS  Cache TTL in ms (default: 86400000 = 24h)
  TSDAILY_PRICE_CACHE   Cache file path (default: %TEMP%/tsusage-model-prices.json)

Examples:
  tsusage                  # Today's breakdown table (UTC+8 day)
  tsusage week             # This natural week (Mon-Sun, UTC+8)
  tsusage month            # This month's breakdown table
  tsusage year 2026        # Whole year 2026
  tsusage 7d -c workbuddy  # WorkBuddy usage over last 7 days (local only)
  tsusage month --md       # Markdown table for this month
  tsusage --sync           # Background sync of the last ${SYNC_DEFAULT_DAYS} days to the Hub
`);
  process.exit(0);
}

let clientFilter = null;
const TOKSCALE_KNOWN_CLIENTS = new Set([
  'opencode', 'claude', 'codex', 'cursor', 'gemini', 'amp', 'droid', 'openclaw',
  'pi', 'kimi', 'qwen', 'roocode', 'kilocode', 'mux', 'kilo', 'crush', 'hermes',
  'copilot', 'goose', 'codebuff', 'antigravity', 'zed', 'kiro', 'trae', 'warp',
  'cline', '9router', 'gjc', 'grok', 'jcode', 'commandcode', 'micode',
  'antigravity-cli', 'junie', 'zcode', 'opencodereview', 'codebuddy', 'workbuddy',
  'devin-cli', 'devin-desktop', 'senpi', 'augment', 'kimchi', 'reasonix',
  'prime-agent', 'freebuff', 'cherrystudio', 'dsh', 'mcode', 'fx', 'omp',
  'lmstudio', 'unsloth', 'hindsight', 'synthetic', 'micode-desktop', 'muse',
  'antigravity-extension'
]);

const ISO_DATE_RE = /^\d{4}-\d{2}-\d{2}$/;
for (let i = 0; i < argv.length; i++) {
  const a = argv[i];
  if (a === 'today' || a === 'daily' || a === '--today' || a === '--daily') rangeKind = 'today';
  else if (a === 'yesterday' || a === '--yesterday') rangeKind = 'yesterday';
  else if (a === 'week' || a === '--week') rangeKind = 'week';
  else if (a === 'month' || a === '--month') rangeKind = 'month';
  else if (a === 'year' || a === '--year') {
    rangeKind = 'year';
    if (/^\d{4}$/.test(argv[i + 1] || '')) yearArg = argv[++i];
  } else if (/^\d+d$/i.test(a)) {
    days = Number(a.slice(0, -1));
    rangeKind = 'days';
  } else if (a === '--days') {
    days = Number(argv[++i]);
    rangeKind = 'days';
  } else if (a === '--since') {
    sinceArg = argv[++i];
    rangeKind = 'custom';
  } else if (a === '--until') {
    untilArg = argv[++i];
    rangeKind = 'custom';
  } else if (a === '--sync') isSyncOnly = true;
  else if (a === '--no-sync') noSync = true;
  else if (a === '--replace-all') replaceAll = true;
  else if (a === '--md' || a === '--markdown') fmt = 'md';
  else if (a === '--csv') fmt = 'csv';
  else if (a === '--table') fmt = 'table';
  else if (a === '-c' || a === '--client') {
    const raw = argv[++i] || '';
    clientFilter = raw.split(',').map((s) => s.trim().toLowerCase()).filter(Boolean);
    const validTokscale = clientFilter
      .map((c) => (c === 'chatgpt-work' || c === 'chatgpt' || c === 'work' ? 'codex' : c))
      .filter((c) => TOKSCALE_KNOWN_CLIENTS.has(c));
    if (validTokscale.length) {
      pass.push('-c', [...new Set(validTokscale)].join(','));
    }
  } else if (a === '--home') pass.push(a, argv[++i]);
  else pass.push(a);
}
for (const [flag, v] of [['--since', sinceArg], ['--until', untilArg]]) {
  if (v != null && !ISO_DATE_RE.test(v)) {
    console.error(`tsusage: ${flag} expects YYYY-MM-DD (${TARGET_TZ_LABEL}), got "${v}"`);
    process.exit(1);
  }
}

// The UTC+8 date range being reported, as [start, end] (inclusive, YYYY-MM-DD).
function computeRange(nowMs = Date.now()) {
  const today = targetIso(nowMs);
  switch (rangeKind) {
    case 'custom': {
      const s = sinceArg || untilArg || today;
      const e = untilArg || today;
      return s <= e ? [s, e] : [e, s];
    }
    case 'days': {
      const n = Math.max(1, Math.floor(days) || 1);
      return [addDays(today, -(n - 1)), today];
    }
    case 'yesterday': {
      const d = addDays(today, -1);
      return [d, d];
    }
    case 'week': {
      const monday = addDays(today, -((weekdayOf(today) + 6) % 7));
      return [monday, addDays(monday, 6)];
    }
    case 'month': {
      const first = today.slice(0, 8) + '01';
      const last = addDays(addDays(first, 32).slice(0, 8) + '01', -1);
      return [first, last];
    }
    case 'year': {
      const y = yearArg || today.slice(0, 4);
      return [`${y}-01-01`, `${y}-12-31`];
    }
    case 'today':
      return [today, today];
    default:
      return isSyncOnly ? [addDays(today, -(SYNC_DEFAULT_DAYS - 1)), today] : [today, today];
  }
}

// ---------- pinned tokscale release this schema mapping was verified against ----------
const PINNED_VERSION = '4.16.0';
const tokscaleVersion = process.env.TOKSCALE_VERSION || PINNED_VERSION;

// ---------- locate tokscale: override -> installed binary -> npx ----------
function resolveTokscale() {
  const override = process.env.TOKSCALE_CMD;
  if (override && override.trim()) return { cmd: override.trim(), pre: [] };
  const probeCmd = isWin ? (process.env.ComSpec || 'cmd.exe') : 'tokscale';
  const probeArgs = isWin ? ['/d', '/s', '/c', 'tokscale', '--version'] : ['--version'];
  const probe = spawnSync(probeCmd, probeArgs, { stdio: 'ignore', shell: false });
  if (!probe.error && probe.status === 0) return { cmd: 'tokscale', pre: [] };
  return { cmd: 'npx', pre: ['--yes', `tokscale@${tokscaleVersion}`] };
}


// ============================================================================
// Trae (SQLCipher 4) offline reader — pure JS, no native deps
// ============================================================================
const TRAE_PRICES = {
  // approximate USD per 1M tokens: [input, output, cacheRead]; unknown -> 0
  'deepseek-v3': [0.27, 1.1, 0.07],
  'deepseek-v3.1': [0.27, 1.1, 0.07],
  'deepseek-v3.2': [0.27, 1.1, 0.07],
  'deepseek-r1': [0.55, 2.19, 0.14],
  'deepseek': [0.27, 1.1, 0.07],
  'kimi-k2': [0.55, 2.2, 0.14],
  'kimi-k2.5': [0.55, 2.2, 0.14],
  'claude-opus-4': [15, 75, 1.5],
  'claude-sonnet-4': [3, 15, 0.3],
  'claude-haiku-4': [0.8, 4, 0.08],
  'gpt-5': [10, 30, 2.5],
  'gpt-5-mini': [0.4, 1.6, 0.1],
  'gpt-4o': [2.5, 10, 1.25],
  'qwen3-max': [0.7, 1.4, 0.18],
  'qwen3-coder': [0.7, 1.4, 0.18],
  'glm-4.5': [0.5, 1.5, 0.13],
  'glm-4.6': [0.5, 1.5, 0.13],
  'glm-5': [0.6, 1.8, 0.15],
  'doubao': [0.8, 2.0, 0.20],
  'seed': [0.8, 2.0, 0.20],
  // Gemini (shared with the Cindy offline reader fallback)
  'gemini-3.8-flash': [0.75, 3.75, 0.075],
  'gemini-3.7-flash': [0.75, 3.75, 0.075],
};

// ============================================================================
// Live model prices from models.dev (free JSON API), cached locally.
// Lookup order for offline-reader cost fallback:
//   DB cost_amount -> live models.dev price -> built-in TRAE_PRICES -> 0
// ============================================================================
const PRICE_SOURCE_URL = process.env.TSDAILY_PRICE_URL || 'https://models.dev/api.json';
const PRICE_CACHE_TTL_MS = Number(process.env.TSDAILY_PRICE_TTL_MS || 24 * 3600 * 1000);
const PRICE_CACHE_FILE =
  process.env.TSDAILY_PRICE_CACHE || path.join(os.tmpdir(), 'tsusage-model-prices.json');
// first-party providers win over aggregators when both list the same model id
const PRICE_PREFERRED_PROVIDERS = ['google', 'google-vertex', 'openai', 'anthropic', 'moonshotai', 'deepseek'];

let livePrices = null; // Map<normalized model id, [input, output, cacheRead, cacheWrite]>

function normalizePriceKey(model) {
  return (model || '')
    .toLowerCase()
    .split('#')[0]
    .trim()
    .split('/')
    .pop();
}

async function loadLivePrices() {
  if (process.env.TSDAILY_NO_LIVE_PRICES) return null;
  if (livePrices) return livePrices;

  // 1) fresh local cache
  try {
    const cached = JSON.parse(fs.readFileSync(PRICE_CACHE_FILE, 'utf8'));
    if (Number.isFinite(cached.fetchedAt) && Date.now() - cached.fetchedAt < PRICE_CACHE_TTL_MS && cached.prices) {
      livePrices = new Map(Object.entries(cached.prices));
      return livePrices;
    }
  } catch {
    /* no cache yet */
  }

  // 2) fetch from source
  try {
    const res = await fetch(PRICE_SOURCE_URL, { signal: AbortSignal.timeout(5000) });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const api = await res.json();
    const map = new Map();
    const addProvider = (prov) => {
      const models = api?.[prov]?.models;
      if (!models || typeof models !== 'object') return;
      for (const [id, m] of Object.entries(models)) {
        const p = m?.cost || m?.pricing; // upstream renamed cost -> pricing at some point; accept both
        if (!p || typeof p !== 'object') continue;
        const inP = Number(p.input) || 0;
        const outP = Number(p.output) || 0;
        if (inP <= 0 && outP <= 0) continue; // skip free-plan / zero-price listings
        const key = normalizePriceKey(id);
        if (!key || map.has(key)) continue;
        map.set(key, [inP, outP, Number(p.cache_read) || 0, Number(p.cache_write) || 0]);
      }
    };
    const names = Object.keys(api || {});
    for (const prov of names.filter((n) => PRICE_PREFERRED_PROVIDERS.includes(n))) addProvider(prov);
    for (const prov of names.filter((n) => !PRICE_PREFERRED_PROVIDERS.includes(n))) addProvider(prov);
    livePrices = map;
    try {
      fs.writeFileSync(
        PRICE_CACHE_FILE,
        JSON.stringify({ fetchedAt: Date.now(), source: PRICE_SOURCE_URL, prices: Object.fromEntries(map) }),
      );
    } catch {
      /* cache write is best-effort */
    }
    return map;
  } catch (e) {
    if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] live prices unavailable, using built-in table: ' + e.message);
    return null;
  }
}

function lookupLivePrice(model) {
  if (!livePrices) return null;
  return livePrices.get(normalizePriceKey(model)) || null;
}

function estimateTraeCost(model, tu) {
  if (process.env.TRAE_NO_COST) return 0;
  // live models.dev price (per 1M tokens: input, output, cacheRead, cacheWrite) wins
  let p = lookupLivePrice(model);
  if (!p) {
    const m = (model || '').toLowerCase();
    const key = Object.keys(TRAE_PRICES).find((k) => m.includes(k) || k.includes(m));
    p = key ? TRAE_PRICES[key] : null;
  }
  if (!p) return 0;
  return (
    (p[0] * (tu.prompt_tokens || 0) +
      p[1] * (tu.completion_tokens || 0) +
      p[2] * (tu.cache_read_input_tokens || 0) +
      (p[3] || 0) * (tu.cache_creation_input_tokens || 0)) /
    1e6
  );
}

function extractTraeModel(ctx) {
  const candidates = [
    ctx?.model_info?.config_name,
    ctx?.model_info?.model_key,
    ctx?.model_info?.model,
    ctx?.persist_user_message_context?.model_info?.config_name,
    ctx?.persist_user_message_context?.model_info?.model_key,
    ctx?.token_usage?.model,
    ctx?.model,
  ];
  for (const v of candidates) if (v && typeof v === 'string' && v.trim()) return v.trim();
  return 'unknown';
}

// Locate Trae encrypted db + key file. Returns null when either is missing.
function resolveTraeSource() {
  const dbPath = process.env.TRAE_DB_PATH;
  const keyPath = process.env.TRAE_KEY_FILE;
  const client = process.env.TRAE_CLIENT_LABEL || 'trae-solo';
  const appData = process.env.APPDATA || (isWin ? '' : process.env.HOME || '');
  const dbCandidates = dbPath
    ? [dbPath]
    : [
        path.join(appData, 'TRAE SOLO CN', 'ModularData', 'ai-agent', 'database.db'),
        path.join(appData, 'Trae CN', 'ModularData', 'ai-agent', 'database.db'),
        path.join(appData, 'Trae', 'User', 'database.db'),
      ];
  const keyCandidates = keyPath
    ? [keyPath]
    : [
        path.join(process.cwd(), 'decrypted_key.json'),
        path.join(appData, 'TRAE SOLO CN', 'decrypted_key.json'),
        path.join(appData, 'Trae CN', 'decrypted_key.json'),
        path.join(process.env.USERPROFILE || appData, '.trae', 'decrypted_key.json'),
      ];
  let foundDb = null;
  for (const p of dbCandidates) if (p && fs.existsSync(p)) { foundDb = p; break; }
  if (!foundDb) return null;
  let foundKey = null;
  for (const p of keyCandidates) if (p && fs.existsSync(p)) { foundKey = p; break; }
  if (!foundKey) return null;
  return { dbPath: foundDb, keyPath: foundKey, client };
}

// Page-level SQLCipher 4 decryption: AES-256-CBC, HMAC-SHA512, reserve=80, page=4096.
// Mirrors trae-db-decrypt's decrypt_db.py exactly so it reads real Trae databases.
function decryptTraeToBuffer(dbPath, encKeyHex) {
  const encKey = Buffer.from(encKeyHex, 'hex');
  if (encKey.length !== 32) throw new Error('enc_key must be 32 bytes (64 hex chars)');
  const PAGE_SZ = 4096, RESERVE = 80, SALT = 16, IV = 16;
  const buf = fs.readFileSync(dbPath);
  const totalPages = Math.floor(buf.length / PAGE_SZ);
  const out = Buffer.alloc(buf.length);
  for (let pgno = 1; pgno <= totalPages; pgno++) {
    const page = buf.subarray((pgno - 1) * PAGE_SZ, pgno * PAGE_SZ);
    const iv = page.subarray(PAGE_SZ - RESERVE, PAGE_SZ - RESERVE + IV);
    let decrypted;
    if (pgno === 1) {
      const enc = page.subarray(SALT, PAGE_SZ - RESERVE);
      const cipher = crypto.createDecipheriv('aes-256-cbc', encKey, iv);
      cipher.setAutoPadding(false);
      const d = Buffer.concat([cipher.update(enc), cipher.final()]);
      decrypted = Buffer.concat([Buffer.from('SQLite format 3'), Buffer.alloc(1), d, Buffer.alloc(RESERVE)]);
    } else {
      const enc = page.subarray(0, PAGE_SZ - RESERVE);
      const cipher = crypto.createDecipheriv('aes-256-cbc', encKey, iv);
      cipher.setAutoPadding(false);
      const d = Buffer.concat([cipher.update(enc), cipher.final()]);
      decrypted = Buffer.concat([d, Buffer.alloc(RESERVE)]);
    }
    decrypted.copy(out, (pgno - 1) * PAGE_SZ);
  }
  return out;
}

// Pure parser: chat_turn rows -> normalized usage rows (no date-range/client filtering).
function parseTraeRows(recs) {
  const out = [];
  for (const rec of recs) {
    let ctx;
    try { ctx = JSON.parse(rec.context); } catch { continue; }
    const tu = ctx.token_usage || {};
    const total = tu.total_tokens || 0;
    if (!total) continue;
    const tsSec = Number(rec.created_at) || 0;
    if (!tsSec) continue;
    const tsMs = tsSec * 1000;
    const date = targetIso(tsMs);
    const model = extractTraeModel(ctx);
    out.push({
      date,
      client: null,
      model,
      input: tu.prompt_tokens || 0,
      output: tu.completion_tokens || 0,
      cr: tu.cache_read_input_tokens || 0,
      cw: tu.cache_creation_input_tokens || 0,
      total,
      cost: estimateTraeCost(model, tu),
      last_active_at: targetTimestamp(tsMs),
    });
  }
  return out;
}

// Read Trae usage within [start,end] (YYYY-MM-DD), honoring an optional client filter.
function readTraeUsage(range, clientFilter) {
  const src = resolveTraeSource();
  if (!src) return [];
  if (clientFilter && !clientFilter.includes(src.client) && !clientFilter.includes('trae')) return [];
  const [start, end] = range;
  const keyJson = JSON.parse(fs.readFileSync(src.keyPath, 'utf8'));
  if (!keyJson.enc_key) throw new Error('decrypted_key.json missing enc_key');
  const plain = decryptTraeToBuffer(src.dbPath, keyJson.enc_key);
  const tmp = path.join(os.tmpdir(), `trae_dec_${process.pid}.db`);
  fs.writeFileSync(tmp, plain);
  const rows = [];
  try {
    const db = new DatabaseSync(tmp, { readOnly: true });
    const recs = db
      .prepare("SELECT created_at, context FROM chat_turn WHERE context IS NOT NULL")
      .all();
    for (const r of parseTraeRows(recs)) {
      if (r.date < start || r.date > end) continue;
      rows.push({ ...r, client: src.client });
    }
    db.close();
  } finally {
    try { fs.unlinkSync(tmp); } catch { /* ignore */ }
  }
  return rows;
}

function parseClientFilter() {
  return clientFilter;
}

// ============================================================================
// Codex session originator resolver — distinguishes codex_work_desktop from codex
// ============================================================================
function resolveCodexSessionOriginator(sessionId, homeDir = getHomeOverride()) {
  const m = sessionId && sessionId.match(/^rollout-(\d{4})-(\d{2})-(\d{2})T/);
  if (!m) return null;
  const extraCodex = readTokscaleExtraScanPaths(homeDir).codex || [];
  const candidates = [path.join(homeDir, '.codex', 'sessions', m[1], m[2], m[3], `${sessionId}.jsonl`)];
  for (const dir of extraCodex) {
    candidates.push(path.join(dir, m[1], m[2], m[3], `${sessionId}.jsonl`));
    candidates.push(path.join(dir, `${sessionId}.jsonl`));
  }
  const p = candidates.find((c) => fs.existsSync(c));
  if (!p) return null;
  try {
    const fd = fs.openSync(p, 'r');
    const buf = Buffer.alloc(2048);
    fs.readSync(fd, buf, 0, 2048, 0);
    fs.closeSync(fd);
    const s = buf.toString('utf8');
    const idx = s.indexOf('originator');
    if (idx === -1) return null;
    const colon = s.indexOf(':', idx);
    const q1 = s.indexOf('"', colon);
    const q2 = s.indexOf('"', q1 + 1);
    if (q1 !== -1 && q2 !== -1) {
      return s.slice(q1 + 1, q2);
    }
    return null;
  } catch {
    return null;
  }
}

// ============================================================================
// Cindy & Magpie offline readers + session-priority deduplication
// ============================================================================

function getHomeOverride() {
  const hi = pass.indexOf('--home');
  if (hi !== -1 && pass[hi + 1]) return path.resolve(pass[hi + 1]);
  return process.env.USERPROFILE || process.env.HOME || os.homedir();
}

function uniqueExistingDirs(candidates) {
  const out = [];
  const seen = new Set();
  for (const dir of candidates) {
    if (!dir || !fs.existsSync(dir)) continue;
    let real = dir;
    try {
      real = fs.realpathSync(dir);
    } catch {
      real = path.resolve(dir);
    }
    if (seen.has(real)) continue;
    seen.add(real);
    out.push(dir);
  }
  return out;
}

function resolveCindyDirs(homeDir = getHomeOverride()) {
  if (process.env.CINDY_DIR) return uniqueExistingDirs([process.env.CINDY_DIR]);
  if (process.env.CINDY_DB_PATH) return uniqueExistingDirs([path.dirname(process.env.CINDY_DB_PATH)]);
  const candidates = [];
  if (process.env.APPDATA) candidates.push(path.join(process.env.APPDATA, 'CindyGlobal'));
  if (process.platform === 'darwin') {
    candidates.push(path.join(homeDir, 'Library', 'Application Support', 'CindyGlobal'));
  }
  candidates.push(path.join(homeDir, '.config', 'CindyGlobal'));
  return uniqueExistingDirs(candidates);
}

function resolveCindySources(homeDir = getHomeOverride()) {
  const customPath = process.env.CINDY_DB_PATH;
  if (customPath && fs.existsSync(customPath)) {
    return [customPath];
  }

  const out = [];
  const seen = new Set();
  for (const cindyDir of resolveCindyDirs(homeDir)) {
    try {
      const files = fs.readdirSync(cindyDir);
      for (const f of files) {
        if (!f.startsWith('cindy-') || !f.endsWith('.db') || f.includes('.bak') || f.includes('.lock')) continue;
        const full = path.join(cindyDir, f);
        if (!seen.has(full)) {
          seen.add(full);
          out.push(full);
        }
      }
    } catch {
      /* ignore unreadable dir */
    }
  }
  return out;
}

function resolveClaudeDirs(homeDir = getHomeOverride()) {
  return uniqueExistingDirs([process.env.CLAUDE_CONFIG_DIR, path.join(homeDir, '.claude')]);
}

function resolveMagpieDirs(homeDir = getHomeOverride()) {
  if (process.env.MAGPIE_DIR) return uniqueExistingDirs([process.env.MAGPIE_DIR]);
  const candidates = [];
  if (process.env.APPDATA) candidates.push(path.join(process.env.APPDATA, 'magpie'));
  if (process.platform === 'darwin') {
    candidates.push(path.join(homeDir, 'Library', 'Application Support', 'magpie'));
  }
  candidates.push(path.join(homeDir, '.config', 'magpie'));
  return uniqueExistingDirs(candidates);
}

function resolveTokscaleSettingsFiles(homeDir = getHomeOverride()) {
  const candidates = [];
  if (process.env.XDG_CONFIG_HOME) {
    candidates.push(path.join(process.env.XDG_CONFIG_HOME, 'tokscale', 'settings.json'));
  }
  if (process.platform === 'darwin') {
    candidates.push(path.join(homeDir, 'Library', 'Application Support', 'tokscale', 'settings.json'));
  }
  if (process.env.APPDATA) {
    candidates.push(path.join(process.env.APPDATA, 'tokscale', 'settings.json'));
  }
  candidates.push(path.join(homeDir, '.config', 'tokscale', 'settings.json'));
  const out = [];
  const seen = new Set();
  for (const f of candidates) {
    if (!f || !fs.existsSync(f)) continue;
    let real = f;
    try {
      real = fs.realpathSync(f);
    } catch {
      real = path.resolve(f);
    }
    if (!seen.has(real)) {
      seen.add(real);
      out.push(f);
    }
  }
  return out;
}

function readTokscaleExtraScanPaths(homeDir = getHomeOverride()) {
  const out = {};
  for (const file of resolveTokscaleSettingsFiles(homeDir)) {
    try {
      const cfg = JSON.parse(fs.readFileSync(file, 'utf8'));
      const extra = cfg?.scanner?.extraScanPaths;
      if (!extra || typeof extra !== 'object') continue;
      for (const [client, list] of Object.entries(extra)) {
        if (!Array.isArray(list)) continue;
        const key = String(client).toLowerCase();
        if (!out[key]) out[key] = [];
        for (const p of list) {
          if (typeof p === 'string' && p.trim()) out[key].push(p.trim());
        }
      }
    } catch {
      /* ignore invalid/unreadable settings.json */
    }
  }
  return out;
}

function isDirCoveredByTokscale(targetDir, configuredPaths) {
  if (!targetDir || !Array.isArray(configuredPaths) || !configuredPaths.length || !fs.existsSync(targetDir)) {
    return false;
  }
  let targetReal;
  try {
    targetReal = fs.realpathSync(targetDir);
  } catch {
    targetReal = path.resolve(targetDir);
  }
  for (const p of configuredPaths) {
    if (!p || !fs.existsSync(p)) continue;
    let pReal;
    try {
      pReal = fs.realpathSync(p);
    } catch {
      pReal = path.resolve(p);
    }
    if (targetReal === pReal || targetReal.startsWith(pReal + path.sep)) {
      return true;
    }
  }
  return false;
}

function walkFiles(dir, ext = '.jsonl', minMtimeMs = 0) {
  const out = [];
  if (!dir || !fs.existsSync(dir)) return out;
  const stack = [dir];
  while (stack.length) {
    const cur = stack.pop();
    let entries;
    try {
      entries = fs.readdirSync(cur, { withFileTypes: true });
    } catch {
      continue;
    }
    for (const ent of entries) {
      const p = path.join(cur, ent.name);
      if (ent.isDirectory()) {
        stack.push(p);
      } else if (ent.isFile() || ent.isSymbolicLink()) {
        if (ext && !ent.name.endsWith(ext)) continue;
        if (minMtimeMs > 0) {
          try {
            if (fs.statSync(p).mtimeMs < minMtimeMs) continue;
          } catch {
            continue;
          }
        }
        out.push(p);
      }
    }
  }
  return out;
}

function sameRealPath(a, b) {
  if (!a || !b || !fs.existsSync(a) || !fs.existsSync(b)) return false;
  try {
    return fs.realpathSync(a) === fs.realpathSync(b);
  } catch {
    return path.resolve(a) === path.resolve(b);
  }
}

function cleanCindyModel(model) {
  if (!model) return 'unknown';
  return model.split('#')[0].trim();
}

function estimateCindyFallbackCost(model, input, output, reasoning, cr, cw) {
  if (process.env.CINDY_NO_COST) return 0;
  return estimateTraeCost(model, {
    prompt_tokens: input,
    completion_tokens: (output || 0) + (reasoning || 0),
    cache_read_input_tokens: cr,
    cache_creation_input_tokens: cw,
  });
}

// Read session ownership sets from Cindy SQLite databases so Cindy-spawned sessions
// (claude-code / codex / pi) are attributed to Cindy with highest priority.
function readCindyMeta(dbPaths) {
  const claudeSessionIds = new Set();
  const codexSessionIds = new Set();
  const piSessionIds = new Set();

  for (const dbPath of dbPaths) {
    let db;
    try {
      db = new DatabaseSync(dbPath, { readOnly: true });
      const rows = db.prepare('SELECT id, agent_kind, sdk_session_id FROM sessions').all();
      for (const r of rows) {
        const kind = String(r.agent_kind || '').toLowerCase();
        const sid = String(r.sdk_session_id || '').trim();
        if (!sid) continue;
        if (kind === 'cc' || kind === 'claude-code') {
          claudeSessionIds.add(sid);
        } else if (kind === 'codex') {
          codexSessionIds.add(sid);
        } else if (kind === 'pi') {
          const base = path.basename(sid, '.jsonl');
          const m = /([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i.exec(base);
          piSessionIds.add(m ? m[1] : base);
        }
      }
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error(`[tsdaily] Read Cindy sessions meta skipped (${dbPath}):`, e.message);
    } finally {
      if (db) {
        try { db.close(); } catch { /* ignore */ }
      }
    }
  }

  return { claudeSessionIds, codexSessionIds, piSessionIds };
}

function parseCindyPiJsonlLines(lines, range, clientLabel = 'cindy', sourceTz = SYSTEM_TZ) {
  const [start, end] = range;
  const cells = [];
  const coveredLocalPairs = new Set();
  let sessionId = '';

  for (const line of lines) {
    if (!line || !line.trim()) continue;
    let o;
    try {
      o = JSON.parse(line);
    } catch {
      continue;
    }
    if (o.type === 'session' && o.id) {
      sessionId = String(o.id);
      continue;
    }
    const u = o.message?.usage;
    const rawModel = o.message?.model;
    if (!u || !rawModel || rawModel === '<synthetic>') continue;
    const ms = Date.parse(o.timestamp || '');
    if (!Number.isFinite(ms)) continue;

    const model = cleanCindyModel(rawModel);
    const localDate = isoDateIn(ms, sourceTz);
    coveredLocalPairs.add(`${localDate}|pi|${model}`);

    const date = targetIso(ms);
    if (date < start || date > end) continue;

    const input = Number(u.input) || 0;
    const cr = Number(u.cacheRead) || 0;
    const cw = Number(u.cacheWrite) || 0;
    const rawOut = Number(u.output) || 0;
    const rawReas = Number(u.reasoning) || 0;
    const rawTotal = Number(u.totalTokens) || 0;

    let output = rawOut;
    let reasoning = rawReas;
    let total = rawTotal;
    if (rawReas > 0 && rawReas <= rawOut && (input + rawOut + cr + cw === rawTotal || !rawTotal)) {
      output = rawOut - rawReas;
      total = rawTotal || input + rawOut + cr + cw;
    } else if (!total) {
      total = input + output + reasoning + cr + cw;
    }
    if (!total) continue;

    const explicitCost = Number(u.cost?.total) || 0;
    const cost = explicitCost > 0 ? explicitCost : estimateCindyFallbackCost(model, input, output, reasoning, cr, cw);

    cells.push({
      date,
      client: clientLabel,
      model,
      input,
      output,
      cr,
      cw,
      total,
      cost,
      last_active_at: targetTimestamp(ms),
    });
  }

  return { cells, coveredLocalPairs, sessionId };
}

function readCindyPiSessions(cindyDirs, range, clientLabel = 'cindy', sourceTz = SYSTEM_TZ, skipDirs = []) {
  const minMtime = zonedToUtcMs(range[0], 0, 0, TARGET_TZ) - 3600_000;
  const cells = [];
  const coveredLocalPairs = new Set();
  const piDirs = [];
  const skippedDirs = [];

  for (const dir of cindyDirs) {
    const sessDir = path.join(dir, 'pi-agent-home', 'sessions');
    if (!fs.existsSync(sessDir)) continue;
    piDirs.push(sessDir);
    if (skipDirs.length && isDirCoveredByTokscale(sessDir, skipDirs)) {
      skippedDirs.push(sessDir);
      continue;
    }
    for (const file of walkFiles(sessDir, '.jsonl', minMtime)) {
      let raw;
      try {
        raw = fs.readFileSync(file, 'utf8');
      } catch {
        continue;
      }
      const parsed = parseCindyPiJsonlLines(raw.split('\n'), range, clientLabel, sourceTz);
      cells.push(...parsed.cells);
      for (const k of parsed.coveredLocalPairs) coveredLocalPairs.add(k);
    }
  }

  return { cells, coveredLocalPairs, piDirs, skippedDirs };
}

function parseCindyCodexJsonlLines(lines, range, clientLabel = 'cindy', sourceTz = SYSTEM_TZ) {
  const [start, end] = range;
  const cells = [];
  const coveredLocalPairs = new Set();
  let sessionId = '';
  let currentModel = '';
  let prevTotKey = '';

  for (const line of lines) {
    if (!line || !line.trim()) continue;
    let o;
    try {
      o = JSON.parse(line);
    } catch {
      continue;
    }
    if (o.type === 'session_meta' && o.payload?.id) {
      sessionId = String(o.payload.id);
      continue;
    }
    if (o.type === 'turn_context' && o.payload?.model) {
      currentModel = cleanCindyModel(o.payload.model);
      continue;
    }
    if (o.type !== 'event_msg' || o.payload?.type !== 'token_count' || !o.payload?.info?.last_token_usage) {
      continue;
    }
    const info = o.payload.info;
    const t = info.total_token_usage;
    const totKey = t
      ? `${t.input_tokens || 0}|${t.cached_input_tokens || 0}|${t.output_tokens || 0}|${t.reasoning_output_tokens || 0}`
      : '';
    if (totKey && totKey === prevTotKey) continue;
    if (totKey) prevTotKey = totKey;

    const ms = Date.parse(o.timestamp || '');
    if (!Number.isFinite(ms)) continue;
    const model = currentModel || 'unknown';
    const localDate = isoDateIn(ms, sourceTz);
    coveredLocalPairs.add(`${localDate}|codex|${model}`);

    const date = targetIso(ms);
    if (date < start || date > end) continue;

    const u = info.last_token_usage;
    const rawIn = Number(u.input_tokens) || 0;
    const ci = Number(u.cached_input_tokens) || 0;
    const input = Math.max(0, rawIn - ci);
    const cr = ci;
    const cw = Number(u.cache_write_input_tokens) || 0;
    const rawOut = Number(u.output_tokens) || 0;
    const rawReas = Number(u.reasoning_output_tokens) || 0;
    const rawTotal = Number(u.total_tokens) || 0;

    let output = rawOut;
    let reasoning = rawReas;
    if (
      info.last_usage_includes_reasoning === true ||
      (rawReas > 0 && rawReas <= rawOut && rawIn + rawOut === rawTotal)
    ) {
      output = rawOut - rawReas;
    }
    const total = input + cr + cw + output + reasoning;
    if (!total) continue;

    cells.push({
      date,
      client: clientLabel,
      model,
      input,
      output,
      cr,
      cw,
      total,
      cost: estimateCindyFallbackCost(model, input, output, reasoning, cr, cw),
      last_active_at: targetTimestamp(ms),
    });
  }

  return { cells, coveredLocalPairs, sessionId };
}

function readCindyCodexSessions(cindyDirs, range, clientLabel = 'cindy', sourceTz = SYSTEM_TZ, skipDirs = []) {
  const minMtime = zonedToUtcMs(range[0], 0, 0, TARGET_TZ) - 3600_000;
  const cells = [];
  const coveredLocalPairs = new Set();
  const codexDirs = [];
  const skippedDirs = [];
  const seenFiles = new Set();

  for (const dir of cindyDirs) {
    for (const sub of ['sessions', 'archived_sessions']) {
      const sessDir = path.join(dir, 'codex-home', sub);
      if (!fs.existsSync(sessDir)) continue;
      codexDirs.push(sessDir);
      if (skipDirs.length && isDirCoveredByTokscale(sessDir, skipDirs)) {
        skippedDirs.push(sessDir);
        continue;
      }
      for (const file of walkFiles(sessDir, '.jsonl', minMtime)) {
        if (seenFiles.has(file)) continue;
        seenFiles.add(file);
        let raw;
        try {
          raw = fs.readFileSync(file, 'utf8');
        } catch {
          continue;
        }
        const parsed = parseCindyCodexJsonlLines(raw.split('\n'), range, clientLabel, sourceTz);
        cells.push(...parsed.cells);
        for (const k of parsed.coveredLocalPairs) coveredLocalPairs.add(k);
      }
    }
  }

  return { cells, coveredLocalPairs, codexDirs, skippedDirs };
}

function parseClaudeSessionJsonlLines(lines, range, sourceTz = SYSTEM_TZ) {
  const [start, end] = range;
  const dedup = new Map();
  const sessionIds = new Set();
  let rowIdx = 0;

  for (const line of lines) {
    if (!line || !line.trim()) continue;
    let o;
    try {
      o = JSON.parse(line);
    } catch {
      continue;
    }
    if (o.sessionId) sessionIds.add(String(o.sessionId));
    const u = o.message?.usage;
    const rawModel = o.message?.model;
    if (!u || !rawModel || rawModel === '<synthetic>') continue;
    const key = o.message?.id
      ? o.requestId
        ? `${o.message.id}:${o.requestId}`
        : String(o.message.id)
      : o.requestId
        ? String(o.requestId)
        : `row:${rowIdx++}`;
    dedup.set(key, { o, u, rawModel });
  }

  const cells = [];
  const coveredLocalPairs = new Set();
  for (const { o, u, rawModel } of dedup.values()) {
    const ms = Date.parse(o.timestamp || '');
    if (!Number.isFinite(ms)) continue;

    const model = cleanCindyModel(rawModel);
    const localDate = isoDateIn(ms, sourceTz);
    coveredLocalPairs.add(`${localDate}|claude-code|${model}`);

    const date = targetIso(ms);
    if (date < start || date > end) continue;

    const input = Number(u.input_tokens) || 0;
    const output = Number(u.output_tokens) || 0;
    const cr = Number(u.cache_read_input_tokens) || 0;
    const cw = Number(u.cache_creation_input_tokens) || 0;
    const total = input + output + cr + cw;
    if (!total) continue;

    cells.push({
      date,
      client: 'claude',
      model,
      input,
      output,
      cr,
      cw,
      total,
      cost: 0,
      last_active_at: targetTimestamp(ms),
    });
  }

  return { cells, coveredLocalPairs, sessionIds };
}

function readCindyClaudeSessions(claudeSessionIds, range, homeDir = getHomeOverride(), sourceTz = SYSTEM_TZ) {
  const cells = [];
  const coveredLocalPairs = new Set();
  if (!claudeSessionIds || claudeSessionIds.size === 0) return { cells, coveredLocalPairs };

  const minMtime = zonedToUtcMs(range[0], 0, 0, TARGET_TZ) - 3600_000;
  const seenFiles = new Set();

  for (const claudeDir of resolveClaudeDirs(homeDir)) {
    const projectsDir = path.join(claudeDir, 'projects');
    if (!fs.existsSync(projectsDir)) continue;
    for (const file of walkFiles(projectsDir, '.jsonl', minMtime)) {
      const baseId = path.basename(file, '.jsonl');
      const relParts = path.relative(projectsDir, file).split(path.sep);
      const matchesByPath = claudeSessionIds.has(baseId) || relParts.some((seg) => claudeSessionIds.has(seg));
      if (!matchesByPath) continue;

      let real = file;
      try {
        real = fs.realpathSync(file);
      } catch {
        /* ignore */
      }
      if (seenFiles.has(real)) continue;
      seenFiles.add(real);

      let raw;
      try {
        raw = fs.readFileSync(file, 'utf8');
      } catch {
        continue;
      }
      const parsed = parseClaudeSessionJsonlLines(raw.split('\n'), range, sourceTz);
      cells.push(...parsed.cells);
      for (const k of parsed.coveredLocalPairs) coveredLocalPairs.add(k);
    }
  }

  return { cells, coveredLocalPairs };
}

const MAGPIE_ACP_PROVIDER_TO_CLIENT = {
  'agy-cli': 'antigravity-cli',
};

function parseMagpieUsageLines(lines, range) {
  const [start, end] = range;
  const deductions = new Map();

  for (const line of lines) {
    if (!line || !line.trim()) continue;
    let o;
    try {
      o = JSON.parse(line);
    } catch {
      continue;
    }

    let provider = String(o.provider || '').trim();
    if (!provider && typeof o.req === 'string' && o.req.includes('/')) {
      provider = o.req.split('/')[0].trim();
    }
    const targetClient = MAGPIE_ACP_PROVIDER_TO_CLIENT[provider];
    if (!targetClient) continue;

    // Direct CLI calls (agent: "agy" / "antigravity-cli") only exist in antigravity-cli,
    // so they are NOT duplicated by any upper-layer client and must NOT be deducted.
    const agent = String(o.agent || '').trim().toLowerCase();
    if (agent === 'agy' || agent === 'antigravity-cli') continue;

    const ms = Date.parse(o.t || '');
    if (!Number.isFinite(ms)) continue;
    const date = targetIso(ms);
    if (date < start || date > end) continue;

    const model = cleanCindyModel(o.served || o.model || '');
    if (!model || model === 'unknown') continue;

    const input = Number(o.in) || 0;
    const cr = Number(o.cache_read) || 0;
    const cw = Number(o.cache_write) || 0;
    const rawOut = Number(o.out) || 0;
    const rawReas = Number(o.reasoning) || 0;
    const textOut = rawReas > 0 && rawReas <= rawOut ? rawOut - rawReas : rawOut;
    const total = rawReas > rawOut ? input + rawOut + rawReas + cr + cw : input + rawOut + cr + cw;
    if (!total) continue;

    const key = `${date}${SEP}${targetClient}${SEP}${model}`;
    const cur =
      deductions.get(key) || { date, client: targetClient, model, input: 0, output: 0, cr: 0, cw: 0, total: 0 };
    cur.input += input;
    cur.output += textOut;
    cur.cr += cr;
    cur.cw += cw;
    cur.total += total;
    deductions.set(key, cur);
  }

  return deductions;
}

function readMagpieAcpDeductions(range, homeDir = getHomeOverride()) {
  const deductions = new Map();
  let found = false;

  for (const magpieDir of resolveMagpieDirs(homeDir)) {
    const usageFile = path.join(magpieDir, 'usage.jsonl');
    if (!fs.existsSync(usageFile)) continue;
    found = true;
    let raw;
    try {
      raw = fs.readFileSync(usageFile, 'utf8');
    } catch {
      continue;
    }
    const parsed = parseMagpieUsageLines(raw.split('\n'), range);
    for (const [k, v] of parsed) {
      const cur = deductions.get(k) || { ...v, input: 0, output: 0, cr: 0, cw: 0, total: 0 };
      cur.input += v.input;
      cur.output += v.output;
      cur.cr += v.cr;
      cur.cw += v.cw;
      cur.total += v.total;
      deductions.set(k, cur);
    }
  }

  return { found, deductions };
}

// Deduct Magpie-proxied ACP consumption from downstream local ACP CLI cells (e.g. antigravity-cli)
// while keeping direct CLI usage intact. Falls back to upper-layer prefix matching when usage.jsonl is absent.
function applyMagpieAcpDeductions(rawCells, magpieResult) {
  let deductions = magpieResult?.found ? magpieResult.deductions : null;

  if (!deductions) {
    deductions = new Map();
    for (const cell of rawCells.values()) {
      for (const [prefix, targetClient] of Object.entries(MAGPIE_ACP_PROVIDER_TO_CLIENT)) {
        if (cell.client === targetClient) continue;
        const pfx = prefix + '/';
        if (!cell.model.startsWith(pfx)) continue;
        const model = cell.model.slice(pfx.length);
        if (!model) continue;
        const key = `${cell.date}${SEP}${targetClient}${SEP}${model}`;
        const cur =
          deductions.get(key) || { date: cell.date, client: targetClient, model, input: 0, output: 0, cr: 0, cw: 0, total: 0 };
        cur.input += cell.input || 0;
        cur.output += cell.output || 0;
        cur.cr += cell.cr || 0;
        cur.cw += cell.cw || 0;
        cur.total += cell.total || 0;
        deductions.set(key, cur);
      }
    }
  }

  for (const [key, ded] of deductions) {
    const cell = rawCells.get(key);
    if (!cell) continue;
    const origTotal = cell.total || 0;
    const origCost = cell.cost || 0;
    cell.input = Math.max(0, (cell.input || 0) - ded.input);
    cell.output = Math.max(0, (cell.output || 0) - ded.output);
    cell.cr = Math.max(0, (cell.cr || 0) - ded.cr);
    cell.cw = Math.max(0, (cell.cw || 0) - ded.cw);
    cell.total = Math.max(0, origTotal - ded.total);
    cell.cost = origTotal > 0 && cell.total > 0 ? origCost * (cell.total / origTotal) : 0;
    if (cell.total <= 0 || isEmptyCell(cell)) {
      rawCells.delete(key);
    }
  }
}

// Cindy aggregates per *local* day (no per-message timestamps), so each local day is spread across the
// UTC+8 days it overlaps by elapsed time (exact when this machine already runs on UTC+8).
function readCindyUsage(range, clientFilter, sourceTz = SYSTEM_TZ, options = {}) {
  const clientLabel = options.clientLabel || process.env.CINDY_CLIENT_LABEL || 'cindy';
  if (clientFilter && !clientFilter.includes(clientLabel) && !clientFilter.includes('cindy')) {
    return [];
  }

  const dbPaths = options.dbPaths || resolveCindySources();
  if (!dbPaths.length) return [];

  const skipLocalPairs = options.skipLocalPairs || null;
  const skipAgentKinds = options.skipAgentKinds || null;
  const [start, end] = range;
  const localStart = isZoneAlignedToTarget(sourceTz, start, end) ? start : addDays(start, -1);
  const localEnd = isZoneAlignedToTarget(sourceTz, start, end) ? end : addDays(end, 1);
  const out = [];

  for (const dbPath of dbPaths) {
    let db;
    try {
      db = new DatabaseSync(dbPath, { readOnly: true });
      const stmt = db.prepare(`
        SELECT day, agent_kind, model, input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, cost_amount, updated_at
        FROM daily_model_usage
        WHERE day >= ? AND day <= ?
      `);
      const rows = stmt.all(localStart, localEnd);

      for (const r of rows) {
        if (!ISO_DATE_RE.test(String(r.day || ''))) continue;
        const kindRaw = String(r.agent_kind || '').toLowerCase();
        const kindNorm = kindRaw === 'cc' ? 'claude-code' : kindRaw;
        if (skipAgentKinds && skipAgentKinds.has(kindNorm)) continue;

        const model = cleanCindyModel(r.model);
        if (skipLocalPairs && skipLocalPairs.has(`${r.day}|${kindNorm}|${model}`)) continue;

        const input = r.input_tokens || 0;
        const output = r.output_tokens || 0;
        const cr = r.cache_read_tokens || 0;
        const cw = r.cache_create_tokens || 0;
        const total = input + output + cr + cw;
        if (!total) continue;

        let cost = Number(r.cost_amount) || 0;

        if (cost === 0 && typeof estimateTraeCost === 'function' && !process.env.CINDY_NO_COST) {
          cost = estimateCindyFallbackCost(model, input, output, 0, cr, cw);
        }

        let updatedTs = '';
        const rawUpd = Number(r.updated_at);
        if (Number.isFinite(rawUpd) && rawUpd > 0) {
          const ms = rawUpd > 1e12 ? rawUpd : rawUpd * 1000;
          updatedTs = targetTimestamp(ms);
        }

        const cell = { client: clientLabel, model, input, output, cr, cw, total, cost, last_active_at: updatedTs };
        for (const part of splitCellByDates(cell, spreadLocalDay(r.day, sourceTz))) {
          if (part.date < start || part.date > end) continue;
          out.push(part);
        }
      }
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error(`[tsdaily] Read Cindy DB error (${dbPath}):`, e.message);
    } finally {
      if (db) {
        try { db.close(); } catch { /* ignore */ }
      }
    }
  }

  return out;
}

// ============================================================================
// tokscale -> UTC+8 normalization
// ============================================================================
function tokscaleInvoke(cmd, pre, args) {
  // Avoid Node DEP0190 warning by using cmd.exe /c explicitly on Windows without shell: true
  const useCmdWrap = isWin && (cmd === 'npx' || cmd === 'tokscale' || !cmd.toLowerCase().endsWith('.exe'));
  const execCmd = useCmdWrap ? (process.env.ComSpec || 'cmd.exe') : cmd;
  const execArgs = useCmdWrap ? ['/d', '/s', '/c', cmd, ...pre, ...args] : [...pre, ...args];
  return execFileSync(execCmd, execArgs, {
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
    maxBuffer: 1 << 28,
    shell: false,
    cwd: process.env.TSDAILY_CWD || undefined,
  });
}
const parseJsonOutput = (raw) => JSON.parse(raw.slice(raw.indexOf('{'))); // drop any npx banner

// Zone tokscale buckets days/hours in: its pinned `timezone` setting if any, else the system zone.
// Read-only probe (`config get`); this script never modifies tokscale settings or OS env vars.
function resolveTokscaleBucketTz(cmd, pre) {
  try {
    const hi = pass.indexOf('--home');
    const extra = hi !== -1 && pass[hi + 1] ? ['--home', pass[hi + 1]] : [];
    const v = tokscaleInvoke(cmd, pre, ['config', 'get', 'timezone', ...extra]).split(/\r?\n/)[0].trim();
    if (isValidTz(v)) return v;
  } catch {
    /* older tokscale without `config`: falls back to the system zone */
  }
  return SYSTEM_TZ;
}

// tokscale `graph` contributions (days in bucketTz) -> cells dated in UTC+8.
// Days whose boundaries coincide with UTC+8 are re-dated as-is (exact). Other days are split across the
// UTC+8 days they overlap using `tokscale hourly` activity (hour precision); per-model shares inside an
// hour follow that day's model mix. Graph totals stay authoritative: only the date attribution changes.
const tokscaleSum = (t) =>
  t ? (t.input || 0) + (t.output || 0) + (t.cacheRead || 0) + (t.cacheWrite || 0) + (t.reasoning || 0) : 0;
function graphDayNeedsSplit(day, bucketTz, nowMs = Date.now()) {
  return (day.clients || []).length > 0 && spreadLocalDay(day.date, bucketTz, nowMs).length > 1;
}
function normalizeTokscale(contributions, hourlyEntries, bucketTz, nowMs = Date.now()) {
  const hoursByDay = new Map();
  for (const h of hourlyEntries || []) {
    const m = /^(\d{4}-\d{2}-\d{2})[ T](\d{2}):(\d{2})/.exec(h.hour || '');
    if (!m) continue;
    const tokens = (h.input || 0) + (h.output || 0) + (h.cacheRead || 0) + (h.cacheWrite || 0);
    if (!tokens) continue;
    const startMs = zonedToUtcMs(m[1], Number(m[2]), Number(m[3]), bucketTz);
    const mid = startMs + 30 * 60000;
    if (!hoursByDay.has(m[1])) hoursByDay.set(m[1], []);
    hoursByDay.get(m[1]).push({
      target: targetIso(mid),
      ts: targetTimestamp(startMs),
      tokens,
      clients: new Set((h.clients || []).map((s) => String(s).toLowerCase())),
      models: new Set(h.models || []),
    });
  }

  const out = [];
  for (const day of contributions || []) {
    const cells = [];
    const byId = new Map();
    for (const c of day.clients || []) {
      const model = c.modelId || 'unknown';
      const id = c.client + SEP + model;
      let cell = byId.get(id);
      if (!cell) {
        cell = { client: c.client, model, input: 0, output: 0, cr: 0, cw: 0, total: 0, cost: 0, last_active_at: '' };
        byId.set(id, cell);
        cells.push(cell);
      }
      cell.input += c.tokens?.input || 0;
      cell.output += c.tokens?.output || 0;
      cell.cr += c.tokens?.cacheRead || 0;
      cell.cw += c.tokens?.cacheWrite || 0;
      cell.total += tokscaleSum(c.tokens);
      cell.cost += c.cost || 0;
    }
    if (!cells.length) continue;

    const dayParts = spreadLocalDay(day.date, bucketTz, nowMs);
    if (dayParts.length === 1) {
      const d = dayParts[0].date;
      for (const c of cells) {
        let latest = '';
        for (const h of hoursByDay.get(day.date) || []) {
          if (h.target === d && h.clients.has(c.client.toLowerCase()) && (!h.models.size || h.models.has(c.model))) {
            if (h.ts > latest) latest = h.ts;
          }
        }
        out.push({ ...c, date: d, last_active_at: latest });
      }
      continue;
    }
    const alloc = new Map(cells.map((c) => [c, new Map()]));
    const maxTs = new Map(cells.map((c) => [c, new Map()]));
    for (const h of hoursByDay.get(day.date) || []) {
      let cand = cells.filter((c) => h.clients.has(c.client.toLowerCase()) && h.models.has(c.model));
      if (!cand.length) cand = cells.filter((c) => h.clients.has(c.client.toLowerCase()));
      if (!cand.length) cand = cells;
      const w = cand.reduce((s, c) => s + (c.total || 0), 0);
      for (const c of cand) {
        const share = w > 0 ? (c.total || 0) / w : 1 / cand.length;
        const a = alloc.get(c);
        a.set(h.target, (a.get(h.target) || 0) + h.tokens * share);
        const mt = maxTs.get(c);
        if (!mt.has(h.target) || h.ts > mt.get(h.target)) mt.set(h.target, h.ts);
      }
    }
    for (const c of cells) {
      const a = alloc.get(c);
      const mt = maxTs.get(c);
      const s = [...a.values()].reduce((x, y) => x + y, 0);
      // no hourly signal for this cell -> spread by elapsed time of the local day
      const parts =
        s > 0
          ? [...a].map(([date, w]) => ({ date, frac: w / s, last_active_at: mt.get(date) || '' }))
          : dayParts;
      out.push(...splitCellByDates(c, parts));
    }
  }
  return out;
}

// Codex session start (rollout-YYYY-MM-DDThh-mm-ss is UTC) -> { date, ts } in UTC+8, or null.
function codexSessionTargetInfo(sessionId) {
  const m = /^rollout-(\d{4})-(\d{2})-(\d{2})T(\d{2})-(\d{2})-(\d{2})/.exec(sessionId || '');
  if (!m) return null;
  const ms = Date.parse(`${m[1]}-${m[2]}-${m[3]}T${m[4]}:${m[5]}:${m[6]}Z`);
  if (Number.isNaN(ms)) return null;
  return { date: targetIso(ms), ts: targetTimestamp(ms) };
}

// Share of codex usage that came from ChatGPT desktop (codex_work_desktop) per (UTC+8 date, model),
// plus latest UTC+8 session timestamp per (UTC+8 date, isWork, model).
function buildCodexWorkShare(entries, resolveOriginator = resolveCodexSessionOriginator) {
  const byDM = new Map();
  const byM = new Map();
  const tsMap = new Map();
  const bump = (map, key, tot, isWork) => {
    const v = map.get(key) || { work: 0, all: 0 };
    v.all += tot;
    if (isWork) v.work += tot;
    map.set(key, v);
  };
  for (const e of entries || []) {
    if (e.client !== 'codex') continue;
    const tot = (e.input || 0) + (e.output || 0) + (e.cacheRead || 0) + (e.cacheWrite || 0) + (e.reasoning || 0);
    if (!tot) continue;
    const isWork = resolveOriginator(e.sessionId) === 'codex_work_desktop';
    const model = e.model || 'unknown';
    const info = codexSessionTargetInfo(e.sessionId);
    if (info) {
      bump(byDM, info.date + SEP + model, tot, isWork);
      const tk = `${info.date}${SEP}${isWork ? '1' : '0'}${SEP}${model}`;
      if (!tsMap.has(tk) || info.ts > tsMap.get(tk)) tsMap.set(tk, info.ts);
    }
    bump(byM, model, tot, isWork);
  }
  return {
    share(date, model) {
      const v = byDM.get(date + SEP + model) || byM.get(model);
      return v && v.all > 0 ? v.work / v.all : 0;
    },
    lastActive(date, isWork, model) {
      return tsMap.get(`${date}${SEP}${isWork ? '1' : '0'}${SEP}${model}`) || '';
    },
  };
}

// ============================================================================
// Main report (wrapped so this file can also be imported for unit testing)
// ============================================================================
async function runReport() {
  // Warm the live price table early (best-effort; falls back silently offline).
  await loadLivePrices();

  // Fail loudly instead of silently printing zeros when upstream renames a field.
  function assertSchema(graph) {
    if (!Array.isArray(graph?.contributions))
      throw new Error('graph JSON has no "contributions" array (did the `graph` subcommand change?)');
    const day = graph.contributions.find((d) => Array.isArray(d.clients) && d.clients.length);
    if (!day) return; // no usage in range, nothing to validate against
    const c = day.clients[0];
    const missing = ['client', 'modelId', 'tokens', 'cost'].filter((k) => !(k in c));
    if (missing.length)
      throw new Error(`unexpected client schema - missing ${missing.join(', ')}; got [${Object.keys(c).join(', ')}]`);
    const t = c.tokens || {};
    const tMissing = ['input', 'output', 'cacheRead', 'cacheWrite'].filter((k) => !(k in t));
    if (tMissing.length)
      throw new Error(`unexpected tokens schema - missing ${tMissing.join(', ')}; got [${Object.keys(t).join(', ')}]`);
  }

  // ---------- Step 1: read local timezones (read-only; never mutates system vars) ----------
  const nowMs = Date.now();
  const today = targetIso(nowMs);
  const [rangeStart, rangeEnd] = computeRange(nowMs);
  const { cmd, pre } = resolveTokscale();
  const bucketTz = resolveTokscaleBucketTz(cmd, pre);
  const alignedToTarget = isZoneAlignedToTarget(bucketTz, rangeStart, rangeEnd);
  // Widen source-local query by ±1 day when the source zone differs from UTC+8 (max offset diff < 24h).
  const localWindow = alignedToTarget
    ? ['--since', rangeStart, '--until', rangeEnd]
    : ['--since', addDays(rangeStart, -1), '--until', addDays(rangeEnd, 1)];
  if (process.env.TSDAILY_DEBUG)
    console.error(
      `[tsdaily] launcher=${cmd} extra=${JSON.stringify(pre)} system_tz=${SYSTEM_TZ} tokscale_tz=${bucketTz} ` +
        `range(${TARGET_TZ})=${rangeStart}..${rangeEnd} localWindow=${localWindow.join(' ')}`,
    );

  // ---------- Step 2: collect raw usage and normalize everything to UTC+8 ----------
  let raw;
  try {
    raw = tokscaleInvoke(cmd, pre, ['graph', '--no-spinner', ...pass, ...localWindow]);
  } catch (e) {
    const detail = (e.stderr || e.message || '').toString().trim();
    console.error('tsusage: failed to run tokscale.');
    console.error(detail.split('\n').slice(0, 6).join('\n'));
    if (/not recognized|cannot find|not found|ENOENT|no such file/i.test(detail))
      console.error('Hint: install Node >= 18, or set TOKSCALE_CMD to an existing tokscale binary.');
    process.exit(1);
  }

  let graph;
  try {
    graph = parseJsonOutput(raw);
    assertSchema(graph);
  } catch (e) {
    console.error('tsusage: could not interpret tokscale output: ' + e.message);
    console.error(`Pinned version: ${tokscaleVersion}. If you set TOKSCALE_VERSION=latest, retry with the pinned one.`);
    console.error('Raw output head: ' + raw.slice(raw.indexOf('{')).slice(0, 240).replace(/\s+/g, ' '));
    process.exit(1);
  }
  const { contributions = [] } = graph;

  // Days not aligned with UTC+8 use hour-level activity to split precisely into UTC+8 dates.
  let hourlyEntries = null;
  let rebucketMode = 'identity'; // identity | hourly | spread
  if (contributions.some((d) => graphDayNeedsSplit(d, bucketTz, nowMs))) {
    rebucketMode = 'spread';
    try {
      const h = parseJsonOutput(tokscaleInvoke(cmd, pre, ['hourly', '--json', '--no-spinner', ...pass, ...localWindow]));
      if (Array.isArray(h?.entries)) {
        hourlyEntries = h.entries;
        rebucketMode = 'hourly';
      }
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] tokscale hourly unavailable, using day spread: ' + e.message);
    }
  }
  const tokscaleCells = normalizeTokscale(contributions, hourlyEntries, bucketTz, nowMs);

  const nf = new Intl.NumberFormat('en-US');
  const usd = (n) => '$' + n.toFixed(4);

  // ---------- Step 3: aggregate (UTC+8 date) x (client, model) with session-priority dedup ----------
  const rawCells = new Map(); // `${date}${SEP}${client}${SEP}${model}` -> cell
  const addRawCell = (r) => {
    if (r.date < rangeStart || r.date > rangeEnd || isEmptyCell(r)) return;
    const id = `${r.date}${SEP}${r.client}${SEP}${r.model}`;
    const cell = rawCells.get(id) || {
      date: r.date,
      client: r.client,
      model: r.model,
      input: 0,
      output: 0,
      cr: 0,
      cw: 0,
      total: 0,
      cost: 0,
      last_active_at: '',
    };
    cell.input += r.input || 0;
    cell.output += r.output || 0;
    cell.cr += r.cr || 0;
    cell.cw += r.cw || 0;
    cell.total += r.total || 0;
    cell.cost += r.cost || 0;
    if (r.last_active_at && (!cell.last_active_at || r.last_active_at > cell.last_active_at)) {
      cell.last_active_at = r.last_active_at;
    }
    rawCells.set(id, cell);
  };
  const passesFilter = (client) => !clientFilter || clientFilter.includes(String(client).toLowerCase());

  // Codex: split each UTC+8 codex cell into chatgpt-work / codex by session originator share.
  const chatgptWorkLabel = process.env.CHATGPT_WORK_LABEL || 'chatgpt-work';
  const shouldRelabelCodex = !process.env.NO_CHATGPT_WORK;
  let codexInfo = null;
  if (shouldRelabelCodex && tokscaleCells.some((c) => c.client.toLowerCase() === 'codex')) {
    try {
      const codexPass = pass.filter((a, idx) => {
        if (a === '-c' || a === '--client') return false;
        if (idx > 0 && (pass[idx - 1] === '-c' || pass[idx - 1] === '--client')) return false;
        return true;
      });
      const parsed = parseJsonOutput(
        tokscaleInvoke(cmd, pre, [
          '--group-by', 'session,model', '--json', '--no-spinner', '-c', 'codex', ...codexPass, ...localWindow,
        ]),
      );
      if (Array.isArray(parsed?.entries)) codexInfo = buildCodexWorkShare(parsed.entries);
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] Codex session breakdown failed: ' + e.message);
    }
  }

  for (const c of tokscaleCells) {
    if (c.client.toLowerCase() === 'codex' && codexInfo) {
      const r = Math.min(1, Math.max(0, codexInfo.share(c.date, c.model)));
      const [codexPart, workPart] = r <= 0 ? [c, null] : r >= 1 ? [null, c] : apportionCell(c, [1 - r, r]);
      if (codexPart && !isEmptyCell(codexPart)) {
        const ts = codexInfo.lastActive(c.date, false, c.model) || c.last_active_at || '';
        addRawCell({ ...codexPart, client: 'codex', last_active_at: ts });
      }
      if (workPart && !isEmptyCell(workPart)) {
        const ts = codexInfo.lastActive(c.date, true, c.model) || c.last_active_at || '';
        addRawCell({ ...workPart, client: chatgptWorkLabel, last_active_at: ts });
      }
      continue;
    }
    addRawCell(c);
  }

  // ---------- merge Trae (offline, SQLCipher) usage when key+db are present ----------
  let traeMerged = false;
  try {
    const traeRows = readTraeUsage([rangeStart, rangeEnd], parseClientFilter());
    for (const r of traeRows) {
      addRawCell(r);
      traeMerged = true;
    }
  } catch (e) {
    if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] Trae merge skipped: ' + e.message);
  }

  // ---------- merge Cindy ----------
  // Default CINDY_MODE='agent': attribute usage to the real underlying agents ('pi'/'claude'/'codex').
  // Directories already covered by tokscale scanner.extraScanPaths are skipped so tokscale stays authoritative;
  // uncovered pi-agent-home / codex-home dirs (e.g. on unconfigured devices) are still parsed under 'pi'/'codex'.
  // Optional CINDY_MODE='cindy': claim Cindy-owned sessions under 'cindy'; 'off': skip Cindy entirely.
  let cindyMerged = false;
  let cindySpreadUsed = false;
  const homeDir = getHomeOverride();
  const cindyLabel = process.env.CINDY_CLIENT_LABEL || 'cindy';
  const cindyModeRaw = (process.env.CINDY_MODE || 'agent').trim().toLowerCase();
  const cindyMode = cindyModeRaw === 'cindy' || cindyModeRaw === 'off' ? cindyModeRaw : 'agent';
  const noDedup = Boolean(process.env.TSDAILY_NO_DEDUP);

  const transferFromTokscale = (sourceClient, rows) => {
    for (const r of rows) {
      const srcKey = `${r.date}${SEP}${sourceClient}${SEP}${r.model}`;
      const existing = rawCells.get(srcKey);
      let cost = r.cost;
      if (existing && existing.total > 0) {
        cost = existing.cost * Math.min(1, r.total / existing.total);
        existing.input = Math.max(0, existing.input - r.input);
        existing.output = Math.max(0, existing.output - r.output);
        existing.cr = Math.max(0, existing.cr - r.cr);
        existing.cw = Math.max(0, existing.cw - r.cw);
        existing.total = Math.max(0, existing.total - r.total);
        existing.cost = Math.max(0, existing.cost - cost);
        if (existing.total <= 0 || isEmptyCell(existing)) rawCells.delete(srcKey);
      }
      addRawCell({ ...r, client: cindyLabel, cost });
      cindyMerged = true;
    }
  };

  if (cindyMode !== 'off') {
    try {
      const cindyDirs = resolveCindyDirs(homeDir);
      const cindyDbs = resolveCindySources(homeDir);
      const extraScanPaths = readTokscaleExtraScanPaths(homeDir);

      if (noDedup) {
        const fallbackRows = readCindyUsage([rangeStart, rangeEnd], null, SYSTEM_TZ, {
          dbPaths: cindyDbs,
          clientLabel: cindyLabel,
        });
        for (const r of fallbackRows) {
          addRawCell(r);
          cindyMerged = true;
          if (tzOffsetMin(nowMs, SYSTEM_TZ) !== tzOffsetMin(nowMs, TARGET_TZ)) cindySpreadUsed = true;
        }
      } else if (cindyDirs.length || cindyDbs.length) {
        const cindyMeta = readCindyMeta(cindyDbs);
        const skipLocalPairs = new Set();
        const skipAgentKinds = new Set();

        const tokscalePiCovered = [path.join(homeDir, '.pi', 'agent', 'sessions'), ...(extraScanPaths.pi || [])];
        const tokscaleCodexCovered = [path.join(homeDir, '.codex', 'sessions'), ...(extraScanPaths.codex || [])];

        if (cindyMode === 'agent') {
          // 1) pi-agent-home: skip dirs already scanned by tokscale extraScanPaths; otherwise emit under 'pi'
          const piRes = readCindyPiSessions(cindyDirs, [rangeStart, rangeEnd], 'pi', SYSTEM_TZ, tokscalePiCovered);
          for (const r of piRes.cells) addRawCell(r);
          skipAgentKinds.add('pi');

          // 2) codex-home: skip dirs already scanned by tokscale extraScanPaths; otherwise emit under 'codex'
          const codexRes = readCindyCodexSessions(cindyDirs, [rangeStart, rangeEnd], 'codex', SYSTEM_TZ, tokscaleCodexCovered);
          for (const r of codexRes.cells) addRawCell(r);
          skipAgentKinds.add('codex');

          // 3) claude-code: ~/.claude/projects is always scanned natively by tokscale under 'claude'
          skipAgentKinds.add('claude-code');

          // 4) Fallback only for non-(pi/codex/claude-code) agent_kind rows if Cindy ever introduces one
          const fallbackRows = readCindyUsage([rangeStart, rangeEnd], null, SYSTEM_TZ, {
            dbPaths: cindyDbs,
            clientLabel: cindyLabel,
            skipLocalPairs,
            skipAgentKinds,
          });
          for (const r of fallbackRows) {
            addRawCell(r);
            cindyMerged = true;
            if (tzOffsetMin(nowMs, SYSTEM_TZ) !== tzOffsetMin(nowMs, TARGET_TZ)) cindySpreadUsed = true;
          }
        } else {
          // CINDY_MODE='cindy': attribute Cindy-owned pi/codex/claude sessions to 'cindy'
          const piRes = readCindyPiSessions(cindyDirs, [rangeStart, rangeEnd], cindyLabel, SYSTEM_TZ);
          for (const k of piRes.coveredLocalPairs) skipLocalPairs.add(k);
          const piScannedByTokscale = piRes.piDirs.some((d) => isDirCoveredByTokscale(d, tokscalePiCovered));
          if (!piScannedByTokscale) {
            for (const r of piRes.cells) {
              addRawCell(r);
              cindyMerged = true;
            }
          } else {
            transferFromTokscale('pi', piRes.cells);
          }

          const codexRes = readCindyCodexSessions(cindyDirs, [rangeStart, rangeEnd], cindyLabel, SYSTEM_TZ);
          for (const k of codexRes.coveredLocalPairs) skipLocalPairs.add(k);
          const codexScannedByTokscale = codexRes.codexDirs.some((d) => isDirCoveredByTokscale(d, tokscaleCodexCovered));
          if (!codexScannedByTokscale) {
            for (const r of codexRes.cells) {
              addRawCell(r);
              cindyMerged = true;
            }
          } else {
            transferFromTokscale('codex', codexRes.cells);
          }

          const claudeRes = readCindyClaudeSessions(cindyMeta.claudeSessionIds, [rangeStart, rangeEnd], homeDir, SYSTEM_TZ);
          for (const k of claudeRes.coveredLocalPairs) skipLocalPairs.add(k);

          const cindyClaudeAgg = new Map();
          for (const r of claudeRes.cells) {
            const k = `${r.date}${SEP}${r.model}`;
            const cur = cindyClaudeAgg.get(k) || {
              date: r.date,
              client: cindyLabel,
              model: r.model,
              input: 0,
              output: 0,
              cr: 0,
              cw: 0,
              total: 0,
              cost: 0,
              last_active_at: '',
            };
            cur.input += r.input;
            cur.output += r.output;
            cur.cr += r.cr;
            cur.cw += r.cw;
            cur.total += r.total;
            if (r.last_active_at && (!cur.last_active_at || r.last_active_at > cur.last_active_at)) {
              cur.last_active_at = r.last_active_at;
            }
            cindyClaudeAgg.set(k, cur);
          }

          const claudeRowsForTransfer = [...cindyClaudeAgg.values()].map((r) => {
            const claudeKey = `${r.date}${SEP}claude${SEP}${r.model}`;
            const hasTok = rawCells.has(claudeKey);
            return hasTok
              ? r
              : { ...r, cost: estimateCindyFallbackCost(r.model, r.input, r.output, 0, r.cr, r.cw) };
          });
          transferFromTokscale('claude', claudeRowsForTransfer);

          const fallbackRows = readCindyUsage([rangeStart, rangeEnd], null, SYSTEM_TZ, {
            dbPaths: cindyDbs,
            clientLabel: cindyLabel,
            skipLocalPairs,
          });
          for (const r of fallbackRows) {
            addRawCell(r);
            cindyMerged = true;
            if (tzOffsetMin(nowMs, SYSTEM_TZ) !== tzOffsetMin(nowMs, TARGET_TZ)) cindySpreadUsed = true;
          }
        }
      }
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] Cindy merge skipped: ' + e.message);
    }
  }

  // ---------- deduplicate Magpie ACP downstream CLI usage (e.g. agy-cli -> antigravity-cli) ----------
  if (!noDedup) {
    try {
      const magpieResult = readMagpieAcpDeductions([rangeStart, rangeEnd], homeDir);
      applyMagpieAcpDeductions(rawCells, magpieResult);
    } catch (e) {
      if (process.env.TSDAILY_DEBUG) console.error('[tsdaily] Magpie ACP dedup skipped: ' + e.message);
    }
  }

  // ---------- apply client filter (-c) and build final per-day table ----------
  const table = new Map();
  let cindyInTable = false;
  let traeInTable = false;
  const traeClientLabel = process.env.TRAE_CLIENT_LABEL || 'trae-solo';
  for (const cell of rawCells.values()) {
    if (!passesFilter(cell.client) || isEmptyCell(cell)) continue;
    if (!table.has(cell.date)) table.set(cell.date, new Map());
    table.get(cell.date).set(cell.client + SEP + cell.model, cell);
    if (cell.client === cindyLabel) cindyInTable = true;
    if (traeMerged && cell.client === traeClientLabel) traeInTable = true;
  }

  // ---------- Step 4: Hub push (all settings configured directly at top of this script) ----------
  const defaultMachineName = () => {
    const plat = process.platform === 'win32' ? 'Win' : process.platform === 'darwin' ? 'Mac' : 'Linux';
    const rawHost = os.hostname() || 'host';
    if (rawHost.toLowerCase().startsWith(plat.toLowerCase())) return rawHost;
    return `${plat}-${rawHost}`;
  };
  const hubUrl = HUB_URL.trim().replace(/\/+$/, '');
  const machineName = MACHINE_NAME.trim() || defaultMachineName();
  const authToken = AUTH_TOKEN.trim();

  const localRecords = [];
  for (const [d, map] of table.entries()) {
    for (const c of map.values()) {
      localRecords.push({
        date: d,
        client: c.client,
        model: c.model,
        input: c.input,
        output: c.output,
        cr: c.cr,
        cw: c.cw,
        total: c.total,
        cost: c.cost,
        last_active_at: c.last_active_at || '',
      });
    }
  }

  let hubSynced = false;
  let hubOffline = false;
  let hubSkipReason = '';
  if (clientFilter) hubSkipReason = 'client filter (-c) active, upload skipped to keep Hub data complete';
  else if (noSync) hubSkipReason = '--no-sync';
  else if (!hubUrl) hubSkipReason = 'HUB_URL is empty';

  if (!hubSkipReason) {
    // Hub rewrites this machine's rows from replace_from..range.end so stale/moved rows disappear;
    // older days in the range stay upsert-only so purged local logs never erase Hub history.
    const windowStart = addDays(today, -(REPLACE_WINDOW_DAYS - 1));
    const replaceFrom = replaceAll ? rangeStart : rangeStart > windowStart ? rangeStart : windowStart;
    try {
      const headers = { 'Content-Type': 'application/json' };
      if (authToken) headers['X-Auth-Token'] = authToken;
      const pushTimeout = Math.max(10000, Math.min(60000, localRecords.length * 15));
      const rep = await fetch(`${hubUrl}/api/report`, {
        method: 'POST',
        headers,
        body: JSON.stringify({
          schema_version: 2,
          machine: machineName,
          os: process.platform,
          bucket_tz: TARGET_TZ,
          source_tz: bucketTz,
          system_tz: SYSTEM_TZ,
          synced_at: targetTimestamp(nowMs),
          range: { start: rangeStart, end: rangeEnd },
          replace_from: replaceFrom,
          records: localRecords,
        }),
        signal: AbortSignal.timeout(pushTimeout),
      });
      if (rep.ok) hubSynced = true;
      if (isSyncOnly) {
        if (rep.ok) {
          console.log(
            `[tsusage] Synced ${localRecords.length} record(s) ${rangeStart}..${rangeEnd} (${TARGET_TZ_LABEL}) from "${machineName}" to ${hubUrl}.`,
          );
          process.exit(0);
        } else {
          console.error(`[tsusage] Hub sync failed: HTTP ${rep.status} ${(await rep.text()).slice(0, 200)}`);
          process.exit(1);
        }
      }
    } catch (e) {
      hubOffline = true;
      if (isSyncOnly) {
        console.error(`[tsusage] Hub sync error: ${e.message}`);
        process.exit(1);
      }
      if (process.env.TSDAILY_DEBUG) console.error(`[tsdaily] Hub push skipped: ${e.message}`);
    }
  } else if (isSyncOnly) {
    console.log(`[tsusage] Not synced: ${hubSkipReason}.`);
    process.exit(0);
  }

  const srcOffset = tzOffsetMin(nowMs, bucketTz);
  const tzNote =
    `Timezone: local ${bucketTz} (${offsetLabel(srcOffset)}) -> ${TARGET_TZ} (${TARGET_TZ_LABEL})` +
    (rebucketMode === 'hourly'
      ? ' [re-bucketed by hourly activity]'
      : rebucketMode === 'spread'
        ? ' [spread by elapsed day time]'
        : '') +
    (cindySpreadUsed && cindyInTable
      ? ' [Cindy fallback spread by elapsed day time]'
      : '');
  const hubNote = () => {
    if (hubSynced) return `Hub: synced local usage (${machineName}) -> ${hubUrl}`;
    if (hubOffline) return `[Hub: offline] ${hubUrl} unreachable. Local data not synced.`;
    if (hubSkipReason && hubSkipReason !== '--no-sync') return `Hub: not synced (${hubSkipReason}).`;
    return '';
  };

  const dates = [...table.keys()].sort();

  if (fmt === 'csv') {
    console.log('date,client,model,input,output,cache_read,cache_write,total,cost,last_active_at');
    for (const date of dates)
      for (const c of table.get(date).values())
        console.log(
          [date, c.client, c.model, c.input, c.output, c.cr, c.cw, c.total, c.cost.toFixed(6), c.last_active_at || ''].join(','),
        );
    process.exit(0);
  }

  if (!dates.length) {
    const label = rangeStart === rangeEnd ? rangeStart : `${rangeStart} ~ ${rangeEnd}`;
    console.log(`tsusage: no usage found for ${label} (${TARGET_TZ_LABEL})`);
    console.log(tzNote);
    const hn = hubNote();
    if (hn) console.log(hn);
    process.exit(0);
  }

  if (fmt === 'md') {
    console.log(`| date (${TARGET_TZ_LABEL}) | app | model | input | output | cacheRead | cacheWrite | total | cost |`);
    console.log('| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |');
    let grandTokens = 0, grandCost = 0;
    for (const date of dates) {
      const cells = [...table.get(date).values()].sort((a, b) => b.cost - a.cost || b.total - a.total);
      const dt = cells.reduce((s, c) => s + c.total, 0);
      const dc = cells.reduce((s, c) => s + c.cost, 0);
      grandTokens += dt;
      grandCost += dc;
      for (const c of cells)
        console.log(
          `| ${date}${date === today ? ' *' : ''} | ${c.client} | ${c.model} | ${nf.format(c.input)} | ${nf.format(c.output)} | ${nf.format(c.cr)} | ${nf.format(c.cw)} | ${nf.format(c.total)} | ${usd(c.cost)} |`,
        );
      console.log(`| **${date} total** |  |  |  |  |  |  | **${nf.format(dt)}** | **${usd(dc)}** |`);
    }
    console.log(`\nTOTAL ${nf.format(grandTokens)} tokens | ${usd(grandCost)} | ${dates.length} day(s) | rows marked * are today (${TARGET_TZ_LABEL})`);
    console.log(tzNote);
    const hn = hubNote();
    if (hn) console.log(hn);
    if (traeInTable) console.log('Includes Trae (trae-solo) local SQLCipher data; cost is approximate (built-in price table).');
    if (cindyInTable) console.log('Includes Cindy local usage data.');
    process.exit(0);
  }

  // ---------- default: ccusage-style boxed ASCII table with borders ----------
  function renderBoxTable(headers, rows, alignments) {
    const colWidths = headers.map((h, i) => {
      let max = h.length;
      for (const r of rows) {
        if (typeof r === 'string') continue;
        const v = r[i] != null ? String(r[i]) : '';
        if (v.length > max) max = v.length;
      }
      return max;
    });

    const sep = (char = '-') => '+' + colWidths.map((w) => char.repeat(w + 2)).join('+') + '+';
    const formatRow = (r) =>
      '|' +
      r
        .map((v, i) => {
          const s = v != null ? String(v) : '';
          const w = colWidths[i];
          const align = alignments[i] || 'left';
          return align === 'right' ? ' ' + s.padStart(w) + ' ' : ' ' + s.padEnd(w) + ' ';
        })
        .join('|') +
      '|';

    const out = [];
    out.push(sep('-'));
    out.push(formatRow(headers));
    out.push(sep('='));

    for (const r of rows) {
      if (r === '---') out.push(sep('-'));
      else if (r === '===') out.push(sep('='));
      else out.push(formatRow(r));
    }
    out.push(sep('-'));
    return out.join('\n');
  }

  const headers = [`Date (${TARGET_TZ_LABEL})`, 'App', 'Model', 'Input', 'Output', 'CacheRead', 'CacheWrite', 'Total', 'Cost'];
  const alignments = ['left', 'left', 'left', 'right', 'right', 'right', 'right', 'right', 'right'];
  const tableRows = [];

  let grandTokens = 0, grandCost = 0, grandInput = 0, grandOutput = 0, grandCr = 0, grandCw = 0;

  for (let dIdx = 0; dIdx < dates.length; dIdx++) {
    const date = dates[dIdx];
    const cells = [...table.get(date).values()].sort((a, b) => b.cost - a.cost || b.total - a.total);
    const dt = cells.reduce((s, c) => s + c.total, 0);
    const dc = cells.reduce((s, c) => s + c.cost, 0);
    const di = cells.reduce((s, c) => s + c.input, 0);
    const do_ = cells.reduce((s, c) => s + c.output, 0);
    const dcr = cells.reduce((s, c) => s + c.cr, 0);
    const dcw = cells.reduce((s, c) => s + c.cw, 0);

    grandTokens += dt;
    grandCost += dc;
    grandInput += di;
    grandOutput += do_;
    grandCr += dcr;
    grandCw += dcw;

    for (const c of cells) {
      const dLabel = date === today ? `${date} *` : date;
      tableRows.push([
        dLabel,
        c.client,
        c.model,
        nf.format(c.input),
        nf.format(c.output),
        nf.format(c.cr),
        nf.format(c.cw),
        nf.format(c.total),
        usd(c.cost),
      ]);
    }

    // If viewing multiple days or multiple models in a day, add subtotal
    if (dates.length > 1 || cells.length > 1) {
      tableRows.push('---');
      tableRows.push([
        date,
        '[Subtotal]',
        `${cells.length} model(s)`,
        nf.format(di),
        nf.format(do_),
        nf.format(dcr),
        nf.format(dcw),
        nf.format(dt),
        usd(dc),
      ]);
    }

    if (dIdx < dates.length - 1) {
      tableRows.push('===');
    }
  }

  // Summary footer
  if (dates.length > 1 || tableRows.length > 3) {
    tableRows.push('===');
    tableRows.push([
      'TOTAL',
      `[${dates.length} day(s)]`,
      'Grand Total',
      nf.format(grandInput),
      nf.format(grandOutput),
      nf.format(grandCr),
      nf.format(grandCw),
      nf.format(grandTokens),
      usd(grandCost),
    ]);
  }

  console.log('');
  console.log(renderBoxTable(headers, tableRows, alignments));
  console.log('');
  console.log(`TOTAL: ${nf.format(grandTokens)} tokens | ${usd(grandCost)} | ${dates.length} day(s) | * = today (${TARGET_TZ_LABEL})`);
  console.log(tzNote);
  console.log('Note: cost is an estimated USD-equivalent from per-model pricing, not a vendor invoice.');
  const hn = hubNote();
  if (hn) console.log(hn);
  if (traeInTable)
    console.log('Includes Trae (trae-solo) local SQLCipher data; Trae cost is an approximate built-in estimate (set TRAE_NO_COST=1 to zero it).');
  if (cindyInTable)
    console.log('Includes Cindy local usage data.');
}

const invokedDirectly = (() => {
  try {
    return fileURLToPath(import.meta.url) === path.resolve(process.argv[1] || '');
  } catch {
    return false;
  }
})();

// Export pure functions for unit testing (no CLI side effects on import).
export {
  HUB_URL,
  MACHINE_NAME,
  AUTH_TOKEN,
  TARGET_TZ,
  SYSTEM_TZ,
  zonedParts,
  tzOffsetMin,
  isoDateIn,
  zonedToUtcMs,
  addDays,
  targetIso,
  targetTimestamp,
  spreadLocalDay,
  isZoneAlignedToTarget,
  apportionCell,
  splitCellByDates,
  normalizeTokscale,
  codexSessionTargetInfo,
  buildCodexWorkShare,
  decryptTraeToBuffer,
  readTraeUsage,
  resolveTraeSource,
  readCindyUsage,
  readCindyMeta,
  readTokscaleExtraScanPaths,
  isDirCoveredByTokscale,
  resolveCindyDirs,
  resolveCindySources,
  parseCindyPiJsonlLines,
  parseCindyCodexJsonlLines,
  parseClaudeSessionJsonlLines,
  parseMagpieUsageLines,
  applyMagpieAcpDeductions,
  cleanCindyModel,
  parseTraeRows,
  computeRange,
  parseClientFilter,
  estimateTraeCost,
  extractTraeModel,
  runReport,
};

if (invokedDirectly) await runReport();

#!/usr/bin/env node
// dd-usage: sends the token usage of a Claude Code session to Defect Drainer,
// for the item the session has claimed. Node 18+, no dependencies.
//
//   dd-usage.mjs hook               Run by Claude Code hooks (README.md): reads the
//                                   event on stdin, starts `send` in the background
//                                   and exits at once, so it never holds up a turn.
//   dd-usage.mjs send <transcript>  Reads the transcript and sends the replies not
//                                   sent before.
//
// It reads the session's own transcript and sends, per model reply: message id, time,
// model, effort, stage and token counts. Never prompts, code, file names or tool
// output. The claim's own token, which claim_defect returned to the session, is the
// credential, and it goes only to the usage_url that came with it.

import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const HARNESS = 'dd-usage@1';
const TURNS_PER_SEND = 200; // keeps a send under the server's 64 KB
const SEND_TIMEOUT_MS = 10_000;
const LOCK_STALE_MS = 120_000;
const STATE_MAX_AGE_MS = 30 * 24 * 3600 * 1000;

const STAGES = ['diagnose', 'fix', 'test', 'verify', 'review'];
const WORK_TOOL = /^mcp__.+__(claim_defect|report_progress|attach_evidence|submit_fix|request_verify|resolve_defect|release_defect|update_defect)$/;
const TOKEN = /^dct_[0-9a-f]{32}$/;
const ID = /^[A-Za-z0-9_-]{1,100}$/;
const MODEL = /^[A-Za-z0-9][A-Za-z0-9._:/@[\]-]{0,99}$/;

/** RegExp.test alone reads a missing value as the text "undefined". */
const matches = (pattern, value) => typeof value === 'string' && pattern.test(value);

/** A JSONL file's records. The last line may still be being written: skipped. */
export function readRecords(file) {
  const records = [];
  for (const line of fs.readFileSync(file, 'utf8').split('\n')) {
    try {
      const record = JSON.parse(line);
      if (record && typeof record === 'object') records.push(record);
    } catch {
      // Blank or cut short.
    }
  }
  return records;
}

const timeOf = (record) => Date.parse(record.timestamp);
const blocksOf = (record) => (Array.isArray(record.message?.content) ? record.message.content : []);

/** The JSON object a tool result holds, or {}. */
function resultOf(block) {
  const texts = typeof block.content === 'string' ? [block.content] : (Array.isArray(block.content) ? block.content : []).map((part) => part?.text);
  for (const text of texts) {
    try {
      const value = JSON.parse(text);
      if (value && typeof value === 'object') return value;
    } catch {
      // Not JSON.
    }
  }
  return {};
}

/** The successful Defect Drainer work calls of a session, by the time of their result. */
function workCalls(records) {
  const calls = new Map();
  const done = [];
  for (const record of records) {
    for (const block of blocksOf(record)) {
      if (block?.type === 'tool_use') {
        const tool = WORK_TOOL.exec(block.name)?.[1];
        if (tool && typeof block.input?.defect_id === 'string') calls.set(block.id, { tool, input: block.input });
      } else if (block?.type === 'tool_result' && calls.has(block.tool_use_id)) {
        const at = timeOf(record);
        if (block.is_error !== true && Number.isFinite(at)) done.push({ ...calls.get(block.tool_use_id), at, result: resultOf(block) });
        calls.delete(block.tool_use_id);
      }
    }
  }
  return done.sort((a, b) => a.at - b.at);
}

/** usage_url, when a claim token may be sent to it: https, or http on this machine. */
function safeURL(raw) {
  try {
    const url = new URL(raw);
    const local = url.hostname === '127.0.0.1' || url.hostname === 'localhost';
    return url.protocol === 'https:' || (local && url.protocol === 'http:') ? url.href : null;
  } catch {
    return null;
  }
}

/**
 * What the session worked on over time: spans { at, claim, stage }, each until the next. claim is null when it
 * worked on no item: before a claim, and after a release, resolve or won't fix until the next work call.
 */
function spansOf(calls) {
  const byClaimID = new Map();
  const held = new Map(); // defect id -> its latest claim in this session
  const spans = [];
  for (const { tool, input, at, result } of calls) {
    const defect = input.defect_id;
    if (tool === 'claim_defect') {
      const url = safeURL(result.usage_url);
      if (!url || !matches(TOKEN, result.claim_token) || typeof result.claim_id !== 'string') continue;
      const claim = byClaimID.get(result.claim_id) ?? { id: result.claim_id, stage: 'diagnose' };
      Object.assign(claim, { token: result.claim_token, url }); // a take-over brings a new token
      byClaimID.set(claim.id, claim);
      held.set(defect, claim);
    }
    const wontfix = tool === 'update_defect' && input.status === 'wontfix';
    if (tool === 'update_defect' && !wontfix) continue; // edits a report; no work on it
    const claim = held.get(defect);
    if (tool === 'release_defect' || tool === 'resolve_defect' || wontfix || (tool === 'submit_fix' && result.state === 'resolved')) {
      held.delete(defect);
      spans.push({ at, claim: null });
      continue;
    }
    if (!claim) continue;
    const stage = typeof input.stage === 'string' ? input.stage.trim().toLowerCase() : '';
    if (tool === 'report_progress' && STAGES.includes(stage)) claim.stage = stage;
    spans.push({ at, claim, stage: claim.stage });
  }
  return spans;
}

const count = (value) => (Number.isSafeInteger(value) && value >= 0 ? value : 0);

/**
 * One turn per model reply. A reply is written as several lines: its time is the first line's, its usage the
 * last one's, since an earlier line may have been written before the reply was complete.
 */
function turnsOf(records, sidechain) {
  const turns = new Map();
  for (const record of records) {
    const message = record.message;
    if (record.type !== 'assistant' || !message?.usage || !matches(ID, message.id) || !matches(MODEL, message.model)) continue;
    const at = timeOf(record);
    if (!Number.isFinite(at)) continue;
    const first = turns.get(message.id);
    const usage = message.usage;
    const split = usage.cache_creation && typeof usage.cache_creation === 'object';
    const effort = [record.perTurnEffort, record.effort].find((value) => typeof value === 'string' && /^[a-z]{1,20}$/.test(value));
    turns.set(message.id, {
      id: message.id,
      at: first?.at ?? new Date(at).toISOString(),
      model: message.model,
      ...(effort ? { effort } : {}),
      ...(sidechain || record.isSidechain === true ? { sidechain: true } : {}),
      in: count(usage.input_tokens),
      out: count(usage.output_tokens),
      // Without the split, cache writes have the API's default lifetime, 5 minutes.
      cache_w_5m: count(split ? usage.cache_creation.ephemeral_5m_input_tokens : usage.cache_creation_input_tokens),
      cache_w_1h: count(split ? usage.cache_creation.ephemeral_1h_input_tokens : 0),
      cache_r: count(usage.cache_read_input_tokens),
    });
  }
  return [...turns.values()];
}

/**
 * The turns of a session by claim: [{ claim, turns }]. A turn counts for the item, and at the stage, that was
 * current when the reply began. `sidechains` are the records of each subagent's transcript.
 */
export function usageByClaim(records, sidechains = []) {
  const spans = spansOf(workCalls(records));
  const byClaim = new Map();
  for (const turn of [...turnsOf(records, false), ...sidechains.flatMap((side) => turnsOf(side, true))]) {
    const at = Date.parse(turn.at);
    const span = spans.filter((entry) => entry.at <= at).at(-1);
    if (!span?.claim) continue;
    if (!byClaim.has(span.claim)) byClaim.set(span.claim, []);
    byClaim.get(span.claim).push({ ...turn, stage: span.stage });
  }
  return [...byClaim].map(([claim, turns]) => ({ claim, turns }));
}

/** The records of a session's subagents: <dir>/<session>/subagents/*.jsonl. */
function readSidechains(transcript) {
  const dir = path.join(path.dirname(transcript), path.basename(transcript, '.jsonl'), 'subagents');
  let names = [];
  try {
    names = fs.readdirSync(dir).filter((name) => name.endsWith('.jsonl'));
  } catch {
    // None ran.
  }
  return names.map((name) => readRecords(path.join(dir, name)));
}

/**
 * Posts turns under claim. Returns what became of them: 'sent', 'refused' (sending them again would be refused
 * again) or 'later' (the network, a limit or the server failed: the next hook sends them again).
 */
async function post(claim, turns) {
  let status = 0;
  try {
    const response = await fetch(claim.url, {
      method: 'POST',
      redirect: 'error',
      headers: { Authorization: `Bearer ${claim.token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ v: 1, source: 'transcript', harness: HARNESS, turns }),
      signal: AbortSignal.timeout(SEND_TIMEOUT_MS),
    });
    status = response.status;
    await response.arrayBuffer();
  } catch {
    // Reported as status 0.
  }
  if (status === 200) return { outcome: 'sent', status };
  return { outcome: [400, 401, 409, 410, 413].includes(status) ? 'refused' : 'later', status };
}

function readState(file) {
  try {
    const state = JSON.parse(fs.readFileSync(file, 'utf8'));
    return { done: Array.isArray(state.done) ? state.done : [] };
  } catch {
    return { done: [] };
  }
}

function writeState(file, state) {
  const tmp = `${file}.${process.pid}`;
  fs.writeFileSync(tmp, JSON.stringify(state), { mode: 0o600 });
  fs.renameSync(tmp, file);
}

/** Runs fn while holding file as a lock, waiting for another sender of this session to finish. */
async function withLock(file, fn) {
  const deadline = Date.now() + LOCK_STALE_MS;
  for (;;) {
    try {
      fs.closeSync(fs.openSync(file, 'wx', 0o600));
      break;
    } catch (error) {
      if (error.code !== 'EEXIST') throw error;
    }
    const age = Date.now() - (fs.statSync(file, { throwIfNoEntry: false })?.mtimeMs ?? Date.now());
    if (age > LOCK_STALE_MS) fs.rmSync(file, { force: true });
    else if (Date.now() > deadline) return;
    else await new Promise((resolve) => setTimeout(resolve, 200));
  }
  try {
    await fn();
  } finally {
    fs.rmSync(file, { force: true });
  }
}

/** Deletes what sessions of over a month ago left in dir. */
function prune(dir) {
  for (const name of fs.readdirSync(dir)) {
    const file = path.join(dir, name);
    if (Date.now() - fs.statSync(file).mtimeMs > STATE_MAX_AGE_MS) fs.rmSync(file, { force: true });
  }
}

/**
 * Sends a session's unsent turns. The state file remembers the ids that need no more sending, and the last
 * send's outcome for whoever looks into missing usage; it never holds a token.
 */
export async function send(transcript, dir = path.join(os.homedir(), '.claude', 'dd-usage')) {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const stateFile = path.join(dir, `${path.basename(transcript, '.jsonl')}.json`);
  await withLock(`${stateFile}.lock`, async () => {
    const claims = usageByClaim(readRecords(transcript), readSidechains(transcript));
    const done = new Set(readState(stateFile).done);
    for (const { claim, turns } of claims) {
      const unsent = turns.filter((turn) => !done.has(turn.id));
      for (let i = 0; i < unsent.length; i += TURNS_PER_SEND) {
        const batch = unsent.slice(i, i + TURNS_PER_SEND);
        const { outcome, status } = await post(claim, batch);
        if (outcome !== 'later') for (const turn of batch) done.add(turn.id);
        writeState(stateFile, { last: { at: new Date().toISOString(), claim: claim.id, outcome, status, turns: batch.length }, done: [...done] });
        if (outcome === 'later') break;
      }
    }
  });
  prune(dir);
}

/** Starts `send` for the hook event on stdin. NODE_USE_ENV_PROXY lets fetch use HTTPS_PROXY where it is set. */
function hook() {
  const event = JSON.parse(fs.readFileSync(0, 'utf8'));
  if (typeof event.transcript_path !== 'string' || !path.isAbsolute(event.transcript_path)) return;
  const child = spawn(process.execPath, [fileURLToPath(import.meta.url), 'send', event.transcript_path], {
    detached: true,
    stdio: 'ignore',
    env: { ...process.env, NODE_USE_ENV_PROXY: '1' },
  });
  child.on('error', () => {}); // A spawn that fails is reported here, not thrown.
  child.unref();
}

async function main([mode, transcript]) {
  if (mode === 'hook') {
    try {
      hook();
    } catch {
      // A hook must never fail the session it runs in.
    }
  } else if (mode === 'send' && transcript) {
    // Claude Code may still be writing the reply that just ended.
    await new Promise((resolve) => setTimeout(resolve, 1000));
    await send(transcript);
  } else {
    console.error('usage: dd-usage.mjs hook | send <transcript.jsonl>');
    process.exitCode = 2;
  }
}

if (process.argv[1] && fs.realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) await main(process.argv.slice(2));

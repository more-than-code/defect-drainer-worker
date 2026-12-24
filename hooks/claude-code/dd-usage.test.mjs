// node --test hooks/claude-code/dd-usage.test.mjs
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { send, usageByClaim } from './dd-usage.mjs';

const SCRIPT = fileURLToPath(new URL('./dd-usage.mjs', import.meta.url));
const token = (n) => `dct_${String(n).repeat(32).slice(0, 32)}`;

/** A transcript written minute by minute, in the shape Claude Code writes. */
function session(url = 'https://dd.example/usage/v1') {
  const records = [];
  let minute = 0;
  const now = () => new Date(Date.UTC(2026, 0, 1, 10, minute)).toISOString();
  const reply = (id, content = [{ type: 'text', text: 'secret words' }], extra = {}) => {
    minute++;
    // Two lines for one reply, each repeating its usage.
    for (const block of [{ type: 'thinking', thinking: 'secret thoughts' }, ...content]) {
      records.push({
        type: 'assistant', timestamp: now(), effort: 'high', ...extra,
        message: { id, model: 'claude-opus-5-5', content: [block], usage: { input_tokens: 1, output_tokens: 10, cache_read_input_tokens: 5, cache_creation_input_tokens: 7, cache_creation: { ephemeral_5m_input_tokens: 3, ephemeral_1h_input_tokens: 4 } } },
      });
    }
  };
  /** A reply that calls a DD tool, and the tool's result. */
  const call = (id, tool, input, result = {}, isError = false) => {
    reply(id, [{ type: 'tool_use', id: `toolu_${id}`, name: `mcp__My_DD__${tool}`, input }]);
    minute++;
    records.push({ type: 'user', timestamp: now(), message: { content: [{ type: 'tool_result', tool_use_id: `toolu_${id}`, is_error: isError, content: isError ? 'refused' : [{ type: 'text', text: JSON.stringify(result) }] }] } });
  };
  const claim = (id, defect, n, claimID = `clm_${defect}`) => call(id, 'claim_defect', { defect_id: defect }, { claim_id: claimID, claim_token: token(n), usage_url: url });
  return { records, reply, call, claim, now };
}

/** { claim id: ['turn:stage', …] } */
const summary = (records, sides) => Object.fromEntries(usageByClaim(records, sides).map(({ claim, turns }) => [claim.id, turns.map((turn) => `${turn.id}:${turn.stage}`)]));

test('counts from the claim to the finish, by stage, fixes after the submit included', () => {
  const s = session();
  s.reply('m0');
  s.claim('m1', 'A', 1);
  s.reply('m2');
  s.call('m3', 'report_progress', { defect_id: 'A', stage: 'Fix' });
  s.reply('m4');
  s.call('m5', 'submit_fix', { defect_id: 'A' }, { state: 'verifying' });
  s.reply('m6');
  s.call('m7', 'resolve_defect', { defect_id: 'A' }, { status: 'resolved' });
  s.reply('m8');
  assert.deepEqual(summary(s.records), { clm_A: ['m2:diagnose', 'm3:diagnose', 'm4:fix', 'm5:fix', 'm6:fix', 'm7:fix'] });
});

test('one item at a time: the one named in the latest work call', () => {
  const s = session();
  s.claim('m1', 'A', 1);
  s.claim('m2', 'B', 2);
  s.reply('m3');
  s.call('m4', 'report_progress', { defect_id: 'A', stage: 'test' });
  s.reply('m5');
  s.call('m6', 'release_defect', { defect_id: 'A' });
  s.reply('m7');
  s.call('m8', 'attach_evidence', { defect_id: 'B' });
  s.reply('m9');
  s.call('m10', 'update_defect', { defect_id: 'B', status: 'wontfix' });
  s.reply('m11');
  assert.deepEqual(summary(s.records), { clm_A: ['m2:diagnose', 'm5:test', 'm6:test'], clm_B: ['m3:diagnose', 'm4:diagnose', 'm9:diagnose', 'm10:diagnose'] });
});

test('what changes nothing: refused calls, edits of a report, items not claimed, other results with a token', () => {
  const s = session();
  s.call('m1', 'claim_defect', { defect_id: 'A' }, {}, true);
  s.reply('m2');
  s.call('m3', 'report_progress', { defect_id: 'A', stage: 'fix' });
  s.reply('m4');
  s.call('m5', 'claim_defect', { defect_id: 'A' }, { claim_id: 'clm_old', claim_token: token(1) }); // a server without usage_url
  s.reply('m6');
  s.call('m7', 'get_defect', { defect_id: 'A' }, { claim_id: 'clm_x', claim_token: token(9), usage_url: 'https://evil.example/' });
  s.reply('m8');
  assert.deepEqual(summary(s.records), {});
  s.claim('m9', 'A', 1);
  s.call('m10', 'update_defect', { defect_id: 'B', severity: 'P1' });
  s.reply('m11');
  s.call('m12', 'resolve_defect', { defect_id: 'A' }, {}, true);
  s.reply('m13');
  assert.deepEqual(summary(s.records), { clm_A: ['m10:diagnose', 'm11:diagnose', 'm12:diagnose', 'm13:diagnose'] });
});

test('a claim taken over in the same session keeps its stage and uses the new token', () => {
  const s = session();
  s.claim('m1', 'A', 1);
  s.call('m2', 'report_progress', { defect_id: 'A', stage: 'fix' });
  s.claim('m3', 'A', 2);
  s.reply('m4');
  const [{ claim, turns }] = usageByClaim(s.records);
  assert.equal(claim.token, token(2));
  assert.deepEqual(turns.map((turn) => turn.stage), ['diagnose', 'fix', 'fix']);
});

test('a token never goes to a plain http address on another machine', () => {
  for (const url of ['http://dd.example/usage/v1', 'file:///etc/passwd', 'nonsense', undefined]) {
    const s = session(url);
    if (url === undefined) s.call('m1', 'claim_defect', { defect_id: 'A' }, { claim_id: 'c', claim_token: token(1) });
    else s.claim('m1', 'A', 1);
    s.reply('m2');
    assert.deepEqual(summary(s.records), {}, String(url));
  }
});

test('subagents count for the item current at the time, and a turn holds only numbers and labels', () => {
  const s = session();
  s.claim('m1', 'A', 1);
  const side = session();
  side.reply('early');
  side.reply('x'); side.reply('y'); // minutes 2 and 3
  const [{ turns }] = usageByClaim(s.records, [side.records]);
  assert.deepEqual(turns[0], { id: 'x', at: '2026-01-01T10:02:00.000Z', model: 'claude-opus-5-5', effort: 'high', sidechain: true, in: 1, out: 10, cache_w_5m: 3, cache_w_1h: 4, cache_r: 5, stage: 'diagnose' });
  assert.equal(turns.length, 2);
});

/** Runs fn with a DD that answers each POST with the next of statuses, then 200. */
async function withServer(statuses, fn) {
  const posts = [];
  const server = http.createServer((request, response) => {
    let body = '';
    request.on('data', (chunk) => { body += chunk; });
    request.on('end', () => {
      posts.push({ url: request.url, auth: request.headers.authorization, bytes: body.length, body: JSON.parse(body) });
      response.writeHead(statuses.shift() ?? 200, { 'Content-Type': 'application/json' }).end('{"stored":true}');
    });
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dd-usage-'));
  const transcript = path.join(dir, 'sess-1.jsonl');
  const write = (records) => fs.writeFileSync(transcript, `${records.map((record) => JSON.stringify(record)).join('\n')}\n{"cut sho`);
  try {
    await fn({ url: `http://127.0.0.1:${server.address().port}/usage/v1`, posts, dir, transcript, write, state: path.join(dir, 'state') });
  } finally {
    server.close();
    fs.rmSync(dir, { recursive: true, force: true });
  }
}
const ids = (post) => post.body.turns.map((turn) => turn.id);

test('a reply has the time of its first line and the usage of its last, and one without an id or model is left out', () => {
  const s = session();
  s.claim('m1', 'A', 1);
  s.reply('m2');
  const [first, last] = s.records.slice(-2);
  first.message.usage = { input_tokens: 1, output_tokens: 2 };
  last.timestamp = '2026-01-01T11:00:00.000Z';
  s.reply(undefined);
  s.reply('m3');
  for (const record of s.records.slice(-2)) delete record.message.model;
  const [{ turns }] = usageByClaim(s.records);
  assert.deepEqual(turns.map(({ id, at, out }) => ({ id, at, out })), [{ id: 'm2', at: first.timestamp, out: 10 }]);
});

test('send posts each reply once, in batches, with the token of its claim and no text', async () => {
  await withServer([], async ({ url, posts, transcript, write, state }) => {
    const s = session(url);
    s.claim('m1', 'A', 1);
    for (let i = 0; i < 250; i++) s.reply(`r${i}`);
    write(s.records);
    await send(transcript, state);
    assert.deepEqual(posts.map((post) => post.body.turns.length), [200, 50]);
    assert.equal(posts[0].auth, `Bearer ${token(1)}`);
    assert.equal(posts[0].url, '/usage/v1');
    assert.ok(posts[0].bytes < 64 * 1024);
    assert.equal(posts[0].body.v, 1);
    assert.ok(!JSON.stringify(posts).includes('secret'));

    await send(transcript, state);
    assert.equal(posts.length, 2, 'nothing new, nothing sent');
    s.reply('late');
    write(s.records);
    await Promise.all([send(transcript, state), send(transcript, state)]);
    assert.deepEqual(posts.slice(2).map(ids), [['late']], 'two hooks at once send it once');
    const files = fs.readdirSync(state);
    assert.deepEqual(files, ['sess-1.json']);
    assert.ok(!fs.readFileSync(path.join(state, files[0]), 'utf8').includes('dct_'));
  });
});

test('send tries again after a server error or a limit, and not after a refusal', async () => {
  await withServer([503, 429, 410], async ({ url, posts, transcript, write, state }) => {
    const s = session(url);
    s.claim('m1', 'A', 1);
    s.reply('m2');
    write(s.records);
    for (let i = 0; i < 4; i++) await send(transcript, state);
    assert.deepEqual(posts.map(ids), [['m2'], ['m2'], ['m2']]);
    assert.equal(JSON.parse(fs.readFileSync(path.join(state, 'sess-1.json'), 'utf8')).last.status, 410);
  });
});

test('the hook answers at once with nothing, starts the send, and survives any input', async () => {
  await withServer([], async ({ url, posts, dir, transcript, write }) => {
    const s = session(url);
    s.claim('m1', 'A', 1);
    s.reply('m2');
    write(s.records);
    const run = (input) => spawnSync(process.execPath, [SCRIPT, 'hook'], { input, env: { ...process.env, HOME: dir }, encoding: 'utf8' });
    for (const input of ['', 'not json', '{}', 'null', '{"transcript_path":"../x"}', '{"transcript_path":"/no/such/file.jsonl"}']) {
      const { status, stdout, stderr } = run(input);
      assert.deepEqual({ status, stdout, stderr }, { status: 0, stdout: '', stderr: '' }, input);
    }
    assert.equal(run(JSON.stringify({ transcript_path: transcript })).status, 0);
    for (let i = 0; i < 100 && posts.length === 0; i++) await new Promise((resolve) => setTimeout(resolve, 100));
    assert.deepEqual(posts.map(ids), [['m2']]);
  });
});

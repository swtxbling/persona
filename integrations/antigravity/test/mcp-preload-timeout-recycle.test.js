import assert from 'node:assert/strict'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { describe, it } from 'node:test'
import { fileURLToPath } from 'node:url'
import { AgyAcpClient } from '../lib/acp.js'

const TIMEOUT = { timeout: 15_000 }
const PRELOAD_WARN =
  "W1205 02:10:30.355213 120 session_handlers.go:401] Failed to preload the session's MCP servers: context deadline exceeded\n"
const MCP_SERVERS = [{ name: 'persona', command: 'node', args: ['mcp.mjs'], env: [] }]
const PROXY = fileURLToPath(new URL('../mcp-proxy.mjs', import.meta.url))
const UPSTREAM = fileURLToPath(new URL('./fake-mcp-server.mjs', import.meta.url))

function isAlive(pid) {
  if (!Number.isSafeInteger(pid) || pid <= 0) return false
  try {
    process.kill(pid, 0)
    return true
  } catch (err) {
    return err?.code !== 'ESRCH'
  }
}

function proxiedMcp(dir, tools) {
  const catalog = join(dir, 'catalog.json')
  writeFileSync(catalog, JSON.stringify(tools))
  return [{ name: 'persona', command: process.execPath, args: [PROXY, process.execPath, UPSTREAM, catalog], env: [] }]
}

function makeFakeAgyScript(dir) {
  const scriptPath = join(dir, 'fake-agy-preload-recycle.mjs')
  writeFileSync(
    scriptPath,
    `#!/usr/bin/env node
import { spawn } from 'node:child_process'
import { appendFileSync, readFileSync } from 'node:fs'
import { createInterface } from 'node:readline'

const args = process.argv.slice(2)
const logIdx = args.indexOf('--log-file')
const logFile = logIdx >= 0 ? args[logIdx + 1] : ''
const cfgPath = process.env.FAKE_AGY_CFG
const callsPath = process.env.FAKE_AGY_CALLS
const pidsPath = process.env.FAKE_AGY_PIDS

if (pidsPath) appendFileSync(pidsPath, String(process.pid) + '\\n')

function cfg() {
  try { return JSON.parse(readFileSync(cfgPath, 'utf8')) } catch { return {} }
}
function spawnIndex() {
  if (!pidsPath) return 1
  try { return readFileSync(pidsPath, 'utf8').split('\\n').filter(Boolean).length } catch { return 1 }
}

const mySpawn = spawnIndex()
const initialCfg = cfg()
if (Array.isArray(initialCfg.ignoreTermSpawns) && initialCfg.ignoreTermSpawns.includes(mySpawn)) {
  process.on('SIGTERM', () => {})
  // Keep the event loop alive even after stdin closes until SIGKILL arrives.
  setInterval(() => {}, 60_000)
}

function record(entry) {
  if (callsPath) appendFileSync(callsPath, JSON.stringify({ pid: process.pid, spawn: mySpawn, ...entry }) + '\\n')
}
function send(msg) {
  process.stdout.write(JSON.stringify(msg) + '\\n')
}

const proxies = new Map()
async function preload(msg, sessionId, c) {
  const server = msg.params?.mcpServers?.find(({ name }) => name === 'persona')
  if (!c.preload || !server) return
  proxies.get(sessionId)?.stdin.end()
  const proxy = spawn(server.command, server.args, {
    env: { ...process.env, ...Object.fromEntries((server.env || []).map(({ name, value }) => [name, value])) },
    stdio: ['pipe', 'pipe', 'ignore'],
  })
  proxies.set(sessionId, proxy)
  const listed = new Promise((resolve) => {
    proxy.once('error', resolve)
    proxy.once('exit', resolve)
    proxy.stdin.on('error', resolve)
    createInterface({ input: proxy.stdout }).on('line', (line) => {
      const response = JSON.parse(line)
      if (response.id === 1) {
        proxy.stdin.write(JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' }) + '\\n')
        proxy.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 2, method: 'tools/list', params: {} }) + '\\n')
      }
      if (response.id === 2) resolve()
    })
  })
  proxy.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'initialize' }) + '\\n')
  await listed
}

createInterface({ input: process.stdin, crlfDelay: Infinity }).on('close', () => {
  for (const proxy of proxies.values()) proxy.stdin.end()
}).on('line', async (line) => {
  const trimmed = line.trim()
  if (!trimmed) return
  const msg = JSON.parse(trimmed)
  record({ method: msg.method, params: msg.params })
  const c = cfg()
  if (msg.method === 'initialize') {
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: 1, agentInfo: { version: '1.5.30' }, authMethods: [] } })
    return
  }
  const wedged = Array.isArray(c.wedgedSpawns) ? c.wedgedSpawns.includes(mySpawn) : Boolean(c.allWedged)
  if (msg.method === 'session/new') {
    const sessionId = c.sessionId || 'sess-new-1'
    if (wedged && logFile) appendFileSync(logFile, ${JSON.stringify(PRELOAD_WARN)})
    else await preload(msg, sessionId, c)
    send({ jsonrpc: '2.0', id: msg.id, result: { sessionId, models: { availableModels: [{ id: 'm-spawn-' + mySpawn }] } } })
    return
  }
  if (msg.method === 'session/resume') {
    if (wedged && logFile) appendFileSync(logFile, ${JSON.stringify(PRELOAD_WARN)})
    else await preload(msg, msg.params.sessionId, c)
    send({ jsonrpc: '2.0', id: msg.id, result: { models: { availableModels: [{ id: 'm-spawn-' + mySpawn }] } } })
    return
  }
  if (msg.id !== undefined) send({ jsonrpc: '2.0', id: msg.id, result: { ok: true, spawn: mySpawn } })
})
`,
    { mode: 0o755 },
  )
  return scriptPath
}

function makeHarness(t, cfg, clientOpts = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'agy-preload-recycle-test-'))
  const scriptPath = makeFakeAgyScript(dir)
  const cfgPath = join(dir, 'cfg.json')
  const callsPath = join(dir, 'calls.jsonl')
  const pidsPath = join(dir, 'pids.txt')
  writeFileSync(cfgPath, JSON.stringify(cfg))
  writeFileSync(callsPath, '')
  writeFileSync(pidsPath, '')
  const logs = []
  const client = new AgyAcpClient({
    bin: process.execPath,
    args: [scriptPath, 'acp'],
    env: { FAKE_AGY_CFG: cfgPath, FAKE_AGY_CALLS: callsPath, FAKE_AGY_PIDS: pidsPath },
    log: (m) => logs.push(m),
    ...clientOpts,
  })
  const calls = () =>
    readFileSync(callsPath, 'utf8')
      .split('\n')
      .filter(Boolean)
      .map((l) => JSON.parse(l))
  const pids = () =>
    readFileSync(pidsPath, 'utf8')
      .split('\n')
      .filter(Boolean)
      .map(Number)
  t.after(async () => {
    const spawned = pids()
    await client.stop()
    for (const pid of spawned) {
      try { process.kill(pid, 'SIGKILL') } catch {}
    }
    rmSync(dir, { recursive: true, force: true })
  })
  return { dir, client, logs, calls, pids, setCfg: (next) => writeFileSync(cfgPath, JSON.stringify(next)) }
}

const preloadLogs = (logs) => logs.filter((line) => line.startsWith('{"event":"agy_mcp_preload"')).map(JSON.parse)

describe('MCP preload timeout child recycle and fencing', () => {
  it('recycles a wedged child on initial session/resume preload_timeout and recovers on a clean process', TIMEOUT, async (t) => {
    const { dir, client, logs, calls, pids } = makeHarness(
      t,
      { wedgedSpawns: [1], preload: true },
      { verifyPersonaMcp: true, mcpPreloadRetryLimit: 2 },
    )
    const servers = proxiedMcp(dir, [{ name: 'agents_list', inputSchema: { type: 'object' } }])

    await client.ensureStarted()
    const wedgedProc = client.proc
    const wedgedPid = wedgedProc.pid

    const res = await client.ensureSessionLoaded('s-recycle-recover', dir, servers)
    assert.equal(pids().length, 2, 'should spawn one clean replacement process')
    const [firstPid, secondPid] = pids()
    assert.equal(firstPid, wedgedPid)
    assert.notEqual(secondPid, wedgedPid)
    assert.equal(client.proc?.pid, secondPid)
    assert.equal(isAlive(wedgedPid), false, 'wedged child must be terminated')
    assert.equal(client.dying.size, 0)
    assert.equal(client.nativeLogs.has(wedgedProc), false, 'wedged child launch directory must be cleaned up')
    assert.equal(client.isSessionLoaded('s-recycle-recover'), true)
    assert.equal(client.mcpPromptIssue('s-recycle-recover'), undefined)
    assert.equal(res?.models?.availableModels?.[0]?.id, 'm-spawn-2')
    assert.ok(logs.some((line) => line.includes('reason=preload_timeout')), 'exit log must attribute preload_timeout')
    assert.deepEqual(preloadLogs(logs).map(({ method, outcome, reason }) => [method, outcome, reason]), [
      ['session/resume', 'retrying', 'preload_timeout'],
      ['session/resume', 'recovered', undefined],
    ])

    const promptRes = await client.prompt('s-recycle-recover', [{ type: 'text', text: 'hello' }])
    assert.equal(promptRes?.spawn, 2)
    assert.deepEqual(
      calls().filter((c) => c.method.startsWith('session/')).map((c) => [c.spawn, c.method]),
      [[1, 'session/resume'], [2, 'session/resume'], [2, 'session/prompt']],
    )
  })

  it('recycles a wedged child on session/new preload_timeout and recovers session/resume on a fresh process', TIMEOUT, async (t) => {
    const { dir, client, pids, calls } = makeHarness(
      t,
      { wedgedSpawns: [1], preload: true, sessionId: 's-new-recycle' },
      { verifyPersonaMcp: true, mcpPreloadRetryLimit: 2 },
    )
    const servers = proxiedMcp(dir, [{ name: 'agents_list', inputSchema: { type: 'object' } }])

    const created = await client.newSession({ cwd: dir, mcpServers: servers })
    assert.equal(created.sessionId, 's-new-recycle')
    const [firstPid, secondPid] = pids()
    assert.equal(pids().length, 2)
    assert.notEqual(secondPid, firstPid)
    assert.equal(isAlive(firstPid), false, 'wedged child from session/new must be terminated')
    assert.equal(client.proc?.pid, secondPid)
    assert.equal(client.isSessionLoaded('s-new-recycle'), true)
    assert.equal(client.availableModels?.[0]?.id, 'm-spawn-2')

    const promptRes = await client.prompt('s-new-recycle', [{ type: 'text', text: 'after recovery' }])
    assert.equal(promptRes?.spawn, 2)
    assert.deepEqual(
      calls().filter((c) => c.method.startsWith('session/')).map((c) => [c.spawn, c.method]),
      [[1, 'session/new'], [2, 'session/resume'], [2, 'session/prompt']],
    )
  })

  it('escalates to SIGKILL when a wedged child ignores SIGTERM and recovers without leaving an orphan', TIMEOUT, async (t) => {
    const { dir, client, pids, logs } = makeHarness(
      t,
      { wedgedSpawns: [1], ignoreTermSpawns: [1] },
      { killGraceMs: 120, mcpPreloadRetryLimit: 1 },
    )

    await client.ensureSessionLoaded('s-sigkill-recover', dir, MCP_SERVERS)
    const [firstPid, secondPid] = pids()
    assert.equal(pids().length, 2)
    assert.notEqual(secondPid, firstPid)
    assert.equal(isAlive(firstPid), false, 'SIGTERM-ignoring wedged child must be force-killed')
    assert.equal(client.proc?.pid, secondPid)
    assert.equal(client.dying.size, 0)
    assert.ok(logs.some((line) => line.includes('killing it') && line.includes('preload_timeout')))
  })

  it('recycles every wedged child when retries exhaust and lets the next call start a clean process', TIMEOUT, async (t) => {
    const { dir, client, logs, pids, setCfg } = makeHarness(
      t,
      { allWedged: true },
      { mcpPreloadRetryLimit: 2 },
    )

    await assert.rejects(
      client.ensureSessionLoaded('s-exhaust-recycle', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    const failedPids = pids()
    assert.equal(failedPids.length, 3, 'initial wedged child + 2 retries each on fresh children')
    for (const pid of failedPids) {
      assert.equal(isAlive(pid), false, `exhausted wedged child ${pid} must not remain alive`)
    }
    assert.equal(client.proc, null, 'active proc slot must be cleared after exhaustion')
    assert.equal(client.ready, false)
    assert.equal(client.dying.size, 0)
    assert.equal(client.nativeLogs.size, 0)
    assert.equal(client.isSessionLoaded('s-exhaust-recycle'), false)
    assert.equal(preloadLogs(logs).at(-1)?.reason, 'preload_timeout')

    // Subsequent call after backend recovers spawns a clean fourth process and succeeds.
    setCfg({ allWedged: false })
    await client.ensureSessionLoaded('s-exhaust-recycle', dir, MCP_SERVERS)
    const allPids = pids()
    assert.equal(allPids.length, 4)
    assert.equal(client.proc?.pid, allPids[3])
    assert.equal(isAlive(allPids[3]), true)
    const promptRes = await client.prompt('s-exhaust-recycle', [{ type: 'text', text: 'recovered' }])
    assert.equal(promptRes?.spawn, 4)
  })

  it('recycles the wedged child even when mcpPreloadRetryLimit is 0 so the next call starts fresh', TIMEOUT, async (t) => {
    const { dir, client, pids, setCfg } = makeHarness(
      t,
      { allWedged: true },
      { mcpPreloadRetryLimit: 0 },
    )

    await assert.rejects(
      client.ensureSessionLoaded('s-zero-retry', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    const [firstPid] = pids()
    assert.equal(pids().length, 1)
    assert.equal(isAlive(firstPid), false, 'wedged child must still be killed with retry limit 0')
    assert.equal(client.proc, null)
    assert.equal(client.dying.size, 0)

    setCfg({ allWedged: false })
    await client.ensureSessionLoaded('s-zero-retry', dir, MCP_SERVERS)
    assert.equal(pids().length, 2)
    assert.equal(client.proc?.pid, pids()[1])
    assert.equal(client.isSessionLoaded('s-zero-retry'), true)
  })

  it('recycles an attested inbox worker on preload_timeout without spawning an unattested replacement', TIMEOUT, async (t) => {
    const { dir, client, pids, logs } = makeHarness(
      t,
      { allWedged: true },
      { inbox: true, mcpPreloadRetryLimit: 2 },
    )
    await client.ensureStarted()
    const firstProc = client.proc
    const firstPid = firstProc.pid
    client.attestedProc = firstProc
    client.attestedPid = firstPid

    await assert.rejects(
      client.ensureSessionLoaded('s-inbox-timeout', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    assert.equal(pids().length, 1, 'must not spawn an unattested replacement for an inbox worker')
    assert.equal(isAlive(firstPid), false, 'wedged inbox child must be terminated')
    assert.equal(client.proc, null)
    assert.equal(client.attestedProc, null)
    assert.equal(client.attestedPid, 0)
    assert.deepEqual(preloadLogs(logs).map(({ outcome, reason }) => [outcome, reason]), [
      ['failed', 'preload_timeout'],
    ])
  })

  it('does not kill a replacement child when proc changes before preload_timeout recovery recycles', TIMEOUT, async (t) => {
    const { dir, client, logs, pids } = makeHarness(
      t,
      { wedgedSpawns: [1] },
      { mcpPreloadRetryLimit: 2 },
    )

    await client.ensureStarted()
    const proc1 = client.proc
    const proc1Pid = proc1.pid
    let proc2 = null

    const origRecover = client._recoverMcpPreload.bind(client)
    client._recoverMcpPreload = async (args) => {
      // Simulate another path replacing proc1 with a healthy proc2 right before recovery runs.
      await client.recycle('external replacement')
      await client.ensureStarted()
      proc2 = client.proc
      client.loadedSessions.set('s-other-on-proc2', { loadedAt: Date.now(), mcpKey: '[]', extraDirsKey: '[]' })
      return origRecover(args)
    }

    await assert.rejects(
      client.ensureSessionLoaded('s-race-before-recycle', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    assert.ok(proc2 && proc2.pid !== proc1Pid)
    assert.equal(isAlive(proc1Pid), false)
    assert.equal(client.proc, proc2, 'must preserve the externally replaced child')
    assert.equal(isAlive(proc2.pid), true, 'replacement child must never be killed')
    assert.equal(client.isSessionLoaded('s-other-on-proc2'), true, 'sessions on replacement child must stay intact')
    assert.equal(pids().length, 2)
    assert.equal(preloadLogs(logs).at(-1)?.reason, 'session_changed')
    assert.deepEqual(await client.listSessions(), [])
  })

  it('does not kill a replacement child on post-loop exhaustion when mcpPreloadRetryLimit is 0', TIMEOUT, async (t) => {
    const { dir, client, pids } = makeHarness(
      t,
      { wedgedSpawns: [1] },
      { mcpPreloadRetryLimit: 0 },
    )

    await client.ensureStarted()
    const proc1Pid = client.proc.pid
    let proc2 = null

    const origRecover = client._recoverMcpPreload.bind(client)
    client._recoverMcpPreload = async (args) => {
      await client.recycle('external replacement before post-loop recycle')
      await client.ensureStarted()
      proc2 = client.proc
      return origRecover(args)
    }

    await assert.rejects(
      client.ensureSessionLoaded('s-race-zero-retry', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    assert.ok(proc2 && proc2.pid !== proc1Pid)
    assert.equal(client.proc, proc2, 'post-loop expectedProc guard must not touch replacement child')
    assert.equal(isAlive(proc2.pid), true)
    assert.equal(pids().length, 2)
  })

  it('does not kill a replacement child swapped in during the retry call after recycle', TIMEOUT, async (t) => {
    const { dir, client, logs, pids } = makeHarness(
      t,
      { wedgedSpawns: [1] },
      { mcpPreloadRetryLimit: 2 },
    )

    let proc2 = null
    let proc3 = null
    const origCall = client.call.bind(client)
    client.call = async (method, params, timeoutMs, opts) => {
      if (method === 'session/resume' && opts?.expectedProc && !proc3) {
        proc2 = opts.expectedProc
        // Simulate another path replacing proc2 with a live proc3 right as the retry call begins.
        await client.recycle('external replacement of proc2')
        await client.ensureStarted()
        proc3 = client.proc
      }
      return origCall(method, params, timeoutMs, opts)
    }

    await assert.rejects(
      client.ensureSessionLoaded('s-race-mid-retry', dir, MCP_SERVERS),
      { code: 'agy_mcp_unavailable' },
    )
    assert.ok(proc2 && proc3 && proc3 !== proc2, 'external replacement proc3 must have replaced proc2')
    assert.equal(isAlive(proc2.pid), false)
    assert.equal(client.proc, proc3, 'expectedProc fence must preserve proc3')
    assert.equal(isAlive(proc3.pid), true, 'proc3 must stay alive')
    assert.equal(pids().length, 3, 'must not spawn a fourth process after proc2 was replaced')
    assert.equal(preloadLogs(logs).at(-1)?.reason, 'session_changed')
    assert.deepEqual(await client.listSessions(), [])
  })

  it('recycles a shared wedged child once when concurrent session loads both hit preload_timeout', TIMEOUT, async (t) => {
    const { dir, client, pids } = makeHarness(
      t,
      { wedgedSpawns: [1] },
      { mcpPreloadRetryLimit: 2 },
    )
    await client.ensureStarted()
    const proc1 = client.proc
    const proc1Pid = proc1.pid

    // Hold both initial session/resume calls until both have entered _recoverMcpPreload on proc1.
    const bothEntered = Promise.withResolvers()
    const releaseBoth = Promise.withResolvers()
    let entered = 0
    const origRecover = client._recoverMcpPreload.bind(client)
    client._recoverMcpPreload = async (args) => {
      entered++
      if (entered === 2) bothEntered.resolve()
      await releaseBoth.promise
      return origRecover(args)
    }

    const p1 = client.ensureSessionLoaded('s-concurrent-a', dir, MCP_SERVERS)
    const p2 = client.ensureSessionLoaded('s-concurrent-b', dir, MCP_SERVERS)
    await bothEntered.promise
    releaseBoth.resolve()

    const [r1, r2] = await Promise.allSettled([p1, p2])
    const fulfilled = [r1, r2].filter((r) => r.status === 'fulfilled')
    const rejected = [r1, r2].filter((r) => r.status === 'rejected')
    assert.equal(fulfilled.length, 1, 'exactly one concurrent loader should recover on the replacement process')
    assert.equal(rejected.length, 1, 'the sibling loader must fail retryably without killing the replacement')
    assert.equal(rejected[0].reason?.code, 'agy_mcp_unavailable')

    assert.equal(pids().length, 2, 'proc1 must be recycled once into a single clean proc2')
    assert.equal(isAlive(proc1Pid), false)
    const proc2 = client.proc
    assert.ok(proc2 && proc2.pid === pids()[1])
    assert.equal(isAlive(proc2.pid), true)

    // The sibling session can now load cleanly on proc2 without another process recycle.
    const loser = r1.status === 'rejected' ? 's-concurrent-a' : 's-concurrent-b'
    await client.ensureSessionLoaded(loser, dir, MCP_SERVERS)
    assert.equal(client.proc, proc2)
    assert.equal(client.isSessionLoaded('s-concurrent-a'), true)
    assert.equal(client.isSessionLoaded('s-concurrent-b'), true)
    assert.equal(pids().length, 2)
  })
})

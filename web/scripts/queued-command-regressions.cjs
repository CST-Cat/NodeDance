const assert = require('node:assert/strict')
const crypto = require('node:crypto')
const fs = require('node:fs')
const os = require('node:os')
const path = require('node:path')
const { execFile } = require('node:child_process')
const { once } = require('node:events')
const { performance } = require('node:perf_hooks')
const { promisify } = require('node:util')
const { setTimeout: delay } = require('node:timers/promises')
const { request } = require('playwright')
const rootAgent = require('./agent-fixture.cjs')
const protocolAgent = require('./protocol-agent.cjs')
const { binary, startCore, runCore, signIn, eventually, sqlite } = require('./core-fixture.cjs')

async function verify() {
  const files = fs.mkdtempSync(path.join(os.tmpdir(), 'nodedance-queue-effect-'))
  let core, session, viewer, anonymous, agent, channel
  const data = { cases: [] }
  const store = (name, details) => data.cases.push({ name, ...details })
  const marker = name => path.join(files, name)
  const lines = name => fs.existsSync(marker(name)) ? fs.readFileSync(marker(name), 'utf8').trim().split('\n') : []
  const script = name => `printf '%s\\n' run >> '${marker(name)}'`
  const caseSpec = (name, ttlSeconds = 120) => ({ script: script(name), timeoutSeconds: 15, confirm: true, allowOffline: true, ttlSeconds })
  const change = (node, id) => ({ nodeId: node, jobId: id })
  const status = async (name, options, expected) => {
    const response = await session.call(name, options)
    assert.equal(response.status(), expected, await response.text())
    return response
  }
  const readJob = async response => (await response.json()).job
  const enqueue = async (node, payload, key = crypto.randomUUID(), expected = 202, headers = {}) => {
    const response = await status('commands.submit', { parameters: { nodeId: node }, data: payload, headers: { ...headers, 'Idempotency-Key': key } }, expected)
    if (expected === 202) return readJob(response)
  }
  const read = async (node, id) => readJob(await status('commands.get', { parameters: change(node, id) }, 200))
  const reaches = async (node, id, expected, ack = false) => eventually(async () => {
    const state = await read(node, id)
    if (state.status !== expected || (ack && !state.resultAcknowledgedAt)) return null
    return state
  }, `queue did not reach ${expected}${ack ? ' with an acknowledged result' : ''}`, 300, 100)

  try {
    core = await startCore()
    const credentials = core.credentials()
    session = await signIn(core.base, credentials)
    const rebootCore = async () => {
      const exited = once(core.process, 'exit')
      core.process.kill('SIGKILL')
      await exited
      core = await startCore({ port: core.port, directory: core.directory })
    }
    const enrollmentStart = performance.now()
    agent = await rootAgent({ session, displayName: 'Isolated queued command Agent', files })
    const node = agent.nodeId
    const original = caseSpec('offline')
    const key = crypto.randomUUID()
    await status('commands.submit', {
      parameters: { nodeId: node }, data: { script: original.script, timeoutSeconds: 15, confirm: true },
      headers: { 'Idempotency-Key': crypto.randomUUID() },
    }, 503)
    await enqueue(node, { ...original, allowOffline: false }, undefined, 503)
    await enqueue(node, { ...original, ttlSeconds: 0 }, undefined, 400)
    const [created, replay] = await Promise.all([enqueue(node, original, key), enqueue(node, original, key)])
    assert.equal(created.status, 'queued')
    assert.equal(replay.id, created.id)
    const onlineReplay = await enqueue(node, { script: original.script, timeoutSeconds: 15, confirm: true }, key)
    assert.equal(onlineReplay.id, created.id)
    assert.equal(onlineReplay.status, 'queued')
    await enqueue(node, caseSpec('different'), key, 409)
    await enqueue(node, { ...original, ttlSeconds: 121 }, key, 409)
    const [encrypted] = sqlite(core.database, 'SELECT CAST(command_blob AS BLOB),status,attempts FROM queued_host_commands WHERE job_id=?', [created.id])
    assert.equal(encrypted[1], 'queued')
    assert.equal(encrypted[2], 0)
    assert.ok(encrypted[0].length > 0 && !encrypted[0].includes(Buffer.from(original.script).toString('hex')))
    assert.deepEqual(lines('offline'), [])
    const expire = await enqueue(node, caseSpec('expired', 1))
    const cancel = await enqueue(node, caseSpec('cancelled'))
    const cancelResult = await readJob(await status('commands.cancel', { parameters: change(node, cancel.id) }, 200))
    assert.equal(cancelResult.status, 'cancelled')
    await reaches(node, expire.id, 'expired')
    await rebootCore()
    assert.equal((await read(node, created.id)).status, 'queued')
    const recoveryStarted = performance.now()
    await agent.start()
    const offline = await reaches(node, created.id, 'succeeded', true)
    assert.deepEqual(lines('offline'), ['run'])
    assert.deepEqual(lines('cancelled'), [])
    assert.deepEqual(lines('expired'), [])
    assert.deepEqual(lines('different'), [])
    assert.equal(offline.attempts, 1)
    assert.equal(offline.exitCode, 0)
    assert.ok((await read(node, created.id)).resultAcknowledgedAt)
    assert.equal((await readJob(await status('commands.cancel', { parameters: change(node, created.id) }, 200))).status, 'succeeded')
    store('offline_core_crash', { offline_without_consent_http: 503, offline_with_consent_http: 202, duplicate_returned_same_id: true, intent_conflict_http: 409, exits: lines('offline').length, recovered_ack_ms: performance.now() - recoveryStarted, fixture_elapsed_ms: performance.now() - enrollmentStart, expired_runs: 0, cancelled_runs: 0 })

    const release = marker('release-core-command')
    const current = await enqueue(node, { ...caseSpec('core-active'), script: `${script('core-active')}\nwhile ! test -f '${release}'; do sleep 0.1; done\n${script('core-finished')}` })
    await eventually(() => lines('core-active').length === 1, 'command did not start before crash')
    const recoveryAfterDispatch = performance.now()
    await rebootCore()
    const startsAfter = await enqueue(node, { ...caseSpec('after-reconciliation'), script: `test -f '${marker('core-finished')}' && ${script('after-reconciliation')}` })
    await reaches(node, current.id, 'running')
    const held = await read(node, startsAfter.id)
    assert.equal(held.status, 'queued')
    assert.equal(held.attempts ?? 0, 0)
    assert.deepEqual(lines('after-reconciliation'), [])
    fs.writeFileSync(release, '')
    await reaches(node, current.id, 'succeeded', true)
    const acknowledged = performance.now()
    await reaches(node, startsAfter.id, 'succeeded', true)
    assert.deepEqual(lines('core-active'), ['run'])
    assert.deepEqual(lines('core-finished'), ['run'])
    assert.deepEqual(lines('after-reconciliation'), ['run'])
    store('core_crash_after_side_effect', { starts: 1, finishes: 1, successor_held_while_running: true, successor_runs: 1, recovered_ack_ms: acknowledged - recoveryAfterDispatch })

    const interruption = await enqueue(node, { ...caseSpec('agent-active'), script: `${script('agent-active')}\nsleep 600\n${script('unexpected-replay')}`, timeoutSeconds: 120 })
    await eventually(() => lines('agent-active').length === 1, 'command did not start before Agent crash')
    const agentRecovery = performance.now()
    await agent.kill()
    await agent.start()
    const unknown = await reaches(node, interruption.id, 'unknown', true)
    assert.equal(unknown.agentStatus, 'interrupted')
    assert.equal(unknown.attempts, 1)
    assert.deepEqual(lines('agent-active'), ['run'])
    assert.deepEqual(lines('unexpected-replay'), [])
    store('agent_crash_during_execution', { starts: 1, repeats: 0, state: unknown.status, agent_state: unknown.agentStatus, recovered_ack_ms: performance.now() - agentRecovery })

    const channelCaps = ['agent.heartbeat.v1', 'agent.host.v1', 'agent.command-queue.v1']
    const reporting = await protocolAgent({ session, displayName: 'Command result notification fixture', capabilities: channelCaps })
    try {
      await reporting.open()
      await reporting.heartbeat()
      const accepted = enqueue(reporting.nodeId, { script: script('notice'), timeoutSeconds: 15, confirm: true })
      accepted.catch(() => {})
      const frame = await reporting.receiveType('host_request')
      const startedAt = new Date().toISOString()
      const job = { id: frame.payload.jobId, status: 'succeeded', startedAt, finishedAt: startedAt,
        requestHash: frame.payload.requestHash, output: 'notified-result', exitCode: 0 }
      const publish = (requestId, status, result) => reporting.post({ type: 'host_response', requestId, payload: { status, job: result } })
      assert.equal((await publish(job.id, 200, { ...job, requestHash: '0'.repeat(64), output: 'bad-notice' })).status(), 204)
      assert.equal((await publish(job.id, 200, job)).status(), 204)
      assert.equal((await publish(frame.requestId, 202, { id: job.id, status: 'running', startedAt, requestHash: job.requestHash })).status(), 204)
      const receipt = await accepted
      assert.equal(receipt.id, job.id)
      assert.equal(receipt.status, 'succeeded')
      assert.equal(receipt.output, job.output)
      assert.equal((await read(reporting.nodeId, job.id)).output, job.output)
      const inspection = read(reporting.nodeId, job.id)
      inspection.catch(() => {})
      const query = await reporting.receiveType('host_request')
      assert.equal(query.payload.action, 'commands.get')
      assert.equal((await publish(query.requestId, 200, job)).status(), 204)
      assert.equal((await inspection).output, job.output)
      const pending = enqueue(reporting.nodeId, { script: script('longer-command'), timeoutSeconds: 15, confirm: true },
        undefined, 202, { Prefer: session.operation('commands.submit').completion.receiptPreference })
      pending.catch(() => {})
      const next = await reporting.receiveType('host_request')
      assert.equal(next.payload.action, 'commands.queue-submit')
      assert.equal((await publish(next.requestId, 202, {
        id: next.payload.jobId, status: 'running', startedAt, requestHash: next.payload.requestHash,
      })).status(), 204)
      assert.equal((await pending).status, 'running')

      const slowerReceipt = enqueue(reporting.nodeId, { script: script('delayed-receipt'), timeoutSeconds: 15, confirm: true },
        undefined, 202, { Prefer: session.operation('commands.submit').completion.receiptPreference })
      slowerReceipt.catch(() => {})
      const delayed = await reporting.receiveType('host_request')
      const delayedJob = { ...job, id: delayed.payload.jobId, requestHash: delayed.payload.requestHash, output: 'result-after-delayed-receipt' }
      await delay(60)
      assert.equal((await publish(delayed.requestId, 202, { id: delayedJob.id, status: 'running', startedAt, requestHash: delayedJob.requestHash })).status(), 204)
      assert.equal((await publish(delayedJob.id, 200, delayedJob)).status(), 204)
      assert.equal((await slowerReceipt).output, delayedJob.output)

      const connection = ['--dev', '--server', core.base, '--state-dir', marker('queue-cli')]
      const login = runCore(['auth', 'login', ...connection, '--body', '-'], {
        input: JSON.stringify({ username: credentials.username, password: credentials.password }),
      })
      assert.equal(login.status, 0, login.stderr)
      const cli = promisify(execFile)(binary, ['call', 'commands.submit', ...connection, '--wait', '--timeout', '5s',
        '--idempotency-key', crypto.randomUUID(), '--params', JSON.stringify({ nodeId: reporting.nodeId }),
        '--body', JSON.stringify({ script: script('cli-notice'), timeoutSeconds: 15, confirm: true })], { timeout: 10000 })
      cli.catch(() => {})
      const command = await reporting.receiveType('host_request')
      assert.equal(command.payload.action, 'commands.queue-submit')
      const completed = { ...job, id: command.payload.jobId, requestHash: command.payload.requestHash, output: 'single-cli-result' }
      assert.equal((await publish(completed.id, 200, completed)).status(), 204)
      assert.equal((await publish(command.requestId, 202, { id: completed.id, status: 'running', startedAt, requestHash: completed.requestHash })).status(), 204)
      const cliResult = JSON.parse((await cli).stdout)
      assert.equal(cliResult.operation, 'commands.submit')
      assert.equal(cliResult.data.job.output, completed.output)
      store('live_result_notification', { matching_digest_required: true, consumed_once: true, in_receipt: true, pending_when_result_unavailable: true, waits_after_delayed_receipt: true, cli_without_followup: true })
    } finally {
      await reporting.close()
    }

    channel = await protocolAgent({ session, displayName: 'Acknowledgement loss fixture', capabilities: channelCaps })
    await channel.open()
    await channel.heartbeat()
    const pending = await enqueue(channel.nodeId, caseSpec('lost-reply'))
    const first = await channel.receiveType('host_request')
    assert.equal(first.payload.action, 'commands.queue-submit')
    const digest = first.payload.requestHash
    const startedAt = new Date().toISOString()
    const finished = { id: pending.id, status: 'succeeded', startedAt, finishedAt: startedAt, exitCode: 0, output: 'fixture', truncated: false, requestHash: digest }
    await channel.close()
    const oldGeneration = channel.generation
    const saved = channel
    channel = null
    const api = await request.newContext()
    try {
      const headers = { Authorization: 'Bearer ' + saved.credential }
      const opened = await api.post(core.base + '/api/v1/agents/channel', { headers, data: { version: 1, type: 'hello', payload: { agentId: saved.agentId, nodeId: saved.nodeId, agentVersion: 'dev', capabilities: channelCaps, permissions: { os: 'linux', architecture: 'arm64', effectiveUid: 0, effectiveGid: 0, supplementaryGroups: [0] } } } })
      assert.equal(opened.status(), 201, await opened.text())
      const endpoint = core.base + '/api/v1/agents/channel/' + (await opened.json()).channelId
      let ack = '0', sequence = 0
      const readFrame = async () => {
        const response = await api.get(endpoint, { headers: { ...headers, 'X-Channel-Ack': ack } })
        assert.equal(response.status(), 200, await response.text())
        ack = response.headers()['x-channel-sequence']
        return response.json()
      }
      const hello = await readFrame(), generation = hello.payload.generation
      assert.ok(generation > oldGeneration)
      const respond = async (type, payload, requestID, heartbeatSequence) => {
        const response = await api.post(endpoint, { headers: { ...headers, 'X-Channel-Sequence': String(++sequence), 'X-Channel-Ack': ack }, data: { version: 1, type, generation, sequence: heartbeatSequence ?? 0, requestId: requestID, payload } })
        assert.equal(response.status(), 204, await response.text())
      }
      await respond('heartbeat', { capabilities: channelCaps }, undefined, 1)
      assert.equal((await readFrame()).type, 'heartbeat_ack')
      const reconcile = await readFrame()
      assert.equal(reconcile.payload.action, 'commands.get')
      assert.equal(reconcile.payload.jobId, pending.id)
      await respond('host_response', { status: 200, job: finished }, reconcile.requestId)
      const confirmation = await readFrame()
      assert.equal(confirmation.payload.action, 'commands.queue-ack')
      assert.equal((await read(saved.nodeId, pending.id)).status, 'succeeded')
      await respond('host_response', { status: 200 }, confirmation.requestId)
      const completed = await reaches(saved.nodeId, pending.id, 'succeeded', true)
      assert.equal(completed.attempts, 1)
      store('lost_submit_response', { initial_generation: oldGeneration, recovered_generation: generation, mutation_attempts: completed.attempts, output_received: true, result_acknowledged: true })
      await api.delete(endpoint, { headers })
    } finally {
      await api.dispose()
    }

    const busy = await protocolAgent({ session, displayName: 'Busy Agent command queue fixture', capabilities: channelCaps })
    try {
      await busy.open()
      await busy.heartbeat()
      const queued = await enqueue(busy.nodeId, caseSpec('busy-queue'))
      for (let index = 0; index < 5; index++) {
        const frame = await busy.receiveType('host_request')
        assert.equal(frame.payload.action, 'commands.queue-submit')
        const accepted = await busy.post({ type: 'host_response', requestId: frame.requestId, payload: { status: 429, error: 'Agent command queue is full' } })
        assert.equal(accepted.status(), 204)
        await eventually(async () => {
          const item = await read(busy.nodeId, queued.id)
          return item.status === 'queued' && !item.attempts
        }, 'An Agent refusing work because its queue is full must preserve the delivery attempts')
      }
      const frame = await busy.receiveType('host_request')
      assert.equal(frame.payload.action, 'commands.queue-submit')
      const end = new Date().toISOString()
      const finished = await busy.post({ type: 'host_response', requestId: queued.id, payload: { status: 200, job: {
        id: queued.id, requestHash: frame.payload.requestHash, status: 'succeeded', startedAt: end, finishedAt: end, exitCode: 0,
      } } })
      assert.equal(finished.status(), 204)
      assert.equal((await reaches(busy.nodeId, queued.id, 'succeeded')).attempts, 1)
      const receipt = await busy.post({ type: 'host_response', requestId: frame.requestId, payload: { status: 202, job: {
        id: queued.id, requestHash: frame.payload.requestHash, status: 'running', startedAt: end,
      } } })
      assert.equal(receipt.status(), 204)
      const confirmation = await busy.receiveType('host_request')
      assert.equal(confirmation.payload.action, 'commands.queue-ack')
      const acknowledged = await busy.post({ type: 'host_response', requestId: confirmation.requestId, payload: { status: 200 } })
      assert.equal(acknowledged.status(), 204)
      await reaches(busy.nodeId, queued.id, 'succeeded', true)
      store('agent_queue_backpressure', { busy_replies: 5, accepted_deliveries: 1, notified_before_receipt: true, acknowledged: true })
    } finally {
      await busy.close()
    }

    const account = { username: 'queue-viewer', displayName: 'Queue viewer', password: 'Queue-viewer-Password-1821', role: 'viewer' }
    await status('accounts.create', { data: account }, 201)
    viewer = await signIn(core.base, account)
    anonymous = await request.newContext()
    const parameters = change(node, created.id)
    for (const operation of ['commands.submit', 'commands.list', 'commands.get', 'commands.cancel']) {
      const operationMethod = session.operation(operation).method
      const url = session.url(operation, parameters)
      assert.equal((await anonymous.fetch(url, { method: operationMethod })).status(), 401)
      const denied = await viewer.call(operation, { parameters, data: operationMethod === 'POST' ? original : undefined, headers: { 'Idempotency-Key': crypto.randomUUID() } })
      assert.equal(denied.status(), 403, await denied.text())
    }
    assert.equal((await status('commands.list', { parameters: { nodeId: node } }, 200)).status(), 200)
    store('queue_authorization', { anonymous: 401, viewer: 403, administrator: 200 })

    const history = await protocolAgent({ session, displayName: 'Durable history capacity fixture', capabilities: channelCaps })
    try {
      const [[retained]] = sqlite(core.database, 'SELECT COUNT(*) FROM queued_host_commands')
      const time = Date.now() * 1e6
      sqlite(core.database, `WITH RECURSIVE fill(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM fill WHERE n<?)
        INSERT INTO queued_host_commands(node_id,job_id,agent_id,actor_id,key_hash,agent_key,request_hash,ttl_seconds,status,created_at,expires_at,updated_at,due_at)
        SELECT ?,'fixture-'||n,?,1,'fixture-'||n,'','',120,'cancelled',?,?,?,0 FROM fill`,
      [5000 - retained, history.nodeId, history.agentId, time, time, time])
      const sameIntent = caseSpec('queue-after-cleanup')
      const retryKey = crypto.randomUUID()
      await enqueue(history.nodeId, sameIntent, retryKey, 429)
      sqlite(core.database, "UPDATE queued_host_commands SET updated_at=? WHERE node_id=? AND job_id='fixture-1'", [time - 8 * 24 * 3600 * 1e9, history.nodeId])
      const admitted = await enqueue(history.nodeId, sameIntent, retryKey)
      const repeated = await enqueue(history.nodeId, sameIntent, retryKey)
      assert.equal(repeated.id, admitted.id)
      assert.deepEqual(sqlite(core.database, "SELECT job_id FROM queued_host_commands WHERE node_id=? AND job_id IN ('fixture-1','fixture-2')", [history.nodeId]), [['fixture-2']])
      assert.deepEqual(sqlite(core.database, 'SELECT COUNT(*) FROM queued_host_commands'), [[5000]])
      store('queue_history_admission_cleanup', { full_rejected_http: 429, aged_reclaimed: 1, fresh_history_preserved: true, resumed_http: 202, replay_same_job: true })
    } finally {
      sqlite(core.database, 'DELETE FROM queued_host_commands WHERE node_id=?', [history.nodeId])
      await history.close().catch(() => {})
    }

    const queuePeers = []
    try {
      for (let index = 0; index < 5; index++) {
        queuePeers.push(await protocolAgent({ session, displayName: `Durable scheduling fixture ${index}`, capabilities: channelCaps }))
      }
      const hot = queuePeers.slice(0, 4)
      const cold = queuePeers[4]
      for (const [index, peer] of hot.entries()) {
        for (let offset = 0; offset < 128; offset++) {
          await enqueue(peer.nodeId, caseSpec(`scheduler-hot-${index}-${offset}`))
        }
        await enqueue(peer.nodeId, caseSpec(`scheduler-overflow-${index}`), undefined, 429)
      }
      const coldJob = await enqueue(cold.nodeId, caseSpec('scheduler-cold'))
      const withPeers = `node_id IN (${queuePeers.map(() => '?').join(',')})`
      const readyAt = Date.now() + 2000
      sqlite(core.database, `UPDATE queued_host_commands SET due_at=? WHERE ${withPeers}`, [readyAt * 1e6, ...queuePeers.map(peer => peer.nodeId)])
      await Promise.all(queuePeers.map(async peer => {
        await peer.open()
        await peer.heartbeat()
      }))
      assert.ok(Date.now() < readyAt, 'scheduling fixture did not bring all peers online before the shared due time')
      const submissions = await Promise.all(queuePeers.map(async peer => {
        const frame = await peer.receiveType('host_request')
        assert.equal(frame.payload.action, 'commands.queue-submit')
        const [claimed] = sqlite(core.database, 'SELECT job_id,dispatch_until FROM queued_host_commands WHERE node_id=? AND status=?', [peer.nodeId, 'dispatching'])
        assert.ok(claimed)
        const [jobId, dispatchUntil] = claimed
        const end = new Date().toISOString()
        const sent = await peer.post({ type: 'host_response', requestId: frame.requestId, payload: {
          status: 200, job: { id: jobId,
            requestHash: frame.payload.requestHash, status: 'succeeded', startedAt: end, finishedAt: end, exitCode: 0, output: 'fixture', truncated: false },
        } })
        assert.equal(sent.status(), 204, await sent.text())
        return { dispatchUntil, jobId }
      }))
      const dispatchSpread = (submissions[4].dispatchUntil - Math.min(...submissions.slice(0, 4).map(x => x.dispatchUntil))) / 1e6
      assert.equal(submissions[4].jobId, coldJob.id)
      assert.ok(dispatchSpread < 200, `cold node missed the same scheduler turn: ${dispatchSpread} ms`)
      store('queue_candidate_fairness', { hot_nodes: 4, jobs_per_hot_node: 128, cold_nodes: 1, cold_dispatch_delay_from_first_hot_ms: dispatchSpread })
    } finally {
      await Promise.all(queuePeers.map(peer => peer.close().catch(() => {})))
    }
    if (process.env.NODEDANCE_QUEUE_EVIDENCE) fs.writeFileSync(process.env.NODEDANCE_QUEUE_EVIDENCE, JSON.stringify(data, null, 2) + '\n')
    console.log('queued-command-regressions passed.')
  } finally {
    if (channel) await channel.close().catch(() => {})
    if (agent) await agent.remove().catch(() => {})
    if (anonymous) await anonymous.dispose()
    if (viewer) await viewer.close()
    if (session) await session.close()
    if (core) {
      await core.stop()
      fs.rmSync(core.directory, { recursive: true, force: true })
    }
    fs.rmSync(files, { recursive: true, force: true })
  }
}

module.exports = verify
if (require.main === module) verify().catch(error => { console.error(error); process.exitCode = 1 })

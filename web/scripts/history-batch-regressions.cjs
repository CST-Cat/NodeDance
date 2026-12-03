const assert = require('node:assert/strict')
const fs = require('node:fs')
const { startCore, signIn, eventually, sleep, sqlite, holdSQLiteWriter } = require('./core-fixture.cjs')
const protocolAgent = require('./protocol-agent.cjs')

async function historyWriteLock(core, session, agent, values) {
  const jobId = 'fixture-history-lock'
  const response = session.call('commands.get', { parameters: { nodeId: agent.nodeId, jobId } })
  const request = await agent.receiveType('host_request')
  assert.equal(request.payload.action, 'commands.get')
  assert.equal(request.payload.jobId, jobId)
  const sessionID = (await (await session.call('sessions.list')).json()).sessions.find(item => item.current).id
  sqlite(core.database, 'UPDATE browser_sessions SET last_seen_at=? WHERE id=?', [String(BigInt(Date.now())*1000000n), sessionID])
  const unlock = await holdSQLiteWriter(core.database)
  const deadline = 800
  let resultWhileLocked, responseStarted, lockReleased
  try {
    const queryNow = Date.now()
    const history = session.call('nodes.history', { parameters: { nodeId: agent.nodeId }, query: { resolution: 'minute',
      from: new Date(queryNow - 180000).toISOString(), to: new Date(queryNow + 59000).toISOString() } })
    agent.sequence++
    const metric = await agent.metrics({ cpuPercent: 73 })
    assert.equal(metric.status(), 204, await metric.text())
    const stamp = new Date().toISOString()
    responseStarted = performance.now()
    const posted = await agent.post({ type: 'host_response', sequence: 0, requestId: request.requestId, payload: { status: 200,
      job: { id: jobId, status: 'succeeded', startedAt: stamp, finishedAt: stamp, exitCode: 0, output: 'history-lock\n', truncated: false } } })
    assert.equal(posted.status(), 204, await posted.text())
    resultWhileLocked = await Promise.race([Promise.all([response, history]).then(([reply, historyReply]) => ({ reply, historyReply, ms: performance.now() - responseStarted })),
      sleep(Math.max(0, deadline - (performance.now() - responseStarted))).then(() => null)])
  } finally {
    lockReleased = performance.now()
    await unlock()
  }
  const result = await response
  const body = await result.json()
  assert.ok(resultWhileLocked, 'Command results and committed history are available while SQLite writers wait')
  assert.ok(resultWhileLocked.ms <= deadline)
  assert.equal(resultWhileLocked.historyReply.status(), 200, await resultWhileLocked.historyReply.text())
  const series = (await resultWhileLocked.historyReply.json()).series.find(item => item.key === 'cpu.usage_percent')
  assert.deepEqual(series.points.map(({ value, samples }) => [value, samples]), [[50, 1]])
  assert.equal(result.status(), 200)
  assert.equal(body.job.status, 'succeeded')
  assert.equal(body.job.output, 'history-lock\n')
  const persisted = await eventually(() => values().find(row => row[0] === agent.nodeId && row[1] === 2), 'History did not drain after the writer lock was released')
  assert.deepEqual(persisted.slice(1), [2, 123, 50, 73])
  const observed = { deadline_ms: deadline, returned_while_locked: !!resultWhileLocked, response_ms: resultWhileLocked?.ms ?? null,
    observed_before_unlock_ms: lockReleased - responseStarted, history_sample_persisted_once: true }
  if (process.env.NODEDANCE_HISTORY_LOCK_EVIDENCE) fs.writeFileSync(process.env.NODEDANCE_HISTORY_LOCK_EVIDENCE, JSON.stringify(observed, null, 2) + '\n')
  return observed
}

async function saturatedHistoryQueue(core, session, agent, values) {
  const offered = 300
  const first = Date.now() - 1000
  const priorCount = values().find(row => row[0] === agent.nodeId)[1]
  const unlock = await holdSQLiteWriter(core.database)
  let shutdown
  try {
    for (let index = 0; index < offered; index++) {
      agent.sequence++
      const report = await agent.metrics({ cpuPercent: index % 100, at: new Date(first + index).toISOString() })
      assert.equal(report.status(), 204, await report.text())
      if (index < 2) await sleep(25)
    }
    const latest = await eventually(async () => {
      const snapshot = await session.call('nodes.metrics', { parameters: { nodeId: agent.nodeId } })
      if (!snapshot.ok()) return false
      const data = await snapshot.json()
      return data.sequence === agent.sequence && data.metrics.cpu.usagePercent.value === 99
    }, 'A full history queue suppressed live metrics', 20, 25)
    assert.equal(latest, true)
    assert.equal(values().find(row => row[0] === agent.nodeId)[1], priorCount, 'History wrote through an exclusive writer fixture')
    shutdown = core.stop()
    await sleep(30)
  } finally {
    await unlock()
  }
  await shutdown
  assert.equal(core.process.exitCode, 0)
  const dropped = [...core.logs.matchAll(/metric history queue full: (\d+) snapshots were not queued/g)]
    .reduce((total, match) => total + Number(match[1]), 0)
  assert.ok(dropped >= offered - 288 && dropped <= offered - 256, `Unexpected queue overflow count: ${dropped}`)
  const stored = values().find(row => row[0] === agent.nodeId)[1] - priorCount
  assert.equal(stored + dropped, offered, 'Graceful shutdown did not drain the admitted samples')
  return { offered, stored, dropped, newest_snapshot_visible: true, graceful_drain_verified: true }
}

async function verify() {
  const core = await startCore()
  let session
  const agents = []
  try {
    session = await signIn(core.base, core.credentials())
    for (let index = 0; index < 5; index++) {
      agents.push(await protocolAgent({ session, displayName: `History batch fixture ${index}`,
        capabilities: ['agent.heartbeat.v1', 'agent.os-permissions.v1', 'agent.metrics.v2', 'agent.host.v1'] }))
    }
    await Promise.all(agents.map(agent => agent.open()))
    const sampled = Date.now() - 60
    const send = async (value, offset) => {
      const at = new Date(sampled + offset).toISOString()
      const mutate = snapshot => { snapshot.network.summary.value.receivedBytesPerSecond = value * 100 }
      await Promise.all(agents.map(agent => agent.report({ cpuPercent: value, at, mutate })))
    }
    await send(10, 0)
    await send(10, 0)
    await send(40, 15)
    await send(40, 30)
    const values = () => sqlite(core.database, `SELECT node_id,SUM(sample_count),SUM(sample_sum),MIN(minimum),MAX(maximum) FROM metrics_minute WHERE metric_key='cpu.usage_percent' GROUP BY node_id ORDER BY node_id`)
    const rows = await eventually(() => {
      const result = values()
      return result.length === 5 && result.every(row => row[1] >= 3) && result
    }, 'Concurrent history writes were not persisted')
    for (const row of rows) assert.deepEqual(row.slice(1), [3, 90, 10, 40])
    const fine = sqlite(core.database, `SELECT node_id,SUM(sample_count),SUM(sample_sum),MIN(minimum),MAX(maximum) FROM metrics_fine WHERE metric_key='network.received_bytes_per_second' GROUP BY node_id ORDER BY node_id`)
    assert.deepEqual(fine, rows.map(([node]) => [node, 3, 9000, 1000, 4000]))
    sqlite(core.database, 'UPDATE metrics_minute SET bucket_at=bucket_at-33*86400')
    const retain = await session.call('monitoring.configure', { data: { retentionDays: 90 } })
    assert.equal(retain.status(), 204, await retain.text())
    const rolled = sqlite(core.database, `SELECT node_id,SUM(sample_count),SUM(sample_sum),MIN(minimum),MAX(maximum) FROM metrics_hour WHERE metric_key='cpu.usage_percent' GROUP BY node_id ORDER BY node_id`)
    assert.deepEqual(rolled, rows)
    assert.deepEqual(values(), [])
    const again = await session.call('monitoring.configure', { data: { retentionDays: 90 } })
    assert.equal(again.status(), 204, await again.text())
    assert.deepEqual(sqlite(core.database, `SELECT SUM(sample_count) FROM metrics_hour WHERE metric_key='cpu.usage_percent'`), [[15]])
    const prune = await session.call('monitoring.configure', { data: { retentionDays: 7 } })
    assert.equal(prune.status(), 204, await prune.text())
    assert.deepEqual(sqlite(core.database, `SELECT COUNT(*) FROM metrics_hour`), [[0]])
    const blocked = agents[0].nodeId
    sqlite(core.database, `CREATE TRIGGER reject_history_sample BEFORE INSERT ON metrics_minute WHEN NEW.node_id='${blocked}' BEGIN SELECT RAISE(ABORT,'storage fixture'); END`)
    await send(50, 45)
    await eventually(() => core.logs.includes('metric history write failed'), 'The injected history storage failure was not recorded')
    await eventually(() => {
      const result = values()
      return result.length === 4 && result.every(row => row[0] !== blocked && row[1] === 1 && row[2] === 50)
    }, 'Healthy nodes did not persist history alongside a failed snapshot')
    await Promise.all(agents.map(agent => agent.heartbeat()))
    sqlite(core.database, 'DROP TRIGGER reject_history_sample')
    await send(50, 45)
    const recovered = await eventually(() => {
      const result = values()
      return result.length === 5 && result
    }, 'A later report did not recover after the history transaction failed')
    for (const row of recovered) assert.deepEqual(row.slice(1), [1, 50, 50, 50])
    const locked = await historyWriteLock(core, session, agents[0], values)
    const saturation = await saturatedHistoryQueue(core, session, agents[0], values)
    const evidence = { nodes: agents.length, offered_per_node: 4, expected_per_node: 3, expected_minimum: 10, expected_maximum: 40, expected_mean: 30, rolled_samples: 15, cleanup_repeated_count: 15, after_short_retention: 0, healthy_nodes_during_write_failure: 4, heartbeats_during_write_failure: 5, same_timestamp_report_recovered: true, history_lock: locked, history_queue_saturation: saturation }
    if (process.env.NODEDANCE_HISTORY_EVIDENCE) fs.writeFileSync(process.env.NODEDANCE_HISTORY_EVIDENCE, JSON.stringify(evidence, null, 2) + '\n')
    console.log('history-batch-regressions passed.')
  } finally {
    await Promise.allSettled(agents.map(agent => agent.close()))
    if (session) await session.close()
    await core.stop()
    fs.rmSync(core.directory, { recursive: true, force: true })
  }
}

module.exports = verify
if (require.main === module) verify().catch(error => { console.error(error); process.exitCode = 1 })

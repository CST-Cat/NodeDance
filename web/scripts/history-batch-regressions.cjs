const assert = require('node:assert/strict')
const fs = require('node:fs')
const { startCore, signIn, eventually, sqlite } = require('./core-fixture.cjs')
const protocolAgent = require('./protocol-agent.cjs')

async function verify() {
  const core = await startCore()
  let session
  const agents = []
  try {
    session = await signIn(core.base, core.credentials())
    for (let index = 0; index < 5; index++) {
      agents.push(await protocolAgent({ session, displayName: `History batch fixture ${index}` }))
    }
    await Promise.all(agents.map(agent => agent.open()))
    const sampled = Date.now() - 60
    const send = async (value, offset) => {
      const at = new Date(sampled + offset).toISOString()
      await Promise.all(agents.map(agent => agent.report({ cpuPercent: value, at })))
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
    const evidence = { nodes: agents.length, offered_per_node: 4, expected_per_node: 3, expected_minimum: 10, expected_maximum: 40, expected_mean: 30, rolled_samples: 15, cleanup_repeated_count: 15, after_short_retention: 0, healthy_nodes_during_write_failure: 4, heartbeats_during_write_failure: 5, same_timestamp_report_recovered: true }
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

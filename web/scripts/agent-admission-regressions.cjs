const assert = require('node:assert/strict')
const fs = require('node:fs')
const { signIn, sleep, startCore } = require('./core-fixture.cjs')
const protocolAgent = require('./protocol-agent.cjs')

function waitForWelcome(socket, agent) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('Agent did not receive its welcome')), 5000)
    socket.addEventListener('open', () => {
      socket.send(JSON.stringify({
        version: 1, type: 'hello', payload: {
          agentId: agent.agentId, nodeId: agent.nodeId, agentVersion: 'dev', capabilities: agent.capabilities,
          permissions: { os: 'linux', architecture: 'amd64', effectiveUid: 0, effectiveGid: 0, supplementaryGroups: [0] }
        }
      }))
    }, { once: true })
    socket.addEventListener('message', event => {
      clearTimeout(timer)
      const frame = JSON.parse(event.data)
      if (frame.type === 'welcome') resolve(frame.payload.generation)
      else reject(new Error(`Unexpected Agent frame ${frame.type}`))
    }, { once: true })
    socket.addEventListener('close', () => {
      clearTimeout(timer)
      reject(new Error('Agent channel closed before welcome'))
    }, { once: true })
    socket.addEventListener('error', () => {
      clearTimeout(timer)
      reject(new Error('Agent WebSocket could not connect'))
    }, { once: true })
  })
}

async function inBatches(count, action) {
  for (let start = 0; start < count; start += 8) {
    const settled = await Promise.allSettled(Array.from({ length: Math.min(8, count - start) }, (_, index) => action(start + index)))
    const failure = settled.find(result => result.status === 'rejected')
    if (failure) throw failure.reason
  }
}

module.exports = async function agentAdmission() {
  const core = await startCore()
  const agents = [], sockets = [], polls = []
  let session
  const heartbeat = setInterval(() => {
    for (const channel of sockets) {
      if (!channel.generation || channel.socket.readyState !== WebSocket.OPEN) continue
      channel.socket.send(JSON.stringify({
        version: 1, type: 'heartbeat', generation: channel.generation, sequence: ++channel.sequence,
        payload: { capabilities: channel.agent.capabilities }
      }))
    }
  }, 5000)
  try {
    session = await signIn(core.base, core.credentials())
    await inBatches(258, async index => {
      const agent = await protocolAgent({ session, displayName: `Admission WebSocket ${index}` })
      agents.push(agent)
      const socket = new WebSocket(core.base.replace(/^http/, 'ws') + '/ws/v1/agent', {
        headers: { Authorization: 'Bearer ' + agent.credential }
      })
      const channel = { agent, socket, generation: 0, sequence: 0 }
      sockets.push(channel)
      channel.generation = await waitForWelcome(socket, agent)
    })

    await inBatches(72, async index => {
      const agent = await protocolAgent({ session, displayName: `Admission HTTP ${index}` })
      agents.push(agent)
      await agent.open()
      const answer = agent.receive(10000)
      answer.catch(() => {})
      polls.push({ agent, answer })
      await sleep(30)
    })
    assert.ok(sockets.every(({ socket }) => socket.readyState === WebSocket.OPEN))
    const listing = await session.call('nodes.list')
    assert.equal(listing.status(), 200, await listing.text())
    assert.equal((await listing.json()).nodes.length, 330)
    await inBatches(polls.length, async index => {
      const { agent, answer } = polls[index]
      const sent = await agent.post({ type: 'heartbeat', sequence: 1, payload: { capabilities: agent.capabilities } })
      assert.equal(sent.status(), 204, await sent.text())
      const ack = await answer
      assert.equal(ack?.type, 'heartbeat_ack')
      assert.equal(ack.sequence, 1)
    })
    console.log('agent-admission-regressions passed (258 WebSocket sessions, 72 concurrent HTTP long polls and management API).')
  } finally {
    clearInterval(heartbeat)
    for (const { socket } of sockets) socket.close()
    await inBatches(agents.length, index => agents[index].close().catch(() => {}))
    await session?.close()
    await core.stop()
    fs.rmSync(core.directory, { recursive: true, force: true })
  }
}

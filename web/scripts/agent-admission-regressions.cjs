const assert = require('node:assert/strict')
const fs = require('node:fs')
const { signIn, sleep, startCore } = require('./core-fixture.cjs')
const protocolAgent = require('./protocol-agent.cjs')
const commandSlots = 720
const submissionSlots = 576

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

function nextHostRequest({ socket }) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      socket.removeEventListener('message', incoming)
      reject(new Error('Agent command observation did not arrive'))
    }, 12000)
    function incoming(event) {
      const message = JSON.parse(event.data)
      if (message.type !== 'host_request') return
      clearTimeout(timer)
      socket.removeEventListener('message', incoming)
      resolve(message)
    }
    socket.addEventListener('message', incoming)
  })
}

async function checkCommandResultAdmission(session, sockets) {
  const jobId = 'e'.repeat(64)
  const read = channel => session.call('commands.get', { parameters: { nodeId: channel.agent.nodeId, jobId } })
  const reply = (channel, request, job = { id: jobId, status: 'succeeded', exitCode: 0, output: 'ready\n' }) => channel.socket.send(JSON.stringify({ version: 1, type: 'host_response',
    generation: channel.generation, requestId: request.requestId, payload: { status: 200, job } }))
  const held = sockets.slice(0, commandSlots)
  const incoming = Promise.all(held.map(nextHostRequest))
  const responses = Promise.all(held.map(read))
  responses.catch(() => {})
  const frames = await incoming
  assert.ok(frames.every(frame => frame.payload.action === 'commands.get'))
  const expired = await read(sockets[commandSlots])
  assert.equal(expired.status(), 503)
  assert.equal(expired.headers()['retry-after'], '1')

  const cancelChannel = sockets[commandSlots + 2], parameters = { nodeId: cancelChannel.agent.nodeId, jobId }
  const cancelForwarded = nextHostRequest(cancelChannel)
  const cancelPending = session.call('commands.cancel', { parameters })
  cancelPending.catch(() => {})
  const [whileSaturated, anonymous, cancellation] = await Promise.all([
    session.call('nodes.list'), fetch(session.url('commands.cancel', parameters), { method: 'DELETE' }), cancelForwarded,
  ])
  assert.equal(whileSaturated.status(), 200, await whileSaturated.text())
  const online = (await whileSaturated.json()).nodes.find(node => node.nodeId === parameters.nodeId)
  assert.equal(online?.status, 'online')
  assert.equal(anonymous.status, 401, await anonymous.text())
  assert.equal(cancellation.payload.action, 'commands.cancel')
  assert.equal(cancellation.payload.jobId, jobId)
  reply(cancelChannel, cancellation, { id: jobId, status: 'cancelled' })
  const canceled = await cancelPending
  assert.equal(canceled.status(), 200, await canceled.text())
  assert.equal((await canceled.json()).job.status, 'cancelled')

  const waiting = sockets[commandSlots + 1], forwarded = nextHostRequest(waiting), admitted = read(waiting)
  forwarded.catch(() => {})
  admitted.catch(() => {})
  await sleep(20)
  reply(held[0], frames[0])
  reply(waiting, await forwarded)
  const result = await admitted
  assert.equal(result.status(), 200, await result.text())
  assert.equal((await result.json()).job.output, 'ready\n')
  for (let index = 1; index < held.length; index++) reply(held[index], frames[index])
  assert.ok((await responses).every(response => response.status() === 200))
  return { heldResultReads: held.length, resultTimeoutHttp: expired.status(), waitingResultHttp: result.status(),
    nodeInventoryHttp: whileSaturated.status(), anonymousCancellationHttp: anonymous.status, reservedCancellationHttp: canceled.status() }
}

async function checkCommandSubmissionAdmission(session, sockets) {
  const submit = ({ agent }, index) => session.call('commands.submit', { parameters: { nodeId: agent.nodeId },
    headers: { 'Idempotency-Key': `admission-${index}` }, data: { script: "printf 'ready\\n'", timeoutSeconds: 10, confirm: true } })
  const reply = ({ socket, generation }, { requestId }) => socket.send(JSON.stringify({ version: 1,
    type: 'host_response', generation, requestId, payload: { status: 202, job: { id: 'f'.repeat(64), status: 'running' } } }))
  const held = sockets.slice(0, submissionSlots)
  const incoming = Promise.all(held.map(nextHostRequest))
  const responses = Promise.all(held.map(submit))
  responses.catch(() => {})
  const frames = await incoming
  assert.ok(frames.every(frame => frame.payload.action === 'commands.queue-submit'))
  const expired = await submit(sockets[submissionSlots], submissionSlots)
  assert.equal(expired.status(), 503, await expired.text())
  assert.equal(expired.headers()['retry-after'], '1')

  const waiting = sockets[submissionSlots + 1], forwarded = nextHostRequest(waiting), admitted = submit(waiting, submissionSlots + 1)
  forwarded.catch(() => {})
  admitted.catch(() => {})
  await sleep(15)
  reply(held[0], frames[0])
  reply(waiting, await forwarded)
  const result = await admitted
  assert.equal(result.status(), 202, await result.text())
  for (let index = 1; index < held.length; index++) reply(held[index], frames[index])
  assert.ok((await responses).every(response => response.status() === 202))
  return { heldSubmissions: held.length, submissionTimeoutHttp: expired.status(), waitingSubmissionHttp: result.status() }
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
    await inBatches(commandSlots + 18, async index => {
      const agent = await protocolAgent({ session, displayName: `Admission WebSocket ${index}`,
        capabilities: ['agent.heartbeat.v1', 'agent.os-permissions.v1', 'agent.metrics.v2', 'agent.host.v1'] })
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
    assert.equal((await listing.json()).nodes.length, sockets.length + polls.length)
    await inBatches(polls.length, async index => {
      const { agent, answer } = polls[index]
      const sent = await agent.post({ type: 'heartbeat', sequence: 1, payload: { capabilities: agent.capabilities } })
      assert.equal(sent.status(), 204, await sent.text())
      const ack = await answer
      assert.equal(ack?.type, 'heartbeat_ack')
      assert.equal(ack.sequence, 1)
    })
    const result = { ...await checkCommandResultAdmission(session, sockets), ...await checkCommandSubmissionAdmission(session, sockets) }
    const evidence = process.env.NODEDANCE_AGENT_ADMISSION_EVIDENCE
    if (evidence) fs.writeFileSync(evidence, JSON.stringify(result, null, 2) + '\n')
    console.log('agent-admission-regressions passed (Agent channels, command submissions, results and cancellation at capacity).')
  } finally {
    clearInterval(heartbeat)
    for (const { socket } of sockets) socket.close()
    await inBatches(agents.length, index => agents[index].close().catch(() => {}))
    await session?.close()
    await core.stop()
    fs.rmSync(core.directory, { recursive: true, force: true })
  }
}

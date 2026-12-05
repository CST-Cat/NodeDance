const {selectValue}=require('./arc-controls.cjs')
const assert=require('node:assert/strict'),fs=require('node:fs'),os=require('node:os'),path=require('node:path'),net=require('node:net'),crypto=require('node:crypto')
const {spawn,execFileSync}=require('node:child_process'),{chromium}=require('playwright')
const {eventually,sqlite}=require('./core-fixture.cjs')
const root=path.resolve(__dirname,'../..'),binary=path.join(root,'.build/nodedance'),artifacts=path.join(root,'.build/guest-audit')
fs.mkdirSync(artifacts,{recursive:true})
async function freePort(){const s=net.createServer();await new Promise(r=>s.listen(0,'127.0.0.1',r));const p=s.address().port;await new Promise(r=>s.close(r));return p}
;(async()=>{
 const directory=fs.mkdtempSync(path.join(os.tmpdir(),'nodedance-guest-audit-')),base=`http://127.0.0.1:${await freePort()}`
 const core=spawn(binary,['serve','--dev','--listen',new URL(base).host,'--data-dir',directory],{cwd:root,stdio:['ignore','pipe','pipe']});let logs='',browser,keepalive
 core.stdout.on('data',x=>logs+=x);core.stderr.on('data',x=>logs+=x)
 try{
  let ready=false;for(let i=0;i<100;i++){try{ready=(await fetch(base+'/api/v1/health')).ok}catch{}if(ready)break;if(core.exitCode!==null)throw Error(logs);await new Promise(r=>setTimeout(r,100))}assert.ok(ready)
  browser=await chromium.launch({headless:true});const admin=await browser.newContext({locale:'en-US'}),visitor=await browser.newContext({locale:'en-US'})
  const csrf=await(await admin.request.get(base+'/api/v1/auth/csrf')).json(),credentials=JSON.parse(fs.readFileSync(path.join(directory,'initial-admin.json'),'utf8'))
  const login=await admin.request.post(base+'/api/v1/auth/login',{headers:{Origin:base,'X-CSRF-Token':csrf.token},data:credentials});assert.equal(login.status(),200)
  const headers={Origin:base,'X-CSRF-Token':(await login.json()).csrfToken}
  const terminal=await browser.newContext({locale:'en-US'})
  const terminalCSRF=(await(await terminal.request.get(base+'/api/v1/auth/csrf')).json()).token
  const terminalLogin=await terminal.request.post(base+'/api/v1/auth/login',{headers:{Origin:base,'X-CSRF-Token':terminalCSRF},data:{...credentials,persistent:true}})
  assert.equal(terminalLogin.status(),200)
  const terminalCookies=await terminal.cookies()
  assert.equal(terminalCookies.find(c=>c.name==='nodedance_session').expires,-1)
  const sessionCatalog=await(await terminal.request.get(base+'/api/v1/operations')).json()
  const sessionsPath=sessionCatalog.operations.find(operation=>operation.name==='sessions.list').path
  const terminalSession=(await(await terminal.request.get(base+sessionsPath)).json()).sessions.find(session=>session.current)
  assert.ok(terminalSession)
  const database=path.join(directory,'nodedance.sqlite')
  const [[priorActivity]]=sqlite(database,'UPDATE browser_sessions SET last_seen_at=last_seen_at-2000000000 WHERE id=? RETURNING last_seen_at',[terminalSession.id])
  const readTerminal=actor=>Promise.all(Array.from({length:8},()=>actor.request.get(base+'/api/v1/auth/me')))
  assert.ok((await readTerminal(terminal)).every(response=>response.status()===200),'Concurrent activity shares renewal of a valid persistent session')
  assert.ok(sqlite(database,'SELECT last_seen_at FROM browser_sessions WHERE id=?',[terminalSession.id])[0][0]>priorActivity)
  const terminalToken=(await terminalLogin.json()).csrfToken
  assert.equal((await terminal.request.post(base+'/api/v1/auth/logout',{headers:{Origin:base,'X-CSRF-Token':terminalToken}})).status(),204)
  const revokedTerminal=await browser.newContext({locale:'en-US'});await revokedTerminal.addCookies(terminalCookies)
  assert.ok((await readTerminal(revokedTerminal)).every(response=>response.status()===401),'Concurrent use of a revoked session must fail')
  await revokedTerminal.close();await terminal.close()
  for(const rejectedAttempts of [1,2]){
   const recovery=await browser.newContext({locale:'en-US',viewport:{width:390,height:1000}})
   const recoveryPage=await recovery.newPage();recoveryPage.setDefaultTimeout(10000)
   await recoveryPage.goto(base);await recoveryPage.locator('#login-title').waitFor()
   const token=(await(await recovery.request.get(base+'/api/v1/auth/csrf')).json()).token
   assert.equal((await recovery.request.post(base+'/api/v1/auth/login',{headers:{Origin:base,'X-CSRF-Token':token},data:credentials})).status(),200)
   const priorCookies=await recovery.cookies();let attempts=0
   await recoveryPage.route('**/api/v1/auth/login',async route=>{attempts++;if(attempts<=rejectedAttempts)await route.fulfill({status:403,headers:{'X-Error-Code':'login_csrf'},body:'sign-in security token expired or changed\n'});else await route.continue()})
   await recoveryPage.locator('[name=username]').fill(credentials.username)
   await recoveryPage.locator('[name=password]').fill(credentials.password)
   await recoveryPage.locator('form button[type=submit]').click()
   if(rejectedAttempts===1){
    await recoveryPage.locator('.app-shell[data-authenticated=true][data-role=administrator][data-screen=nodes]').waitFor();assert.equal((await recovery.request.get(base+'/api/v1/auth/me')).status(),200);assert.equal(attempts,2)
    const stale=await browser.newContext({locale:'en-US'});await stale.addCookies(priorCookies);assert.equal((await stale.request.get(base+'/api/v1/auth/me')).status(),401);await stale.close()
   }else{
    await recoveryPage.getByText('Sign-in security credentials changed. Try signing in again; refresh the page if the problem persists.',{exact:true}).waitFor()
    assert.equal(attempts,2);assert.equal(await recoveryPage.locator('[name=password]').inputValue(),credentials.password)
    assert.equal((await recovery.request.get(base+'/api/v1/auth/me')).status(),200)
   }
   const fresh=(await(await recovery.request.get(base+'/api/v1/auth/csrf')).json()).token
   assert.equal((await recovery.request.post(base+'/api/v1/auth/logout',{headers:{Origin:base,'X-CSRF-Token':fresh}})).status(),204)
   await recovery.close()
  }
  const options=await(await admin.request.get(base+'/api/v1/guest/settings')).json();assert.equal(options.settings.enabled,false);assert.deepEqual(options.settings.nodes,[]);assert.deepEqual(options.settings.metrics,[])
  const page=await visitor.newPage();page.setDefaultTimeout(10000);const errors=[];page.on('pageerror',e=>{errors.push(e.message);console.error('Guest page error:',e.stack)})
  let guestReads=0;const privateReads=[];page.on('request',r=>{if(new URL(r.url()).pathname==='/api/v1/public/guest/display')guestReads++;const p=new URL(r.url()).pathname;if(p.startsWith('/api/v1/nodes')||p.startsWith('/api/v1/guest/settings')||p.startsWith('/api/v1/guest/preview'))privateReads.push(p)})
  await page.goto(base);await page.locator('#login-title').waitFor();assert.equal(await page.getByRole('button',{name:'Guest mode',exact:true}).count(),0)
  const passwordInput=page.locator('#login-password');let revealLoginRequests=0
  const countRevealLogin=request=>{if(new URL(request.url()).pathname==='/api/v1/auth/login')revealLoginRequests++}
  page.on('request',countRevealLogin)
  await passwordInput.fill('isolated-reveal-password')
  for(const theme of ['light','dark'])for(const width of [1440,390]){
   await page.setViewportSize({width,height:1000})
   await page.locator('.app-shell').evaluate((element,theme)=>{element.dataset.theme=theme;document.documentElement.dataset.theme=theme},theme)
   const eye=page.getByRole('button',{name:'Show password for 5 seconds',exact:true})
   assert.equal(await passwordInput.getAttribute('type'),'password')
   await eye.click();assert.equal(await passwordInput.getAttribute('type'),'text');assert.equal(await passwordInput.inputValue(),'isolated-reveal-password')
   await page.getByRole('button',{name:'Hide password',exact:true}).click();assert.equal(await passwordInput.getAttribute('type'),'password')
   await eye.focus();await page.keyboard.press('Space');assert.equal(await passwordInput.getAttribute('type'),'text')
   await page.locator('[name=username]').focus();assert.equal(await passwordInput.getAttribute('type'),'password')
   const geometry=await page.locator('.ui-password').evaluate(wrapper=>{const input=wrapper.querySelector('input').getBoundingClientRect(),button=wrapper.querySelector('button').getBoundingClientRect();return {input:input.toJSON(),button:button.toJSON(),padding:getComputedStyle(wrapper.querySelector('input')).paddingRight,inside:button.left>=input.left&&button.right<=input.right&&button.top>=input.top&&button.bottom<=input.bottom,space:parseFloat(getComputedStyle(wrapper.querySelector('input')).paddingRight)>=button.width}})
   assert.ok(geometry.inside&&geometry.space,'Eye stays inside the input without covering password text: '+JSON.stringify(geometry))

  }
  await page.getByRole('button',{name:'Show password for 5 seconds',exact:true}).click()
  await page.waitForFunction(()=>document.querySelector('#login-password')?.type==='password',{},{timeout:6500})
  assert.equal(await passwordInput.inputValue(),'isolated-reveal-password');assert.equal(revealLoginRequests,0)
  page.off('request',countRevealLogin);await passwordInput.fill('')
  console.log("Password visibility checks passed.")
  assert.equal((await visitor.request.get(base+'/api/v1/public/guest/display')).status(),404)
  const enrollment=await(await admin.request.post(base+'/api/v1/agents/enrollments',{headers,data:{displayName:'PRIVATE HOST NAME',coreUrl:base}})).json()
  for(const command of [enrollment.nativeInstallCommand,enrollment.dockerInstallCommand])assert.ok(command.includes('--token '+enrollment.token),'Administrator enrollment supplies a complete installation command')
  const credential=crypto.randomBytes(32).toString('hex'),agentHeaders={Authorization:'Bearer '+credential}
  const enrolled=await visitor.request.post(base+'/api/v1/agents/enroll',{headers:{Authorization:'Enrollment '+enrollment.token},data:{requestId:crypto.randomUUID(),credential}});assert.equal(enrolled.status(),201);const identity=await enrolled.json()
  const capabilities=['agent.heartbeat.v1','agent.os-permissions.v1','agent.metrics.v2']
  const opened=await visitor.request.post(base+'/api/v1/agents/channel',{headers:agentHeaders,data:{version:1,type:'hello',payload:{agentId:identity.agentId,nodeId:identity.nodeId,agentVersion:'agent-v0.1.10',capabilities,permissions:{os:'linux',architecture:'amd64',effectiveUid:0,effectiveGid:0,supplementaryGroups:[0]}}}});assert.equal(opened.status(),201)
  const channel=base+'/api/v1/agents/channel/'+(await opened.json()).channelId
  const welcome=await visitor.request.get(channel,{headers:agentHeaders}),generation=(await welcome.json()).payload.generation;let ack=welcome.headers()['x-channel-sequence'],write=0,sequence=0
  function snapshot(){const at=new Date().toISOString(),unknown=()=>({status:'unknown',reason:'unavailable',sampledAt:at,sampleAgeMillis:0}),known=value=>({status:'known',value,sampledAt:at,sampleAgeMillis:0});return {collectedAt:at,system:{hostname:known('PRIVATE HOST NAME'),os:unknown(),architecture:unknown(),platform:unknown(),platformFamily:unknown(),platformVersion:unknown(),kernelVersion:unknown()},cpu:{usagePercent:known(25),logicalCores:known(2)},memory:known({totalBytes:8192,availableBytes:4096,usedBytes:4096,usedPercent:50}),network:{summary:known({receivedBytesPerSecond:1048576,sentBytesPerSecond:524288}),interfaces:[],detailsTruncated:false},disk:{status:'unknown',reason:'unavailable',sampledAt:at,sampleAgeMillis:0,mounts:[],detailsTruncated:false},uptime:known({seconds:86400,bootId:'audit-boot'})}}
  let sending=false;async function report(){if(sending)return;sending=true;try{sequence++;const post=async(type,payload)=>{write++;const response=await visitor.request.post(channel,{headers:{...agentHeaders,'X-Channel-Sequence':String(write),'X-Channel-Ack':ack},data:{version:1,type,generation,sequence,payload}});assert.ok(response.ok(),await response.text())};await post('heartbeat',{capabilities});const received=await visitor.request.get(channel,{headers:{...agentHeaders,'X-Channel-Ack':ack}});assert.ok(received.ok());ack=received.headers()['x-channel-sequence'];await post('metrics',snapshot())}finally{sending=false}}
  await report();keepalive=setInterval(()=>report().catch(e=>errors.push(String(e))),10000)
  let metricsReady=false;for(let i=0;i<100;i++){const sample=await(await admin.request.get(base+`/api/v1/nodes/${identity.nodeId}/metrics`)).json();if(sample.metrics?.cpu?.usagePercent?.value===25){metricsReady=true;break}await new Promise(r=>setTimeout(r,25))}assert.ok(metricsReady,'Core did not apply simulated metrics')
  await eventually(()=>sqlite(database,'SELECT 1 FROM metrics_minute WHERE node_id=? AND metric_key=? LIMIT 1',[identity.nodeId,'cpu.usage_percent']).length===1,'Guest history sample was not persisted')
  const privateDomain=await admin.request.post(base+'/api/v1/domains',{headers,data:{name:'private-inventory.example',label:'PRIVATE DOMAIN INVENTORY'}});assert.equal(privateDomain.status(),201)
  const privateProvider=await admin.request.post(base+'/api/v1/certificates/providers',{headers,data:{name:'PRIVATE CERTIFICATE PROVIDER',kind:'cloudflare',zoneId:'a'.repeat(32),apiToken:'PRIVATE-DNS-TOKEN-NEVER-PUBLIC'}});assert.equal(privateProvider.status(),201)
  const privateComposeAlias=await admin.request.put(base+`/api/v1/nodes/${identity.nodeId}/preferences`,{headers,data:{targetKind:'compose_project',identity:'compose_project:'+'a'.repeat(64),alias:'PRIVATE COMPOSE DISPLAY NAME',visible:true}});assert.equal(privateComposeAlias.status(),204)
  const privateCountry=await admin.request.put(base+`/api/v1/nodes/${identity.nodeId}/preferences`,{headers,data:{targetKind:'node',identity:'node:'+identity.nodeId,countryCode:'CN',location:{countryCode:'CN',city:'PRIVATE CITY LOCATION',region:'PRIVATE LOCATION REGION',latitude:22.5431,longitude:114.0579},visible:true}});assert.equal(privateCountry.status(),204)
  const adminNodes=await(await admin.request.get(base+'/api/v1/nodes')).json();assert.equal(adminNodes.nodes.find(n=>n.nodeId===identity.nodeId).country.source,'manual')
  const probeResponse=await admin.request.post(base+'/api/v1/probes',{headers,data:{nodeId:identity.nodeId,name:'PRIVATE PROBE NAME',kind:'tcp',target:'tcp://127.0.0.1:9',intervalSeconds:60,timeoutSeconds:3,enabled:false}});assert.equal(probeResponse.status(),201);const probe=await probeResponse.json()
  const policy={...options.settings,enabled:true,showStatus:true,metrics:['cpu.usage_percent','network.received_bytes_per_second'],historyHours:1,nodes:[{id:identity.nodeId,name:'Public node'}],probes:[{id:probe.id,name:'Public service'}]}
  const saved=await admin.request.put(base+'/api/v1/guest/settings',{headers,data:policy});assert.equal(saved.status(),200);let current=await saved.json()
  const raw=await(await visitor.request.get(base+'/api/v1/public/guest/display')).text();for(const secret of [identity.nodeId,identity.agentId,'PRIVATE HOST NAME','PRIVATE CITY LOCATION','PRIVATE LOCATION REGION','PRIVATE PROBE NAME','PRIVATE COMPOSE DISPLAY NAME','private-inventory.example','PRIVATE DOMAIN INVENTORY','PRIVATE CERTIFICATE PROVIDER','PRIVATE-DNS-TOKEN-NEVER-PUBLIC','tcp://','hostname','memory.used_percent','credential'])assert.ok(!raw.includes(secret),secret)
  const publicDisplay=JSON.parse(raw);let historyPoints=0
  for(const node of publicDisplay.nodes){
   assert.ok(!Object.hasOwn(node,"countryCode"));
   assert.ok(!Object.hasOwn(node,"country"),"Private node country metadata must not enter guest projection");
   for(const field of ["location","latitude","longitude","city","region"])assert.ok(!Object.hasOwn(node,field),"Private precise location must not enter guest projection");
   assert.ok(node.history,'Selected history must be included')
   const from=Date.parse(node.history.from),to=Date.parse(node.history.to)
   assert.ok(Number.isFinite(from)&&Number.isFinite(to)&&from<to)
   for(const series of node.history.series)for(const point of series.points){
    const bucket=Date.parse(point.bucketAt);historyPoints++
    assert.ok(bucket>=from&&bucket<to,'Guest history bucket must respect the exact [from,to) window')
   }
  }
  assert.ok(historyPoints>0,'History bounds must be checked against actual persisted fixture samples')
  const privilegedGuest=await admin.request.get(base+'/api/v1/public/guest/display');assert.equal(privilegedGuest.status(),200);assert.deepEqual(await privilegedGuest.json(),JSON.parse(raw),'Administrator cookie must not expand guest projection')
  await page.reload();await page.getByRole('button',{name:'Guest mode',exact:true}).waitFor();assert.equal(guestReads,0,'Display data must not be loaded before guest selection')
  for(const theme of ['light','dark'])for(const width of [390,1440]){await page.setViewportSize({width,height:1000});await page.locator('.app-shell').evaluate((el,theme)=>{el.dataset.theme=theme;document.documentElement.dataset.theme=theme},theme);await page.waitForTimeout(350);assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));}
  await page.getByRole('button',{name:'Guest mode',exact:true}).click();await page.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  assert.equal(guestReads,1,'Entering guest mode reads the public display once')
  const display=page.locator('[data-testid=guest-display]');try{await display.getByText('25.0 %',{exact:true}).waitFor()}catch(e){console.error('Guest response:',raw,'Guest text:',await display.textContent());throw e};await display.getByRole('button',{name:'Refresh',exact:true}).click()
  assert.deepEqual(privateReads,[],'Guest screen must not load private APIs');assert.equal(await page.locator('#workspace-navigation').count(),0)
  assert.equal(new URL(page.url()).hash,'#/guest')
  await page.goBack();await page.locator('#login-title').waitFor();assert.equal(new URL(page.url()).hash,'#/login')
  await page.goForward();await page.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  const restoredReads=[];const observeRestore=r=>{const p=new URL(r.url()).pathname;if(p.startsWith('/api/')&&!p.startsWith('/api/v1/public/')&&p!=='/api/v1/operations')restoredReads.push(p)}
  page.on('request',observeRestore);await page.reload();await page.getByRole('heading',{name:'Public node',exact:true}).waitFor();page.off('request',observeRestore)
  assert.deepEqual(restoredReads,[],'Restoring a guest URL must not fetch administrator data')
  assert.equal(new URL(page.url()).hash,'#/guest')

  await page.evaluate(()=>{history.replaceState({authenticated:true,role:'admin'},'',location.href);location.hash='/settings'})
  await page.locator('#login-title').waitFor();assert.equal(await page.locator('#workspace-navigation').count(),0,'A history marker cannot grant administrator access')
  await page.goBack();await page.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  assert.equal((await visitor.request.get(base+'/api/v1/nodes')).status(),401);assert.equal((await visitor.request.post(base+'/api/v1/updates/apply',{data:{component:'core',confirm:true}})).status(),401)
  await page.evaluate(()=>{localStorage.setItem('nodedance.mode','admin');sessionStorage.setItem('nodedance.mode','admin');document.querySelector('.app-shell').dataset.authenticated='true'})
  assert.equal((await visitor.request.get(base+'/api/v1/guest/settings',{headers:{'X-Mode':'admin'}})).status(),401,'A browser mode marker cannot authenticate')
  await display.getByRole('button',{name:'Back to login',exact:true}).click();await page.locator('#login-title').waitFor();assert.equal(await page.locator('#workspace-navigation').count(),0,'Guest exit must revalidate the session')
  await page.getByRole('button',{name:'Guest mode',exact:true}).click();await page.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  const adminPage=await admin.newPage();adminPage.setDefaultTimeout(10000);adminPage.on('pageerror',e=>{errors.push(e.message);console.error('Guest page error:',e.stack)});await adminPage.goto(base)
  const card=adminPage.locator('.vps-card').first();await card.waitFor()
  const accountTrigger=adminPage.locator('.account-trigger'),accountPanel=adminPage.locator('.account-panel')
  assert.equal(await page.locator('.account-trigger,.account-panel').count(),0,'Anonymous guest must not expose account controls')
  await accountTrigger.click();await accountPanel.waitFor({state:'visible'})
  assert.ok(await accountPanel.evaluate(panel=>panel.getBoundingClientRect().bottom<=document.querySelector('.account-trigger').getBoundingClientRect().top),'Account card opens upward')
  await adminPage.keyboard.press('Escape');await accountPanel.waitFor({state:'hidden'})
  assert.equal(await accountTrigger.evaluate(el=>document.activeElement===el),true,'Escape restores account trigger focus')
  await accountTrigger.click();await accountPanel.getByRole('menuitem',{name:'Settings',exact:true}).click()
  await adminPage.locator('.settings-sections').waitFor();assert.equal(await adminPage.locator('.settings-sidebar').count(),0)
  current=await require('./guest-metric-selector.cjs')({page:adminPage,admin,base})
  await adminPage.goto(base);await card.waitFor()

  const viewerCreated=await admin.request.post(base+'/api/v1/accounts',{headers,data:{username:'guest-audit-reader',displayName:'Read-only audit',role:'viewer',password:'isolated-reader-password'}});assert.equal(viewerCreated.status(),201)
  const readonly=await browser.newContext({locale:'en-US'});const readonlyCSRF=(await(await readonly.request.get(base+'/api/v1/auth/csrf')).json()).token
  assert.equal((await readonly.request.post(base+'/api/v1/auth/login',{headers:{Origin:base,'X-CSRF-Token':readonlyCSRF},data:{username:'guest-audit-reader',password:'isolated-reader-password'}})).status(),200)
  const readonlyPage=await readonly.newPage();readonlyPage.on('pageerror',e=>errors.push(e.message));await readonlyPage.goto(base);await readonlyPage.locator('.vps-card').first().waitFor()
  assert.equal(await readonlyPage.locator('.vps-card-actions:visible,.vps-card-shortcuts:visible').count(),0,'Read-only cards must not expose remote controls')
  await readonlyPage.locator('.vps-card .vps-name').first().click();await readonlyPage.locator('#detail-title').waitFor()
  const readonlyTabs=readonlyPage.getByTestId('node-detail-navigation');await readonlyTabs.getByRole('button',{name:'Overview',exact:true}).waitFor()
  assert.equal(await readonlyTabs.getByRole('button',{name:'Files',exact:true}).count(),0,'Read-only node navigation must not expose files')
  await readonlyTabs.getByRole('button',{name:'History',exact:true}).click();await readonlyPage.locator('.history-panel').waitFor()
  await readonly.close()
  assert.ok(!(await card.innerText()).includes(identity.nodeId),'Node cards must hide internal UUIDs')
  assert.equal(await card.locator('.vps-card-version .agent-version').innerText(),'agent-v0.1.10')
  for(const theme of ['light','dark'])for(const width of [390,1440]){
   await adminPage.setViewportSize({width,height:1000});await adminPage.locator('.app-shell').evaluate((el,theme)=>{el.dataset.theme=theme;document.documentElement.dataset.theme=theme},theme)
   await adminPage.evaluate(()=>window.scrollTo(0,0));await adminPage.waitForTimeout(350)
   assert.ok(await adminPage.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),'Node card layout overflow')

  }
  await card.locator('.vps-name').click();await adminPage.locator('#detail-title').waitFor()
  assert.ok(!(await adminPage.locator('.detail-heading').innerText()).includes(identity.nodeId),'Node detail headings must hide internal UUIDs')
  for(const theme of ['light','dark'])for(const width of [390,1440]){
   await adminPage.setViewportSize({width,height:1000});await adminPage.locator('.app-shell').evaluate((el,theme)=>{el.dataset.theme=theme;document.documentElement.dataset.theme=theme},theme)
   await adminPage.evaluate(()=>window.scrollTo(0,0));await adminPage.waitForTimeout(350)
   assert.ok(await adminPage.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),'Node detail layout overflow')

  }
  await adminPage.setViewportSize({width:1440,height:1000});await adminPage.waitForTimeout(350)
  const detailURL=adminPage.url();assert.ok(new URL(detailURL).hash.includes('node='+identity.nodeId))
  await adminPage.goBack();await card.waitFor();assert.equal(new URL(adminPage.url()).hash,'#/nodes')
  await adminPage.goForward();await adminPage.locator('#detail-title').waitFor();assert.equal(adminPage.url(),detailURL)
  const detailTabs=adminPage.locator('.node-detail-navigation')
  const overviewTab=detailTabs.getByRole('button',{name:'Overview',exact:true})
  const probesTab=detailTabs.getByRole('button',{name:'Service probes',exact:true})
  const historyTab=detailTabs.getByRole('button',{name:'History',exact:true})
  const probesPanel=adminPage.getByTestId('service-probes')
  assert.equal(await probesPanel.count(),0,'Overview must not contain the full service probe panel')
  await probesTab.click();await probesPanel.waitFor()
  assert.ok(new URL(adminPage.url()).hash.includes('section=probes'),'Service probes have their own detail URL')
  assert.equal(await probesTab.getAttribute('aria-current'),'page')
  await adminPage.reload();await probesPanel.waitFor()
  assert.equal(await probesTab.getAttribute('aria-current'),'page','Reload preserves the service probes tab')
  await adminPage.goBack();await adminPage.waitForFunction(()=>!location.hash.includes('section='))
  await probesPanel.waitFor({state:'detached'})
  assert.equal(await overviewTab.getAttribute('aria-current'),'page')
  assert.equal(await probesPanel.count(),0,'Returning to overview removes the full service probe panel')
  await historyTab.click();await adminPage.waitForFunction(()=>location.hash.includes('section=history'))
  assert.equal(await probesPanel.count(),0,'History must not retain the service probe panel')
  await adminPage.locator('[data-testid=history-chart] canvas').waitFor()
  assert.ok(await adminPage.locator('[data-testid=history-chart] canvas').isVisible(),'First asynchronous history load initializes the actual chart')
  await adminPage.reload();await adminPage.locator('#detail-title').waitFor();assert.equal(await historyTab.getAttribute('aria-current'),'page')
  await adminPage.goBack();await overviewTab.waitFor();await adminPage.waitForFunction(()=>!location.hash.includes('section='));await overviewTab.and(adminPage.locator('[aria-current=page]')).waitFor()
  assert.equal(await overviewTab.getAttribute('aria-current'),'page','Browser Back restores overview after history')
  assert.ok(!new URL(adminPage.url()).hash.includes('section='))
  const privateMenuPage=await admin.newPage();privateMenuPage.setDefaultTimeout(10000)
  await privateMenuPage.goto(base+'/#/operations')
  await selectValue(privateMenuPage.locator('.operation-layout aside button[data-dropdown-field]'),'nodes.save-asset')
  await privateMenuPage.locator('.operation-form').locator('button[data-dropdown-field]').first().click()
  await privateMenuPage.getByRole('menu').waitFor()
  await privateMenuPage.evaluate(()=>{location.hash='/guest'})
  await privateMenuPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  assert.equal(await privateMenuPage.getByRole('menu').count(),0,'Guest entry immediately removes private operation dropdown portals')
  await privateMenuPage.close()
  const globalPage=await admin.newPage();globalPage.setDefaultTimeout(10000)
  await globalPage.goto(base+'/#/global-overview');await globalPage.locator('.global-overview').waitFor();await globalPage.locator('.global-orbit').waitFor()
  await globalPage.evaluate(()=>{location.hash='/guest'})
  await globalPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  assert.equal(await globalPage.locator('.global-overview,.global-orbit canvas').count(),0,'Guest entry removes the private global view and its renderer')
  assert.equal(await globalPage.locator('[style*="anchor-name: --cobe-"]').count(),0,'Guest entry clears COBE marker and arc anchors')
  assert.equal(await globalPage.evaluate(()=>[...document.head.querySelectorAll('style')].filter(el=>el.textContent.includes('--cobe-visible-fleet-')).length),0,'Guest entry clears private COBE visibility styles')
  const anonymousGlobal=await visitor.newPage(),globalPrivateReads=[]
  anonymousGlobal.on('request',request=>{if(new URL(request.url()).pathname.startsWith('/api/v1/nodes'))globalPrivateReads.push(request.url())})
  await anonymousGlobal.goto(base+'/#/global-overview');await anonymousGlobal.locator('#login-title').waitFor()
  assert.equal(await anonymousGlobal.locator('.global-overview').count(),0);assert.deepEqual(globalPrivateReads,[],'Anonymous global-view deep links must not read private fleet data')
  await anonymousGlobal.close();await globalPage.close()
  const savedAdminCookies=await admin.cookies(base),managementURL=adminPage.url()
  const guestPrivateRequests=[]
  const trackGuest=r=>{const p=new URL(r.url()).pathname;if(p.startsWith('/api/')&&!p.startsWith('/api/v1/public/')&&p!=='/api/v1/operations')guestPrivateRequests.push(p)}
  adminPage.on('request',trackGuest)
  await adminPage.evaluate(()=>{location.hash='/guest'})
  await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  assert.equal(await adminPage.locator('.product-dropdown-menu').count(),0,'Guest entry immediately removes private dropdown portals')
  await adminPage.reload();await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  adminPage.off('request',trackGuest);assert.deepEqual(guestPrivateRequests,[],'Administrator cookies must not expand guest history restoration')
  await adminPage.goBack();await adminPage.locator('#detail-title').waitFor();assert.equal(adminPage.url(),managementURL)
  await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  let releaseGuard,guardStarted
  const held=new Promise(r=>releaseGuard=r),started=new Promise(r=>guardStarted=r)
  await adminPage.route('**/api/v1/auth/me',async route=>{const response=await route.fetch();assert.equal(response.status(),200);guardStarted();await held;await route.fulfill({response})})
  await adminPage.evaluate(()=>{location.hash='/alerts'});await started
  guestPrivateRequests.length=0;adminPage.on('request',trackGuest)
  await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  releaseGuard();await adminPage.waitForTimeout(200);await adminPage.unroute('**/api/v1/auth/me')
  adminPage.off('request',trackGuest);assert.deepEqual(guestPrivateRequests,[],'A stale permission response must not load a private page after entering guest mode')
  assert.equal(new URL(adminPage.url()).hash,'#/guest');assert.equal(await adminPage.locator('#workspace-navigation').count(),0)
  const profileOperation=(await(await admin.request.get(base+'/api/v1/operations')).json()).operations.find(operation=>operation.name==='profile.get');assert.ok(profileOperation);const profilePath=profileOperation.path;
  const oldTheme=await adminPage.evaluate(()=>localStorage.getItem('nodedance.theme'));let releaseProfile,profileStarted,profileFinished;
  const profileHeld=new Promise(resolve=>releaseProfile=resolve),profilePending=new Promise(resolve=>profileStarted=resolve),profileDone=new Promise(resolve=>profileFinished=resolve);
  const profileRoute=async route=>{const response=await route.fetch(),profile=await response.json();profileStarted();await profileHeld;try{await route.fulfill({json:{...profile,theme:oldTheme==='dark'?'light':'dark'}})}finally{profileFinished()}};
  await adminPage.route('**'+profilePath,profileRoute);
  try{
   await adminPage.evaluate(()=>{location.hash='/alerts'});await profilePending;await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor();
   releaseProfile();await profileDone;await adminPage.waitForTimeout(100);assert.equal(await adminPage.evaluate(()=>localStorage.getItem('nodedance.theme')),oldTheme,'An old private profile cannot update the guest appearance');
  }finally{releaseProfile();await adminPage.unroute('**'+profilePath,profileRoute)}
  await admin.clearCookies();await adminPage.goBack();await adminPage.locator('#login-title').waitFor()
  assert.equal(await adminPage.locator('#workspace-navigation').count(),0,'Back to management must reject a missing administrator session')
  await admin.addCookies(savedAdminCookies);await adminPage.goto(managementURL);await adminPage.locator('#detail-title').waitFor()
  await adminPage.getByTestId('node-detail-navigation').getByRole('button',{name:'Back to home',exact:true}).click();await adminPage.locator('.nodes-dashboard').waitFor()
  await adminPage.getByRole('button',{name:'Settings',exact:true}).click();await adminPage.locator('.guest-settings').waitFor()
  let releaseNodes,nodesStarted
  const heldNodes=new Promise(r=>releaseNodes=r),startedNodes=new Promise(r=>nodesStarted=r)
  await adminPage.route('**/api/v1/nodes',async route=>{const response=await route.fetch();nodesStarted();await heldNodes;await route.fulfill({response})})
  await adminPage.getByRole('button',{name:'Nodes',exact:true}).click();await startedNodes
  await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  guestPrivateRequests.length=0;adminPage.on('request',trackGuest)
  releaseNodes();await adminPage.waitForTimeout(200);await adminPage.unroute('**/api/v1/nodes');adminPage.off('request',trackGuest)
  assert.deepEqual(guestPrivateRequests,[],'An unmounted node page must not start new private reads after entering guest mode')
  let releaseFiles,filesStarted
  const heldFiles=new Promise(r=>releaseFiles=r),startedFiles=new Promise(r=>filesStarted=r)
  const fileStatOperation=(await(await admin.request.get(base+'/api/v1/operations')).json()).operations.find(operation=>operation.name==='files.stat');assert.ok(fileStatOperation);
  const filesRoute=base+fileStatOperation.path.replace('{nodeId}',identity.nodeId)+'?*'
  await adminPage.route(filesRoute,async route=>{const response=await route.fetch();filesStarted();await heldFiles;await route.fulfill({response})})
  await adminPage.goto(base+`/#/nodes?node=${identity.nodeId}&section=files`);await startedFiles
  await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
  guestPrivateRequests.length=0;adminPage.on('request',trackGuest)
  releaseFiles();await adminPage.waitForTimeout(300);await adminPage.unroute(filesRoute);adminPage.off('request',trackGuest)
  assert.deepEqual(guestPrivateRequests,[],'Disposed file manager must not start private reads after guest entry')
  for(const method of ['POST','DELETE']){
    await adminPage.goto(base+'/#/host-management?tab=enrollment')
    await adminPage.locator('.host-page form .primary-button').waitFor()
    let releaseGrant,grantStarted
    const heldGrant=new Promise(r=>releaseGrant=r),startedGrant=new Promise(r=>grantStarted=r)
    const grantRoute='**/api/v1/agents/enrollment-grants**'
    await adminPage.route(grantRoute,async route=>{
      if(route.request().method()!==method){await route.continue();return}
      const response=await route.fetch();assert.equal(response.status(),method==='POST'?201:204)
      grantStarted();await heldGrant;await route.fulfill({response})
    })
    if(method==='POST')await adminPage.locator('.host-page form .primary-button').click()
    else await adminPage.locator('.host-result button').first().click()
    await startedGrant
    await adminPage.evaluate(()=>{location.hash='/guest'});await adminPage.getByRole('heading',{name:'Public node',exact:true}).waitFor()
    guestPrivateRequests.length=0;adminPage.on('request',trackGuest)
    releaseGrant();await adminPage.waitForTimeout(500)
    await adminPage.unroute(grantRoute);adminPage.off('request',trackGuest)
    assert.deepEqual(guestPrivateRequests,[],`${method} grant completion must not read private data after guest entry`)
    assert.equal(await adminPage.locator('#workspace-navigation').count(),0)
  }
  await adminPage.goto(managementURL);await adminPage.locator('#detail-title').waitFor()
  await adminPage.getByTestId('node-detail-navigation').getByRole('button',{name:'Back to home',exact:true}).click();await adminPage.locator('.nodes-dashboard').waitFor()
  assert.equal(await adminPage.getByRole('button',{name:'Guest display',exact:true}).count(),0,'Guest settings are consolidated under personal settings');
  await adminPage.getByRole('button',{name:'Settings',exact:true}).click();

  const form=adminPage.locator('.guest-settings');await form.getByRole('checkbox').first().waitFor();assert.equal(await form.getByRole('checkbox').filter({visible:true}).count()>0,true)
  await form.getByRole('button',{name:'Preview saved guest view',exact:true}).click();await form.locator('[data-testid=guest-display]').getByRole('heading',{name:'Public node',exact:true}).waitFor()
  const response=adminPage.waitForResponse(r=>r.url().endsWith('/guest/settings')&&r.request().method()==='PUT');await form.getByRole('button',{name:'Save display settings',exact:true}).click();assert.equal((await response).status(),200)
  current=(await(await admin.request.get(base+'/api/v1/guest/settings')).json()).settings
  for(const [name,p] of [['guest',page],['settings',adminPage]])for(const theme of ['light','dark'])for(const width of [390,1440]){await p.setViewportSize({width,height:1000});await p.locator('.app-shell').evaluate((el,theme)=>{el.dataset.theme=theme;document.documentElement.dataset.theme=theme},theme);await p.evaluate(()=>window.scrollTo(0,0));await p.waitForTimeout(350);assert.ok(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),`${name} overflow`);}
  if(process.env.NODEDANCE_GUEST_ATTACKS==='1'){
   await require('./guest-restart-regressions.cjs')()
   console.log('GUEST SECURITY: starting browser attack matrix')
   const attacks=await require('./guest-attacks.cjs')({base,page,visitor,admin,headers,current,identity,probe,stopReporting:async()=>{clearInterval(keepalive);while(sending)await new Promise(r=>setTimeout(r,10))},artifacts})
   current=attacks.policy
   assert.equal(attacks.failures.length,0,'Guest attack findings: '+JSON.stringify(attacks.failures))
  }
  const disabled=await admin.request.put(base+'/api/v1/guest/settings',{headers,data:{...current,enabled:false}});assert.equal(disabled.status(),200)
  await page.waitForTimeout(1100);await display.getByRole('button',{name:'Refresh',exact:true}).click();await page.waitForFunction(()=>!document.querySelector('[data-testid=guest-display] h2'))
  let withdrawn=await visitor.request.get(base+'/api/v1/public/guest/display');for(let attempt=0;attempt<30&&withdrawn.status()===503&&Number(withdrawn.headers()['retry-after'])>0;attempt++){await page.waitForTimeout(Number(withdrawn.headers()['retry-after'])*1000);withdrawn=await visitor.request.get(base+'/api/v1/public/guest/display')}
  assert.equal(withdrawn.status(),404)
  await adminPage.setViewportSize({width:1440,height:1000});await adminPage.goto(base+'/#/settings');await adminPage.locator('.settings-sections').waitFor()
  await adminPage.locator('.account-trigger').click();await adminPage.locator('.account-panel').getByRole('menuitem',{name:'Sign out',exact:true}).click()
  await adminPage.locator('#login-title').waitFor();assert.equal(await adminPage.locator('.account-trigger,.account-panel').count(),0,'Sign out removes all account controls')
  assert.equal((await admin.request.get(base+'/api/v1/auth/me')).status(),401,'Account card sign out invalidates the real session')
  assert.deepEqual(errors,[]);console.log("Guest authentication, publication and withdrawal checks passed.")
 }finally{if(keepalive)clearInterval(keepalive);if(browser)await browser.close();core.kill('SIGTERM');if(core.exitCode===null)await new Promise(r=>{core.once('exit',r);setTimeout(()=>{core.kill('SIGKILL');r()},5000).unref()});fs.rmSync(directory,{recursive:true,force:true})}
})().catch(e=>{console.error(e);process.exitCode=1})

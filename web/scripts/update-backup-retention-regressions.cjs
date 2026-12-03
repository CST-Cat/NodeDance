const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path')
const {execFileSync}=require('node:child_process')
const {agentBinary,binary,startCore,signIn,eventually}=require('./core-fixture.cjs')
const rootAgent=require('./agent-fixture.cjs')

const nativeFixtures=String.raw`
import json, os, pathlib, shutil, subprocess, sys, tempfile

for component, executable in zip(('core', 'agent'), sys.argv[1:]):
    with tempfile.TemporaryDirectory(prefix='nodedance-update-retention-') as home:
        directory=pathlib.Path(home)
        binary=directory/'binary'
        shutil.copyfile(executable,binary)
        binary.chmod(0o755)
        data=directory/'state'
        data.mkdir(mode=0o700)
        agent_config=data/'agent.json'
        agent_config.write_text('{}')
        agent_config.chmod(0o600)
        updates=directory/'.state-updates'
        updates.mkdir(mode=0o700)
        def job_id(index):
            return '%032x' % index
        for index, version in enumerate([1,2,3,4,5,6,7,8,7,9,10],1):
            identifier=job_id(index)
            workspace=updates/identifier
            workspace.mkdir(mode=0o700)
            previous=workspace/'previous-binary'
            previous.write_text('unique recovery material '+str(version))
            previous.chmod(0o700)
            (workspace/'release-binary').write_text('temporary downloaded bytes')
            if index!=11:
                (workspace/'data').mkdir(mode=0o700)
                (workspace/'data'/'record').write_text('protected state')
            journal={
                'id':identifier, 'component':component, 'mode':'systemd',
                'current':component+'-v0.0.'+str(version), 'target':component+'-v0.0.20',
                'started':'2026-11-%02dT00:00:00Z'%index, 'finished':'2026-11-%02dT00:00:01Z'%index,
                'status':{10:'rollback_failed',11:'failed'}.get(index, 'succeeded'),
                'stage':'downloading' if index==11 else 'complete',
                'backup':identifier+'/data' if index!=11 else '', 'OldBinary':str(previous),
                'Snapshot':index!=11, 'Switched':index!=11,
            }
            record=updates/(identifier+'.json')
            record.write_text(json.dumps(journal))
            record.chmod(0o600)

        def reconcile(limit=None):
            if limit is not None:
                settings=data/'update-backups.json'
                settings.write_text(json.dumps({'retainedVersions':limit}))
                settings.chmod(0o600)
            config={'stateDir':str(updates), 'targets':{component:{
                'mode':'systemd', 'binary':str(binary),'dataDir':str(data),
                'unit':'nodedance.service' if component=='core' else 'nodedance-agent.service',
                'healthUrl':'http://127.0.0.1:8180/api/v1/health',
            }}}
            rpc={'action':'retain-backups','request':{'component':component}}
            response=subprocess.run([str(binary),'__update-rpc',json.dumps(config),json.dumps(rpc)],
                                    capture_output=True,text=True,check=True,timeout=25)
            result=json.loads(response.stdout)
            assert result=={'status':200,'data':{'retainedVersions':limit or 5}},result

        def verify(kept):
            for index in range(1,11):
                identifier=job_id(index)
                workspace=updates/identifier
                journal=json.loads((updates/(identifier+'.json')).read_text())
                retain=index in kept or index==10
                assert workspace.exists()==retain, (component,index,kept)
                assert journal.get('backupDeleted',False)!=retain, journal
                assert not (workspace/'release-binary').exists(), workspace
                if retain:
                    assert (workspace/'previous-binary').is_file() and (workspace/'data'/'record').is_file(), workspace
            assert agent_config.read_text()=='{}'
            failed=updates/job_id(11)
            failure=json.loads((updates/(job_id(11)+'.json')).read_text())
            assert failure['status']=='failed' and not failure.get('backupDeleted') and not failure['OldBinary']
            assert not any(failed.iterdir()), failed
        reconcile()
        verify({9,8,6,5,4})
        reconcile(2)
        verify({9,8})
        reconcile(8)
        verify({9,8})
`;

module.exports=async function updateBackupRetention(){
 execFileSync('sudo',['-n','python3','-c',nativeFixtures,binary,agentBinary],{timeout:75000,stdio:'inherit'})
 let core=await startCore(),session,agent
 try{
  const credentials=core.credentials()
  session=await signIn(core.base,credentials)
  const change=async count=>{
   const configured=await session.call('updates.configure',{data:{retainedVersions:count}})
   assert.equal(configured.status(),200,await configured.text())
  }
  await change(7)
  agent=await rootAgent({session,displayName:'Backup retention fixture'});await agent.start()
  const agentSettings=path.join(agent.state,'update-backups.json')
  const observe=count=>eventually(()=>{
   try{return JSON.parse(execFileSync('sudo',['-n','cat','--',agentSettings],{encoding:'utf8',stdio:['ignore','pipe','ignore']})).retainedVersions===count}catch{return false}
  },'Agent did not persist the Core backup retention setting',80,125)
  await observe(7)
  await change(3)
  await agent.stop();await agent.start();await observe(3)
  await session.close();await core.stop()
  core=await startCore({port:core.port,directory:core.directory});session=await signIn(core.base,credentials)
  assert.deepEqual(await(await session.call('updates.settings')).json(),{retainedVersions:3})
  console.log('Update backup retention passed for Core and Agent: default five, distinct versions, configurable pruning, preserved recovery failures and persisted policy.')
 }finally{
  if(agent)await agent.remove().catch(()=>{});if(session)await session.close().catch(()=>{})
  await core.stop();fs.rmSync(core.directory,{recursive:true,force:true})
 }
}

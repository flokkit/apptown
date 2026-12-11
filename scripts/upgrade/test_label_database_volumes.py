"""Local filesystem fixtures only: never connects to a Docker host or AppTown."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('label-database-volumes.sh').resolve()
# One executable impersonates the external commands and stores Docker metadata
# separately from volume files, as a daemon does. Copies move actual fixture bytes.
MOCK = r'''#!/usr/bin/env python3
import json,os,sys,shutil
from pathlib import Path
root=Path(os.environ['LABEL_FIXTURE'])
a=sys.argv[1:]; tool=Path(sys.argv[0]).name
with (root/'calls').open('a') as f: f.write(json.dumps([tool]+a)+'\n')
state=json.loads((root/'state').read_text())
def save(): (root/'state').write_text(json.dumps(state))
def vol(n): return root/'volumes'/n
if tool=='psql':
 sql=sys.stdin.read()
 if 'WITH changed' in sql:
  assert not state['running']; state['bound']=state['labels']['pg']['apptown.volume']; save(); print(1)
 elif 'SELECT r.state' in sql: print('released' if state.get('released') else '')
 else: print('binding|pg|'+state.get('bound','')+'|7|deployment|old-release|http://fixture.invalid')
elif tool=='apptown':
 if a[:2]==['deployment','stop']: state['app']=False
 elif a[0]=='release':
  assert a==['release','shop','main','--release','7','--accept-uncopied-data']
  assert not state['running'] and state['removed'] and state['bound']==state['labels']['pg']['apptown.volume']
  assert (vol('pg')/'PG_VERSION').read_text()=='17\n'
  state.update(released=not state.get('pending'),running=True,removed=False)
 elif a[:2]==['deployment','start']:
  assert state['released'] and state['running']; state['app']=True
 save()
elif tool=='curl':
 assert state['app'] and state['released']
elif tool=='docker':
 if a[:2]==['volume','inspect']:
  n=a[-1]; print(json.dumps(dict(Name=n,Driver='local',Options={},Labels=state['labels'][n])))
 elif a[:2]==['volume','create']:
  n=a[-1]; vol(n).mkdir(); labels={}
  for i,x in enumerate(a[:-1]):
   if x=='--label':
    k,v=a[i+1].split('=',1); labels[k]=v
  state['labels'][n]=labels; save(); print(n)
 elif a[:2]==['volume','rm']:
  assert not state['running']; n=a[-1]; shutil.rmtree(vol(n)); del state['labels'][n]; save()
 elif a[0]=='ps': print('' if state['removed'] else 'engine')
 elif a[0]=='inspect':
  if 'Health' in a[2]: print('healthy' if state['running'] and not state.get('unhealthy') else 'unhealthy')
  else: print(str(state['running']).lower())
 elif a[0]=='stop': state['running']=False; save()
 elif a[0]=='rm':
  assert not state['running']; state['removed']=True; save()
 elif a[0]=='run':
  mounts=[a[i+1].split(':')[0] for i,x in enumerate(a[:-1]) if x=='-v']
  script=a[a.index("-ec")+1]
  if 'df -Pk' in script: print(0 if state.get('no_space') else 1000000)
  elif 'cp -a' in script:
   assert not state['running'] and state['removed']
   shutil.copytree(vol(mounts[0]),vol(mounts[1]),dirs_exist_ok=True)
   if state.get('bad_copy'): (vol(mounts[1])/'extra').write_text('bad')
   if state.get('flipped_byte'): (vol(mounts[1])/'data').write_bytes(b'\xff'+(vol(mounts[1])/'data').read_bytes()[1:])
  elif 'find .' in script:
   files=sorted(p for p in vol(mounts[0]).rglob('*') if p.is_file())
   print(len(files)); print(sum(p.stat().st_size for p in files))
   import hashlib; print(hashlib.sha256(b''.join(str(p.relative_to(vol(mounts[0]))).encode()+p.read_bytes() for p in files)).hexdigest()+'  -')
  elif 'du -sk' in script: print(10)
  else: raise Exception(a)
 else: raise Exception(a)
else: raise Exception(tool)
'''


def fixture(root, builtin=False):
    root=Path(root)
    (root/'bin').mkdir()
    (root/'volumes'/'pg').mkdir(parents=True)
    (root/'volumes'/'pg'/'PG_VERSION').write_text('17\n')
    (root/'volumes'/'pg'/'data').write_bytes(bytes(range(256))*20)
    for tool in ['docker','apptown','psql','curl']:
        p=root/'bin'/tool
        p.write_text(MOCK)
        p.chmod(0o755)
    (root/'calls').write_text('')
    (root/'state').write_text(json.dumps(dict(running=not builtin,app=not builtin,removed=False,labels={'pg':{'apptown.instance':'ours','apptown.owner':'engine','custom':'a value with $ and spaces'}})))
    if builtin:
        data=root/'data'
        (data/'pgdata').mkdir(parents=True)
        (data/'db.env').write_text('APPTOWN_DB_CONTAINER=engine\n')
        (data/'pgdata'/'.apptown-docker-volume').write_text(json.dumps(dict(version=1,instance='ours',volume='pg',createdAt='2026-10-27T01:00:00Z')))
    return dict(os.environ, PATH=str(root/'bin')+os.pathsep+os.environ['PATH'],LABEL_FIXTURE=str(root))


def run(root, env, builtin=False):
    return subprocess.run(['sh',str(SCRIPT)]+(['--builtin',str(Path(root)/'data')] if builtin else ['shop','main']),env=env,capture_output=True,text=True)


class CopyVolumes(unittest.TestCase):
    def test_deployment_stops_copies_binds_releases_then_starts(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); env=fixture(root)
            result=run(root,env)
            self.assertEqual(result.returncode,0,result.stdout+result.stderr)
            state=json.loads((root/'state').read_text())
            self.assertTrue(state['app'] and state['released'] and state['running'])
            identity=state['labels']['pg']['apptown.volume']
            self.assertEqual(identity[14],'7')
            self.assertEqual(state['bound'],identity)
            self.assertEqual(state['labels']['pg']['custom'],'a value with $ and spaces')
            copies=[p for p in (root/'volumes').iterdir() if p.name!='pg']
            self.assertEqual(len(copies),1)
            self.assertEqual((copies[0]/'data').read_bytes(),(root/'volumes'/'pg'/'data').read_bytes())
            self.assertIn('cannot make its normal pre-release copy',result.stdout)
            calls=(root/'calls').read_text()
            # Labelled volumes are skipped on another invocation.
            self.assertEqual(run(root,env).returncode,0)
            self.assertNotIn('"stop"',(root/'calls').read_text()[len(calls):])

    def test_failed_copy_keeps_original_and_insufficient_space_never_stops_engine(self):
        for failure in ['bad_copy','flipped_byte','no_space','no_owner']:
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp); env=fixture(root)
                state=json.loads((root/'state').read_text()); state[failure]=True
                if failure=='no_owner': del state['labels']['pg']['apptown.owner']
                (root/'state').write_text(json.dumps(state))
                original=(root/'volumes'/'pg'/'data').read_bytes()
                result=run(root,env)
                self.assertNotEqual(result.returncode,0)
                self.assertEqual((root/'volumes'/'pg'/'data').read_bytes(),original)
                state=json.loads((root/'state').read_text())
                self.assertNotIn('apptown.volume',state['labels']['pg'])
                if failure in ('no_space','no_owner'): self.assertTrue(state['running'])

    # A run that stopped after removing the engine can be run again: nothing
    # mounts the volume, so there is nothing to stop.
    def test_rerun_after_engine_removed_completes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); env=fixture(root)
            state=json.loads((root/'state').read_text()); state.update(running=False,removed=True)
            (root/'state').write_text(json.dumps(state))
            result=run(root,env)
            self.assertEqual(result.returncode,0,result.stdout+result.stderr)
            state=json.loads((root/'state').read_text())
            self.assertEqual(state['bound'],state['labels']['pg']['apptown.volume'])
            self.assertTrue(state['app'] and state['running'])

    # A labelled volume whose binding was never set is not reported as done.
    def test_labelled_volume_with_unset_binding_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); env=fixture(root)
            state=json.loads((root/'state').read_text()); state['labels']['pg']['apptown.volume']='0190'
            (root/'state').write_text(json.dumps(state))
            result=run(root,env)
            self.assertNotEqual(result.returncode,0)
            self.assertIn('set the binding',result.stderr)
            self.assertTrue(json.loads((root/'state').read_text())['running'])

    def test_pending_release_or_unhealthy_engine_keeps_app_stopped(self):
        for failure in ['pending', 'unhealthy']:
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as tmp:
                root=Path(tmp); env=fixture(root)
                state=json.loads((root/'state').read_text()); state[failure]=True
                (root/'state').write_text(json.dumps(state))
                result=run(root,env)
                self.assertNotEqual(result.returncode,0)
                self.assertFalse(json.loads((root/'state').read_text())['app'])

    def test_builtin_keeps_old_receipt_and_copies_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); env=fixture(root,True)
            result=run(root,env,True)
            self.assertEqual(result.returncode,0,result.stdout+result.stderr)
            receipt=root/'data'/'pgdata'/'.apptown-docker-volume'
            old=json.loads(Path(str(receipt)+'.version-1').read_text())
            new=json.loads(receipt.read_text())
            state=json.loads((root/'state').read_text())
            self.assertEqual(old['version'],1)
            self.assertEqual(new,dict(version=2,instance='ours',volume='pg',volumeID=state['labels']['pg']['apptown.volume']))
            self.assertFalse(state['running'])


if __name__=='__main__':
    unittest.main()

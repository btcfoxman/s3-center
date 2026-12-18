"""Add one prefix-scoped client to the deployed service, preserving its image."""
import base64,copy,hashlib,json,os,pathlib,subprocess,time
import yaml


def main():
    token=os.environ['S3_CENTER_TOKEN_PRINT3D']
    if len(token)<32:raise RuntimeError('client token is missing')
    private=pathlib.Path(os.environ['RUNNER_TEMP'])/'s3-print3d-ssh'
    private.mkdir(mode=0o700,exist_ok=True)
    key=private/'key';key.write_text(os.environ['DEPLOY_SSH_KEY']);key.chmod(0o600)
    host=os.environ['DEPLOY_HOST'];port=os.environ.get('DEPLOY_PORT') or '22'
    scan=subprocess.run(['ssh-keyscan','-p',port,'-H',host],capture_output=True,timeout=30,check=True)
    known=private/'known_hosts';known.write_bytes(scan.stdout)
    ssh=['ssh','-i',str(key),'-p',port,'-o','BatchMode=yes','-o','StrictHostKeyChecking=yes',
         '-o','UserKnownHostsFile='+str(known),os.environ['DEPLOY_USER']+'@'+host,'python3','-']
    root=os.environ['DEPLOY_PATH'];encoded=base64.b64encode(root.encode()).decode()
    def remote(source,timeout=45):
        proc=subprocess.run(ssh,input=source.encode(),capture_output=True,timeout=timeout)
        if proc.returncode:
            raise RuntimeError('remote configuration operation failed, status '+str(proc.returncode))
        return json.loads(proc.stdout)
    try:
        state=remote("import base64,hashlib,json,pathlib,subprocess\nr=pathlib.Path(base64.b64decode('"+encoded+"').decode()).resolve()\nassert r.is_absolute() and str(r)!='/'\ncid=subprocess.check_output(['docker','compose','--env-file','.env','--env-file','.image.env','ps','-q','-a','app'],cwd=r,text=True).strip()\ni=json.loads(subprocess.check_output(['docker','inspect',cid]))[0]\nprint(json.dumps({'config':(r/'config.yaml').read_text(),'env_sha':hashlib.sha256((r/'.env').read_bytes()).hexdigest(),'image':i['Image'],'running':i['State']['Running']}))")
        config=yaml.safe_load(state['config']);original=copy.deepcopy(config)
        tokens=config['direct_upload'].setdefault('tokens',[])
        template=pathlib.Path('deploy/production/config.yaml').read_text()
        entry=next(item for item in yaml.safe_load(template)['direct_upload']['tokens'] if item['name']=='ai-print3d')
        assert entry['prefixes']==['ai-print3d/'] and entry['buckets']==['assets']
        assert set(entry['scopes'])=={'uploads:write','uploads:read','objects:read','objects:delete'}
        existing=next((x for x in tokens if x.get('name')=='ai-print3d'),None)
        config_text=state['config']
        if existing is not None:
            assert existing==entry
        else:
            tokens.append(entry)
            marker='  tokens:\n'
            at=config_text.index(marker,config_text.index('direct_upload:'))+len(marker)
            addition=template[template.index('    - name: ai-print3d'):template.index('    - name: lib2api')]
            config_text=config_text[:at]+addition+config_text[at:]
            verified=yaml.safe_load(config_text)
            assert sorted(verified['direct_upload']['tokens'],key=lambda x:x['name'])==sorted(tokens,key=lambda x:x['name'])
            verified['direct_upload']['tokens']=original['direct_upload']['tokens']
            assert verified==original
        payload={'root':root,'old_config_sha':hashlib.sha256(state['config'].encode()).hexdigest(),
                 'old_env_sha':state['env_sha'],'image':state['image'],
                 'config':config_text,'token':token}
        data=base64.b64encode(json.dumps(payload).encode()).decode()
        script=r'''import base64,hashlib,json,pathlib,subprocess,time,urllib.request
v=json.loads(base64.b64decode('PAYLOAD'));root=pathlib.Path(v['root']).resolve()
assert root.is_absolute() and str(root)!='/'
sha=lambda p:hashlib.sha256(p.read_bytes()).hexdigest()
assert sha(root/'config.yaml')==v['old_config_sha'] and sha(root/'.env')==v['old_env_sha']
env=(root/'.env').read_text()
matches=[x for x in env.splitlines() if x.startswith('S3_CENTER_TOKEN_PRINT3D=')]
entry='S3_CENTER_TOKEN_PRINT3D='+v['token']
if matches:assert matches==[entry]
else:env=env.rstrip()+'\n'+entry+'\n'
backup=root/'.client-backups'/('ai-print3d-'+str(time.time_ns()));backup.mkdir(parents=True,mode=0o700)
for name in ('config.yaml','.env'):
 p=backup/name;p.write_bytes((root/name).read_bytes());p.chmod(0o600)
compose=['docker','compose','--env-file','.env','--env-file','.image.env']
def cmd(args):return subprocess.check_output(args,cwd=root,stderr=subprocess.PIPE,text=True)
def apply():cmd([*compose,'up','-d','--no-build','--pull','never','--no-deps','--force-recreate','app'])
opener=urllib.request.build_opener(urllib.request.ProxyHandler({}))
try:
 for name,value in [('config.yaml',v['config']),('.env',env)]:
  p=root/name;p.write_text(value);p.chmod(0o644 if name=='config.yaml' else 0o600)
 apply()
 for attempt in range(45):
  try:
   response=opener.open('http://127.0.0.1:48080/health/ready',timeout=3)
   if response.status==200:break
  except Exception:pass
  time.sleep(2)
 else:raise RuntimeError('health check failed')
 cid=cmd([*compose,'ps','-q','app']).strip();info=json.loads(cmd(['docker','inspect',cid]))[0]
 assert info['Image']==v['image'],'deployed image changed'
 print(json.dumps({'configured':True,'client':'ai-print3d','prefixes':['ai-print3d/'],'image_preserved':True,'healthy':True}))
except BaseException:
 for name in ('config.yaml','.env'):
  p=root/name;p.write_bytes((backup/name).read_bytes());p.chmod(0o644 if name=='config.yaml' else 0o600)
 apply()
 raise
'''.replace('PAYLOAD',data)
        result=remote(script,180)
        print(json.dumps(result))
    finally:
        key.unlink(missing_ok=True)


if __name__=='__main__':main()

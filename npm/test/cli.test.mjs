// node --test npm/test/  (not shipped in the package)
import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync,writeFileSync,mkdtempSync,mkdirSync,cpSync,copyFileSync,existsSync,rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {createServer} from 'node:http';
import {spawn,spawnSync} from 'node:child_process';
import {fileURLToPath} from 'node:url';
import {setEnv,embedBlock,setEmbed,composeArgs,projectOf,PROJECT_RE,instanceOf} from '../bin/heurchain.mjs';

const yaml=readFileSync(new URL('../../deploy/broker.yaml',import.meta.url),'utf8');

test('setEnv replaces, uncomments or appends', () => {
  assert.equal(setEnv('A=1\n# B=2\n','B','3'),'A=1\nB=3\n');
  assert.equal(setEnv('A=1\n','A','2'),'A=2\n');
  assert.equal(setEnv('A=1','C','x'),'A=1\nC=x\n');
  assert.equal(setEnv('# note\r\nA=1\r\n','A','2'),'# note\r\nA=2\r\n','CRLF files keep their lines');
});

test('embed block swaps only the embed: section of the shipped broker.yaml', () => {
  for(const [kind,opts] of [['host-ollama',{ollamaUrl:'http://host.docker.internal:11434'}],['openai',{url:'http://emb:8090/v1/embeddings',model:'BAAI/bge-base-en-v1.5'}],['bundled',{}]]){
    const out=setEmbed(yaml,embedBlock(kind,opts));
    const before=yaml.replace(/\r\n/g,'\n').split('\n').filter(l=>!/^embed:|^  (provider|ollama_url|ollama_model|openai_url|openai_model):/.test(l));
    const after=out.split('\n').filter(l=>!/^embed:|^  (provider|ollama_url|ollama_model|openai_url|openai_model):/.test(l));
    assert.deepEqual(after,before,kind+': everything outside embed: is unchanged');
    assert.equal((out.match(/^embed:/gm)||[]).length,1);
  }
  const o=setEmbed(yaml,embedBlock('openai',{url:'http://e/v1/embeddings',model:'m'}));
  assert.match(o,/provider: openai\n  ollama_url: ""\n  openai_url: "http:\/\/e\/v1\/embeddings"\n  openai_model: "m"/);
  assert.equal(setEmbed(yaml,embedBlock('bundled')),yaml.replace(/\r\n/g,'\n'),'bundled restores the shipped block exactly');
});

// Compose project isolation. A minimal unpacked package (bin, package.json, LICENSE,
// deploy) in a temp directory stands in for the published one; init copies from it.
const repo=fileURLToPath(new URL('../../',import.meta.url));
function fixture(t){
  const root=mkdtempSync(join(tmpdir(),'hc-cli-'));
  t.after(()=>rmSync(root,{recursive:true,force:true}));
  const pkg=join(root,'pkg');
  mkdirSync(join(pkg,'bin'),{recursive:true});
  copyFileSync(join(repo,'npm','bin','heurchain.mjs'),join(pkg,'bin','heurchain.mjs'));
  for(const f of ['package.json','LICENSE'])copyFileSync(join(repo,'npm',f),join(pkg,f));
  cpSync(join(repo,'deploy'),join(pkg,'deploy'),{recursive:true,filter:p=>!/[\\/]\.env$/.test(p)});
  const cli=(...args)=>spawnSync(process.execPath,[join(pkg,'bin','heurchain.mjs'),...args],{cwd:root,encoding:'utf8'});
  // Asynchronous, so a fake broker in this process can answer.
  const cliAsync=(...args)=>new Promise((done,reject)=>{
    const p=spawn(process.execPath,[join(pkg,'bin','heurchain.mjs'),...args],{cwd:root}),out={stdout:'',stderr:''};
    for(const k of ['stdout','stderr'])p[k].on('data',d=>out[k]+=d);
    p.on('error',reject);p.on('close',status=>done({status,...out}));
  });
  return {root,cli,cliAsync};
}
const envOf=dir=>Object.fromEntries(readFileSync(join(dir,'deploy','.env'),'utf8').split(/\r?\n/).filter(l=>/^[A-Z_][A-Z0-9_]*=/.test(l)).map(l=>[l.slice(0,l.indexOf('=')),l.slice(l.indexOf('=')+1)]));

test('Compose arguments are unchanged without a project and carry -p with one', () => {
  const file=join('srv','deploy','compose.yaml');
  assert.deepEqual(composeArgs('srv',{HEURCHAIN_PORT:'18080'}),['-f',file]);
  assert.deepEqual(composeArgs('srv',{HEURCHAIN_PROJECT:''}),['-f',file]);
  assert.deepEqual(composeArgs('srv',{HEURCHAIN_PROJECT:'hc-b'}),['-f',file,'-p','hc-b']);
  assert.equal(projectOf({}),'heurchain');
  assert.equal(projectOf({HEURCHAIN_PROJECT:'hc-b'}),'hc-b');
  for(const ok of ['heurchain','hc-b','hc_2','2nd'])assert.ok(PROJECT_RE.test(ok),ok);
  for(const bad of ['','HC','-hc','_hc','hc b','hc.b','hc/b'])assert.ok(!PROJECT_RE.test(bad),bad);
});

test('init --project names a new stack and never renames an existing one', t => {
  const {root,cli}=fixture(t),old=join(root,'old'),b=join(root,'b');
  let r=cli('init',old);
  assert.equal(r.status,0,r.stderr);
  assert.equal(envOf(old).HEURCHAIN_PROJECT,undefined,'a default install writes no project');
  assert.match(r.stdout,/Compose project: heurchain\n/);
  r=cli('init',b,'--project','hc-b','--port','18081');
  assert.equal(r.status,0,r.stderr);
  assert.equal(envOf(b).HEURCHAIN_PROJECT,'hc-b');
  assert.equal(envOf(b).HEURCHAIN_PORT,'18081');
  assert.match(r.stdout,/Compose project: hc-b\n/);

  // Refused before anything is copied: the stack files and deploy/.env stay as they were.
  const envBefore=readFileSync(join(old,'deploy','.env'));
  writeFileSync(join(old,'deploy','compose.yaml'),'# marker\n');
  r=cli('init',old,'--project','hc-renamed');
  assert.equal(r.status,1);
  assert.match(r.stderr,/already uses Compose project "heurchain"/);
  assert.equal(readFileSync(join(old,'deploy','compose.yaml'),'utf8'),'# marker\n');
  assert.deepEqual(readFileSync(join(old,'deploy','.env')),envBefore);
  r=cli('init',b,'--project','heurchain');
  assert.equal(r.status,1);
  assert.match(r.stderr,/already uses Compose project "hc-b"/);

  // An upgrade without --project, or with the same name, keeps the project.
  assert.equal(cli('init',old).status,0);
  assert.equal(envOf(old).HEURCHAIN_PROJECT,undefined);
  assert.equal(cli('init',old,'--project','heurchain').status,0);
  assert.equal(envOf(old).HEURCHAIN_PROJECT,undefined);
  assert.equal(cli('init',b,'--project','hc-b').status,0);
  assert.equal(envOf(b).HEURCHAIN_PROJECT,'hc-b');

  r=cli('init',join(root,'bad'),'--project','Bad.Name');
  assert.equal(r.status,1);
  assert.match(r.stderr,/--project must be/);
  assert.ok(!existsSync(join(root,'bad')));
});

test('instanceOf reads the value as Compose passes it to the broker', () => {
  for(const [raw,want] of [['hc-1','hc-1'],['"my box"','my box'],["'hc-1' # note",'hc-1'],['hc-1 # note','hc-1'],['hc#1','hc#1'],['# note','unconfigured'],['',"unconfigured"],[undefined,'unconfigured']])
    assert.equal(instanceOf({HEURCHAIN_INSTANCE_ID:raw}),want,String(raw));
});

test('init gives each new install its own instance ID and keeps it on upgrade', t => {
  const {root,cli}=fixture(t),a=join(root,'a'),b=join(root,'b');
  for(const d of [a,b])assert.equal(cli('init',d).status,0);
  const id=envOf(a).HEURCHAIN_INSTANCE_ID;
  assert.match(id,/^hc-[0-9a-f]{16}$/);
  assert.notEqual(envOf(b).HEURCHAIN_INSTANCE_ID,id);
  assert.equal(cli('init',a).status,0);
  assert.equal(envOf(a).HEURCHAIN_INSTANCE_ID,id);
});

test('tenant sends the admin password only to the broker of this install', async t => {
  const {root,cli,cliAsync}=fixture(t),dir=join(root,'srv');
  let health,seen=[];
  const broker=createServer((req,res)=>{
    seen.push({url:req.url,auth:req.headers.authorization});
    if(req.url==='/health'){const {status=200,headers={},body}=health;res.writeHead(status,headers);return res.end(body);}
    res.setHeader('Content-Type','application/json');
    res.end(JSON.stringify({tenant_id:'t-synthetic',api_key:'key-synthetic'}));
  });
  await new Promise(r=>broker.listen(0,'127.0.0.1',r));
  t.after(()=>broker.close());
  assert.equal(cli('init',dir,'--port',String(broker.address().port)).status,0);
  const envFile=join(dir,'deploy','.env'),own=envOf(dir);
  const reports=instance_id=>({body:JSON.stringify({status:'ok',instance_id})});
  const tenant=async reply=>{health=reply;seen=[];return cliAsync('tenant',dir,'--name','N','--email','e@example.test','--json');};
  const refused=(r,label)=>{
    assert.equal(r.status,1,label);
    assert.match(r.stderr,/admin password was not sent/,label);
    assert.ok(!(r.stdout+r.stderr).includes(own.ADMIN_PASS),label);
    assert.deepEqual(seen,[{url:'/health',auth:undefined}],label+': one request, no credentials');
  };
  const created=r=>{
    assert.equal(r.status,0,r.stderr);
    assert.deepEqual(JSON.parse(r.stdout),{tenant_id:'t-synthetic',api_key:'key-synthetic'});
    assert.deepEqual(seen,[{url:'/health',auth:undefined},{url:'/admin/tenants',auth:'Basic '+Buffer.from(`${own.ADMIN_USER}:${own.ADMIN_PASS}`).toString('base64')}]);
  };

  refused(await tenant(reports('hc-another')),'another install');
  refused(await tenant(reports('self-hosted')),'an older install on the port');
  refused(await tenant({body:'{"status":"ok"}'}),'no instance ID');
  refused(await tenant({body:'<html>'}),'not a broker');
  let r=await tenant({status:302,headers:{Location:'/elsewhere'}});
  assert.equal(r.status,1);
  assert.deepEqual(seen,[{url:'/health',auth:undefined}],'a redirect is not followed');

  r=await tenant(reports(own.HEURCHAIN_INSTANCE_ID));
  created(r);
  assert.equal(r.stderr,'');

  // An install from before unique IDs keeps working, with a warning on stderr only.
  writeFileSync(envFile,setEnv(readFileSync(envFile,'utf8'),'HEURCHAIN_INSTANCE_ID','self-hosted'));
  r=await tenant(reports('self-hosted'));
  created(r);
  assert.match(r.stderr,/warning: this install has no instance ID of its own/);
  refused(await tenant(reports('hc-another')),'a newer install on the port');
});

// Resolves the stacks with `docker compose config` only (no containers, images or volumes).
const hasCompose=spawnSync('docker',['compose','version'],{encoding:'utf8'}).status===0;
test('separate installs resolve to separate Compose projects; a default install is unchanged', {skip:!hasCompose&&'docker compose not available'}, t => {
  const {root,cli}=fixture(t),old=join(root,'old'),a=join(root,'a'),b=join(root,'b');
  assert.equal(cli('init',old).status,0);
  assert.equal(cli('init',a,'--project','hc-a','--port','18080').status,0);
  assert.equal(cli('init',b,'--project','hc-b','--port','18081').status,0);
  const config=(dir,args,env={})=>{
    const r=spawnSync('docker',['compose',...args,'config','--format','json'],{cwd:dir,encoding:'utf8',env:{...process.env,COMPOSE_PROJECT_NAME:'',...env}});
    assert.equal(r.status,0,r.stderr);
    return JSON.parse(r.stdout);
  };
  const view=j=>({name:j.name,volumes:Object.values(j.volumes).map(v=>v.name).sort(),port:j.services.broker.ports[0].published});
  const [vo,va,vb]=[old,a,b].map(d=>view(config(d,composeArgs(d,envOf(d)))));
  assert.deepEqual(vo,{name:'heurchain',volumes:['heurchain_broker-data','heurchain_ollama-data','heurchain_qdrant-data','heurchain_redis-data'],port:'8080'});
  assert.deepEqual(va,{name:'hc-a',volumes:['hc-a_broker-data','hc-a_ollama-data','hc-a_qdrant-data','hc-a_redis-data'],port:'18080'});
  assert.equal(vb.name,'hc-b');
  assert.equal(vb.port,'18081');
  assert.ok(!vb.volumes.some(v=>va.volumes.includes(v)||vo.volumes.includes(v)),'no shared volumes');

  // Plain `docker compose -f deploy/compose.yaml` (the documented manual commands) agrees with the CLI.
  assert.equal(config(b,['-f',join(b,'deploy','compose.yaml')]).name,'hc-b');
  // A COMPOSE_PROJECT_NAME left in the shell does not redirect a named stack's CLI commands.
  assert.equal(config(b,composeArgs(b,envOf(b)),{COMPOSE_PROJECT_NAME:'heurchain'}).name,'hc-b');

  // A default install resolves exactly as with the previous hard-coded `name: heurchain`.
  const file=join(old,'deploy','compose.yaml'),legacy=join(old,'deploy','compose.legacy.yaml');
  const text=readFileSync(file,'utf8');
  assert.match(text,/^name: \$\{HEURCHAIN_PROJECT:-heurchain\}$/m);
  writeFileSync(legacy,text.replace(/^name: .*$/m,'name: heurchain'));
  assert.deepEqual(config(old,['-f',file]),config(old,['-f',legacy]));
});

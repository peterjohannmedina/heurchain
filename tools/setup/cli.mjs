#!/usr/bin/env node
// One local flow for a self-hosted HeurChain broker: MCP entry, heurchain-memory
// skill and, where the client has a qualified contract, automatic recall.
// Node built-ins only. Dry run unless --apply. See docs/agent-setup.md.
import {mkdir,open,readFile,unlink} from 'node:fs/promises';
import {join} from 'node:path';
import os from 'node:os';
import {rollback} from './configure.mjs';
import {CLIENTS,installPieces,removePieces,clientState,locations} from './install.mjs';
import {detect,recallDefault,runtimeOf,serverFor,registerMcp,removeMcp,QUALIFIED,NAMES,MCP_NAME} from './clients.mjs';
import {storedKey} from './mcp-bridge.mjs';
import {persistKey,removeKey,hasKey,variableFor,connectionReference,connectionReferences,KEY,STAGED} from './credentials.mjs';

export const SETUP_VERSION='0.2.0-oss.1';
const help=`HeurChain self-hosted agent setup ${SETUP_VERSION} (Node 20 or later)

  node tools/setup/cli.mjs connect --client claude|codex|copilot|antigravity|muse
        --tenant TENANT_ID [--url http://127.0.0.1:8080] [--key-stdin]
        [--recall-hook|--no-recall-hook] [--memory-rules] [--no-skill]
        [--client-version V] [--apply]
      Verifies the broker and key (health, MCP initialize, tools/list; no writes),
      stores the key for this client, adds the MCP entry, installs the skill and,
      for qualified client builds, registers the automatic recall hook.
      The key comes from HEURCHAIN_API_KEY or, with --key-stdin, one line on stdin.
      A repeat run reuses the stored key. Without --apply only the plan is shown.
  node tools/setup/cli.mjs uninstall --client claude|codex|copilot|antigravity|muse [--keep-key] [--apply]
  node tools/setup/cli.mjs status --client claude|codex|copilot|antigravity|muse
  node tools/setup/cli.mjs rollback --file FILE --backup BACKUP
  node tools/setup/cli.mjs --version

Automatic recall is ON by default only for client builds qualified against this
broker build (${Object.entries(QUALIFIED).map(([c,l])=>NAMES[c]+' '+l.map(q=>q.version+' on '+q.runtimes.join('/')).join(', ')).join('; ')}).
Off switches: --no-recall-hook (also unregisters an earlier hook), "enabled": false in
the client state file, or HEURCHAIN_RECALL_HOOK=off in the client's environment.
Review the hook in the client's /hooks; Codex runs it only after you trust it there.
`;
export const disclosure='Automatic recall: before a prompt that looks like it depends on earlier work, a local hook sends up to 300 characters of the prompt (obvious secrets removed) to heurchain_search on your broker and adds up to 3 matching excerpts, labelled as hook-initiated, to that prompt. Self-contained prompts are not sent.';

function fail(code,message){const e=new Error(message);e.safeCode=code;throw e;}
const FLAGS=['--apply','--key-stdin','--recall-hook','--no-recall-hook','--memory-rules','--no-skill','--keep-key'];
const VALUES=['--client','--tenant','--url','--client-version','--file','--backup'];
const ALLOWED={connect:['--client','--tenant','--url','--key-stdin','--recall-hook','--no-recall-hook','--memory-rules','--no-skill','--client-version','--apply'],uninstall:['--client','--keep-key','--apply'],status:['--client'],rollback:['--file','--backup']};
export function parse(args){
  const command=args[0],options={};
  for(let i=1;i<args.length;i++){
    const name=args[i];
    if(![...FLAGS,...VALUES].includes(name)||Object.hasOwn(options,name))fail('E_ARGUMENTS','Unknown or duplicate option: '+name);
    if(FLAGS.includes(name)){options[name]=true;continue;}
    if(args[i+1]===undefined||args[i+1].startsWith('--'))fail('E_ARGUMENTS','Missing value for '+name);
    options[name]=args[++i];
  }
  if(!ALLOWED[command])fail('E_ARGUMENTS','Unknown command. Run with --help.');
  const bad=Object.keys(options).find(k=>!ALLOWED[command].includes(k));if(bad)fail('E_ARGUMENTS',bad+' is not an option of '+command);
  if(options['--client']!==undefined&&!CLIENTS.includes(options['--client']))fail('E_ARGUMENTS','--client must be claude, codex, copilot, antigravity or muse. See docs/agent-setup.md.');
  if(options['--recall-hook']&&options['--no-recall-hook'])fail('E_ARGUMENTS','Choose --recall-hook or --no-recall-hook, not both.');
  if(options['--memory-rules']&&options['--client']!=='antigravity')fail('E_ARGUMENTS','--memory-rules is offered only for Antigravity, which has no qualified recall hook.');
  if(options['--recall-hook']&&options['--client']==='copilot')fail('E_ARGUMENTS','Copilot setup supports MCP and the memory skill. Automatic recall is unavailable.');
  if(options['--recall-hook']&&options['--client']==='antigravity')fail('E_ARGUMENTS','Antigravity has no qualified recall hook; use --memory-rules.');
  if(options['--client-version']!==undefined&&!/^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.]+)?$/.test(options['--client-version']))fail('E_ARGUMENTS','Client version must look like 2.1.329 or 0.170.0.');
  if(options['--tenant']!==undefined&&!/^[A-Za-z0-9-]{8,64}$/.test(options['--tenant']))fail('E_ARGUMENTS','Tenant ID must be the tenant_id returned by POST /admin/tenants.');
  return {command,options};
}

export function endpointFor(base){
  let url;try{url=new URL(base);}catch{fail('E_ARGUMENTS','--url must be the broker base URL, for example http://127.0.0.1:8080');}
  if(!/^https?:$/.test(url.protocol)||url.username||url.password||url.search||url.hash)fail('E_ARGUMENTS','--url must be a plain http(s) base URL without credentials or query.');
  const loopback=['127.0.0.1','localhost','[::1]'].includes(url.hostname);
  if(url.protocol==='http:'&&!loopback)fail('E_ARGUMENTS','Use https for a broker that is not on this machine (docs/install.md#exposing-it-beyond-localhost).');
  return {base:url.origin,endpoint:url.origin+'/mcp/sse'};
}

// Read-only checks before anything changes: the broker answers, the key and
// tenant are accepted, and the tools setup relies on are exposed.
export async function preflight({base,endpoint,tenantId,key,fetchImpl=fetch}){
  const health=await fetchImpl(base+'/health',{redirect:'error',signal:AbortSignal.timeout(5000)}).then(async r=>({status:r.status,body:await r.json().catch(()=>({}))})).catch(e=>({status:0,error:e.message}));
  if(health.status!==200)fail('E_BROKER','The broker did not answer GET /health at '+base+'.');
  const headers={'Content-Type':'application/json','Accept':'application/json, text/event-stream','X-HeurChain-API-Key':key,'X-HeurChain-Tenant':tenantId};
  const rpc=async(id,method,params)=>{
    const r=await fetchImpl(endpoint,{method:'POST',redirect:'error',headers,body:JSON.stringify({jsonrpc:'2.0',id,method,params}),signal:AbortSignal.timeout(10000)});
    const text=await r.text();
    if(r.status===401||r.status===403)fail('E_AUTH','The broker refused this key and tenant (HTTP '+r.status+'). Check the tenant ID and key; nothing was changed.');
    if(!r.ok)fail('E_BROKER','MCP '+method+' answered HTTP '+r.status+'.');
    const data=/text\/event-stream/.test(r.headers.get('content-type')||'')?text.split(/\r?\n/).filter(l=>l.startsWith('data:')).map(l=>l.slice(5).trim()).pop():text;
    const j=JSON.parse(data);if(j.error)fail('E_BROKER','MCP '+method+' failed: '+String(j.error.message).slice(0,120));return j.result;
  };
  const init=await rpc(1,'initialize',{protocolVersion:'2025-06-18',capabilities:{},clientInfo:{name:'heurchain-setup',version:SETUP_VERSION}});
  const tools=((await rpc(2,'tools/list',{}))?.tools||[]).map(t=>t.name);
  for(const needed of ['heurchain_search','heurchain_store'])if(!tools.includes(needed))fail('E_BROKER','The broker does not expose '+needed+'.');
  return {health:{version:health.body.version||null,instance:health.body.instance_id||health.body.instance||null},server:init?.serverInfo||null,protocol:init?.protocolVersion||null,tools:tools.length,tool_names:tools};
}

async function readKey(options,env){
  if(options['--key-stdin']){let raw='';for await(const c of process.stdin){raw+=c;if(raw.length>4096)break;}return raw.split(/\r?\n/)[0].trim();}
  return String(env.HEURCHAIN_API_KEY||'').trim();
}

export function recallChoice(client,version,runtime,options,prior){
  const fallback=recallDefault(client,version,runtime);
  if(client==='copilot'||client==='antigravity')return {...fallback,source:'default'};
  const preference=options['--no-recall-hook']?'opt-out':options['--recall-hook']?'opt-in':prior;
  if(preference==='opt-out')return {enabled:false,source:preference,reason:'Automatic recall is explicitly disabled.'};
  if(preference==='opt-in')return {enabled:true,source:preference,reason:'Automatic recall is explicitly enabled.'};
  return {...fallback,source:'default'};
}

async function readClientState(where){
  for(const file of [where.stateFile,where.legacyStateFile].filter(Boolean)){
    try{return JSON.parse(await readFile(file,'utf8'));}
    catch(error){if(error.code!=='ENOENT')throw error;}
  }
  return null;
}

async function withClientLock(where,operation){
  await mkdir(where.dir,{recursive:true,mode:0o700});
  const file=join(where.dir,'.connect.lock');
  const handle=await open(file,'wx',0o600).catch(error=>{
    if(error.code==='EEXIST')throw Error('Another setup run holds '+file+'.');
    throw error;
  });
  try{return await operation();}
  finally{
    try{await handle.close();await unlink(file);}
    catch{process.emitWarning('Could not remove setup lock '+file);}
  }
}

// keyStore: injectable for tools/setup/native-check.mjs, which keeps its
// synthetic key in the disposable profile instead of the user environment.
export async function main(argv,{env=process.env,home=os.homedir(),platform=process.platform,node=process.execPath,out=console.log,keyStore={persistKey,removeKey,hasKey},fetchImpl=fetch,register=registerMcp,runImpl}={}){
  const {persistKey:persist,removeKey:unstore,hasKey:has}=keyStore;
  if(!argv.length||['--help','-h'].includes(argv[0])){out(help);return;}
  if(argv[0]==='--version'){out(SETUP_VERSION);return;}
  if(Number(process.versions.node.split('.')[0])<20)fail('E_NODE_VERSION','Node 20 or later is required.');
  const {command,options}=parse(argv),client=options['--client'],runtime=runtimeOf({platform,env});
  if(command==='rollback'){if(!options['--file']||!options['--backup'])fail('E_ARGUMENTS','--file and --backup are required.');out(JSON.stringify(await rollback(options['--file'],options['--backup'])));return;}
  if(!client)fail('E_ARGUMENTS','--client is required.');
  if(runtime==='unsupported')fail('E_UNSUPPORTED','This operating system is not supported.');
  const where=locations(client,{home,env});
  const apply=options['--apply']===true;
  const execute=()=>runClient({command,options,client,runtime,where,apply,home,env,node,platform,out,persist,unstore,has,
    lookup:keyStore.readKey||storedKey,fetchImpl,register,runImpl});
  return apply?withClientLock(where,execute):execute();
}

async function runClient({command,options,client,runtime,where,apply,home,env,node,platform,out,persist,unstore,has,lookup,fetchImpl,register,runImpl}){
  const legacy=variableFor(client),prior=await readClientState(where);
  const priorRef=prior?.variable;
  const variableBelongsToClient=priorRef===legacy||(STAGED.test(priorRef)&&priorRef.startsWith(legacy+'_'));
  const priorVariable=variableBelongsToClient?priorRef:null;
  if(command==='status'){
    let hooks='';try{if(where.hooksFile)hooks=await readFile(where.hooksFile,'utf8');}catch{}
    const detected=await detect(client,{env,runImpl});
    const variable=priorVariable||legacy;
    out(JSON.stringify({client,runtime,detected,recall_default:recallDefault(client,detected.version,runtime),state:prior,key_stored:await has(variable,{platform,home}),key_variable:variable,
      recall_hook_registered:hooks.replaceAll('\\','/').includes(where.hookScript.replaceAll('\\','/')),hooks_file:where.hooksFile,mcp_name:MCP_NAME[client]}));
    return;
  }
  if(command==='uninstall'){
    const keepKey=options['--keep-key']===true;
    const references=await connectionReferences(client,home);
    const mcp=await removeMcp(client,{apply,home,env,runImpl});
    const pieces=await removePieces({client,apply,home,env,keepKey,references});
    const variable=priorVariable||legacy;
    let key;
    if(keepKey)key={kept:true};
    else if(apply){
      const removed=await Promise.all([...new Set([legacy,...references,...(priorVariable?[priorVariable]:[])])].map(ref=>unstore(ref,{platform,home})));
      key={removed:removed.some(result=>result?.removed)};
    }else key={would_remove:references.length>0||await has(variable,{platform,home})};
    out(JSON.stringify({preview:!apply,client,mcp:{name:MCP_NAME[client],...mcp},...pieces,key:{variable,...key}}));
    return;
  }

  const tenantId=options['--tenant'];
  if(!tenantId)fail('E_ARGUMENTS','--tenant is required (the tenant_id returned by POST /admin/tenants).');
  const {base,endpoint}=endpointFor(options['--url']||'http://127.0.0.1:8080');
  const samePair=prior?.endpoint===endpoint&&prior?.tenant_id===tenantId&&priorVariable;
  let key=await readKey(options,env);
  if(!key&&!samePair)fail('E_ARGUMENTS','Provide the API key in HEURCHAIN_API_KEY or with --key-stdin for this broker and tenant.');
  const priorKey=samePair?await lookup(priorVariable,{env,platform,home}):'';
  if(!key)key=priorKey;
  if(!key)fail('E_ARGUMENTS','The stored key could not be read. Provide it again.');
  if(!KEY.test(key))fail('E_ARGUMENTS','The key does not look like a broker API key (hc_ followed by 32 hex characters).');
  const verified=await preflight({base,endpoint,tenantId,key,fetchImpl});
  const clientEnv={...env};
  delete clientEnv.HEURCHAIN_API_KEY;
  const detected=await detect(client,{env:clientEnv,runImpl}),version=detected.version||options['--client-version']||null;
  const recall=recallChoice(client,version,runtime,options,prior?.recall_preference);
  const reuse=STAGED.test(priorVariable)&&priorKey===key;
  const variable=reuse?priorVariable:connectionReference(client);
  const state=clientState({client,endpoint,tenantId,variable,credentialHome:home,enabled:recall.enabled,recallPreference:recall.source==='default'?undefined:recall.source});
  let keyResult=reuse?{method:'reused stored key'}:{would_store:variable};
  let installed;
  let stageOwned=false;
  try{
    if(apply&&!reuse){
      stageOwned=true;
      try{keyResult=await persist(variable,key,{platform,home});}
      catch(error){if(error.code==='EEXIST')stageOwned=false;throw error;}
      if(await lookup(variable,{env:{},platform,home})!==key)throw Error('Could not verify staged broker credential.');
    }
    installed=await installPieces({client,state,skill:!options['--no-skill'],recallHook:recall.enabled,memoryRules:options['--memory-rules']===true,apply,home,env,node,platform,
      register:()=>register(client,serverFor(client,{endpoint,reference:variable,home,env,node,platform}),{apply,home,env:clientEnv,runImpl})});
  }catch(error){
    if(stageOwned){
      try{await unstore(variable,{platform,home});}
      catch{throw Error(error.message+' Could not remove staged credential '+variable+'.');}
    }
    throw error;
  }
  const {mcp,...pieces}=installed;
  out(JSON.stringify({preview:!apply,client:NAMES[client],client_version:version,version_source:detected.version?'detected':version?'reported':'unknown',runtime,broker:{base,endpoint,...verified},
    key:{variable,...keyResult},mcp:{name:MCP_NAME[client],...mcp},...pieces,
    recall:{...recall,disclosure,credential:'the same tenant key as the MCP entry (this broker has no read-only keys); the hook only calls heurchain_search',review:pieces.recall_hook?.review||null},
    next:apply?['Restart '+NAMES[client]+' so it loads the MCP entry and hook.',client==='codex'&&recall.enabled?'Open /hooks in Codex and trust "HeurChain memory recall"; it does not run until you do.':'Run /hooks and /mcp to review the entries.']:['Re-run with --apply to make these changes.']}));
}

if(process.argv[1]&&/cli\.mjs$/.test(process.argv[1].replaceAll('\\','/'))){
  main(process.argv.slice(2)).catch(error=>{
    console.error(JSON.stringify({error:error.safeCode||'E_SETUP_FAILED',message:error.safeCode?error.message:'Setup stopped: '+String(error.message).slice(0,240)+' Inspect the named file and any backup before retrying.'}));
    process.exitCode=1;
  });
}

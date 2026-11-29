// Client detection, the recall-hook qualification list, and MCP registration.
// Claude Code and Codex use their own `mcp` commands; Copilot in VS Code and
// Antigravity read a JSON file, which setup merges under one owned name; Muse
// Code uses `muse mcp add --user`. Every path preserves unrelated entries.
import {mkdtemp,readFile,rm} from 'node:fs/promises';
import {join} from 'node:path';
import os from 'node:os';
import {spawnClient} from './winspawn.mjs';
import {commandLine,locations,CLIENTS} from './install.mjs';
import {transact} from './configure.mjs';

export {CLIENTS};

// Automatic recall is ON by default only for these exact client builds, each
// qualified against a local 0.6.1-oss.1 broker with tools/setup/native-check.mjs
// (receipts and method: docs/agent-setup.md). Every other build is opt-in with
// --recall-hook. Builds qualified against the hosted service are not listed:
// they were not run against this broker.
export const QUALIFIED={
  claude:[{version:'2.1.329',runtimes:['windows'],evidence:'native-check against local broker 0.6.1-oss.1, 2026-11-20'}],
  codex:[{version:'0.170.0',runtimes:['windows'],evidence:'native-check against local broker 0.6.1-oss.1, 2026-11-20'}],
};
export const NAMES={claude:'Claude Code CLI',codex:'Codex CLI',copilot:'GitHub Copilot in VS Code',antigravity:'Antigravity',muse:'Muse Code'};
export const MCP_NAME={claude:'heurchain-local',codex:'heurchain_local',copilot:'heurchain-local',antigravity:'heurchain-local',muse:'heurchain_local'};

export function runtimeOf({platform=process.platform,release=os.release(),env=process.env}={}){
  if(platform==='win32')return 'windows';
  if(platform==='darwin')return 'macos';
  if(platform==='linux')return env.WSL_DISTRO_NAME||env.WSL_INTEROP||/microsoft/i.test(release)?'wsl':'linux';
  return 'unsupported';
}

export function recallDefault(client,version,runtime){
  const hit=(QUALIFIED[client]||[]).find(q=>q.version===version&&q.runtimes.includes(runtime));
  if(hit)return {enabled:true,reason:`${NAMES[client]} ${version} on ${runtime} is qualified against this broker build (${hit.evidence}).`};
  const list=(QUALIFIED[client]||[]).map(q=>q.version+' ('+q.runtimes.join(', ')+')').join(', ')||'none';
  if(client==='copilot')return {enabled:false,reason:'Copilot setup supports MCP and the memory skill.'};
  if(client==='antigravity')return {enabled:false,reason:`${NAMES[client]} has no qualified recall hook. Use --memory-rules for a standing instruction instead.`};
  return {enabled:false,reason:`${NAMES[client]} ${version||'(version unknown)'} on ${runtime} is not qualified for automatic recall (qualified: ${list}). Opt in with --recall-hook.`};
}

export function run(name,args,{env=process.env,input,timeout=30000}={}){
  return new Promise(resolve=>{
    let p;try{p=spawnClient(name,args,{env,stdio:[input===undefined?'ignore':'pipe','pipe','pipe']});}catch(e){resolve({code:-1,stdout:'',stderr:String(e.message)});return;}
    let out='',err='';const timer=setTimeout(()=>p.kill(),timeout);
    p.stdout?.on('data',d=>out+=d);p.stderr?.on('data',d=>err+=d);
    p.on('error',e=>{clearTimeout(timer);resolve({code:-1,stdout:out,stderr:String(e.message)});});
    p.on('close',code=>{clearTimeout(timer);resolve({code,stdout:out,stderr:err});});
    if(input!==undefined)p.stdin.end(input);
  });
}

const VERSION={claude:/^([0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?) \(Claude Code\)$/m,codex:/^codex-cli ([0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?)$/m};
export async function detect(client,{env=process.env,runImpl=run}={}){
  // Copilot in VS Code and Antigravity have no stable CLI version command that
  // this setup can treat as authoritative; the caller may pass --client-version.
  if(!['claude','codex','muse'].includes(client))return {client,status:'manual-version-check',version:null};
  const r=await runImpl(client,['--version'],{env,timeout:15000});
  const raw=String(r.stdout||'').trim();
  const version=r.code===0?(VERSION[client]?raw.match(VERSION[client])?.[1]:raw.match(/\b(\d+\.\d+\.\d+(?:[-+][A-Za-z0-9.-]+)?)\b/)?.[1])||null:null;
  return {client,status:version?'version-observed':r.code===-1?'not-found':'manual-version-check',version};
}

// The entry each client gets. Claude Code: Streamable HTTP with a headersHelper
// that prints the key header at connect time. Codex, Copilot, Antigravity and
// Muse: the stdio bridge, which reads the key where setup stored it. No entry
// puts the key in a config file.
export function serverFor(client,{endpoint,home,env,node,platform}){
  const where=locations(client,{home,env});
  if(client==='claude')return {type:'http',url:endpoint,headersHelper:commandLine(where.bridgeScript,where.stateFile,{node,env,platform,extra:' --print-headers'})};
  const bridge={command:node,args:[where.bridgeScript,'--state',where.stateFile]};
  if(client==='copilot')return {type:'stdio',...bridge,tools:['*']};
  return bridge;
}

async function claudeEntry({home,env}){
  const file=env.CLAUDE_CONFIG_DIR?join(env.CLAUDE_CONFIG_DIR,'.claude.json'):join(home,'.claude.json');
  try{return JSON.parse(await readFile(file,'utf8'))?.mcpServers?.[MCP_NAME.claude]??null;}catch(e){if(e.code==='ENOENT')return null;throw Error('Could not read the Claude Code user configuration to compare the existing entry.');}
}
async function codexEntry({env,runImpl}){
  const r=await runImpl('codex',['mcp','get',MCP_NAME.codex,'--json'],{env});
  if(r.code!==0)return null;
  try{const j=JSON.parse(r.stdout);const t=j.transport||j;return t.command?{command:t.command,args:t.args||[]}:{url:t.url||null};}catch{return null;}
}
const same=(a,b)=>JSON.stringify(a)===JSON.stringify(b);

// JSON MCP files (Copilot, Antigravity): merge one owned entry, preserving
// every other server and top-level setting. Replacing our own changed entry is
// the upgrade path.
export function mergeMcpJson(original,name,entry,{remove=false}={}){
  const data=original.trim()?JSON.parse(original):{};
  if(!data||typeof data!=='object'||Array.isArray(data))throw Error('MCP configuration must be a JSON object.');
  const group=data.mcpServers;
  if(group!==undefined&&(typeof group!=='object'||group===null||Array.isArray(group)))throw Error('Existing "mcpServers" is not an object; review it manually.');
  const servers=group||{};
  if(remove){delete servers[name];}else{servers[name]=entry;}
  if(Object.keys(servers).length)data.mcpServers=servers;else delete data.mcpServers;
  return JSON.stringify(data,null,2)+'\n';
}
async function jsonEntry(file,name){
  try{const data=JSON.parse(await readFile(file,'utf8'));return data?.mcpServers?.[name]??null;}catch(e){if(e.code==='ENOENT')return null;throw Error('Could not read '+file+' to compare the existing entry.');}
}
async function registerJson(client,server,{apply,home,env}){
  const where=locations(client,{home,env}),current=await jsonEntry(where.mcpFile,MCP_NAME[client]);
  if(current&&same(current,server))return {file:where.mcpFile,changed:false};
  if(!apply)return {file:where.mcpFile,changed:true,applied:false,replaces:Boolean(current)};
  const r=await transact(where.mcpFile,text=>mergeMcpJson(text,MCP_NAME[client],server),{apply:true,createParents:true,validate:(after)=>{
    let data;try{data=JSON.parse(after);}catch{throw Error('MCP configuration would not parse; nothing was written.');}
    if(!same(data?.mcpServers?.[MCP_NAME[client]],server))throw Error('MCP configuration would not hold the expected entry; nothing was written.');
  }});
  return {file:where.mcpFile,changed:true,applied:true,replaced:Boolean(current),...r};
}
async function removeJson(client,{apply,home,env}){
  const where=locations(client,{home,env}),current=await jsonEntry(where.mcpFile,MCP_NAME[client]);
  if(!current)return {changed:false};
  if(!apply)return {changed:true,applied:false};
  await transact(where.mcpFile,text=>mergeMcpJson(text,MCP_NAME[client],null,{remove:true}),{apply:true,createParents:true,validate:(after)=>{
    let data;try{data=JSON.parse(after);}catch{throw Error('MCP configuration would not parse; nothing was written.');}
    if(data?.mcpServers?.[MCP_NAME[client]]!==undefined)throw Error('MCP entry would remain; nothing was written.');
  }});
  return {changed:true,applied:true};
}

// Muse Code reads its MCP servers from user settings. `muse mcp add --user`
// writes that entry itself, so setup never guesses its schema.
function museServers(data){return data?.mcpServers||data?.mcp_servers||{};}
async function museEntry({home,env}){
  const file=locations('muse',{home,env}).hooksFile;
  try{return museServers(JSON.parse(await readFile(file,'utf8')))[MCP_NAME.muse]??null;}catch(e){if(e.code==='ENOENT')return null;throw Error('Could not read Muse user settings to compare the existing entry.');}
}
const sameMuse=(a,b)=>a&&b&&a.command===b.command&&JSON.stringify(a.args||[])===JSON.stringify(b.args||[]);
async function registerMuse(server,{apply,home,env,runImpl}){
  const current=await museEntry({home,env}),wanted={command:server.command,args:server.args};
  if(sameMuse(current,wanted))return {file:'Muse user settings (muse mcp add --user)',changed:false};
  if(!apply)return {file:'Muse user settings (muse mcp add --user)',changed:true,applied:false,replaces:Boolean(current)};
  // Let Muse generate and validate the entry in a disposable profile. Its
  // CLI can fail without changing the existing user settings or server entry.
  const stage=await mkdtemp(join(os.tmpdir(),'hc-muse-mcp-'));
  const stagedEnv={...env,XDG_CONFIG_HOME:stage};
  let staged;
  try{
    const r=await runImpl('muse',['mcp','add',MCP_NAME.muse,'--user','--',server.command,...server.args],{env:stagedEnv});
    if(r.code!==0)throw Error('muse mcp add failed: '+String(r.stderr||r.stdout).trim().slice(0,200));
    staged=JSON.parse(await readFile(locations('muse',{home,env:stagedEnv}).hooksFile,'utf8'));
  }finally{await rm(stage,{recursive:true,force:true});}
  const entry=museServers(staged)[MCP_NAME.muse];
  if(entry?.type!=='stdio'||!sameMuse(entry,wanted))throw Error('Muse did not generate the expected '+MCP_NAME.muse+' entry.');
  const file=locations('muse',{home,env}).hooksFile;
  const updated=await transact(file,text=>{
    const data=text.trim()?JSON.parse(text):{};
    if(!data||typeof data!=='object'||Array.isArray(data))throw Error('Muse settings must be a JSON object.');
    if(!same(museServers(data)[MCP_NAME.muse]??null,current))throw Error('Muse MCP entry changed during setup.');
    const field=data.mcpServers!==undefined?'mcpServers':data.mcp_servers!==undefined?'mcp_servers':
      Object.hasOwn(staged,'mcp_servers')?'mcp_servers':'mcpServers';
    if(data[field]!==undefined&&(!data[field]||typeof data[field]!=='object'||Array.isArray(data[field])))throw Error('Muse MCP servers must be a JSON object.');
    data[field]={...data[field],[MCP_NAME.muse]:entry};
    if(data.schema_version===undefined&&staged.schema_version!==undefined)data.schema_version=staged.schema_version;
    return JSON.stringify(data,null,2)+'\n';
  },{apply:true,createParents:true});
  return {file,...updated,replaced:Boolean(current)};
}
async function removeMuse({apply,home=os.homedir(),env,runImpl}){
  const current=await museEntry({home,env});
  if(!current)return {changed:false};
  if(!apply)return {changed:true,applied:false};
  const r=await runImpl('muse',['mcp','remove',MCP_NAME.muse,'--user'],{env});
  return {changed:r.code===0,applied:r.code===0};
}

// Add or update the entry. An identical entry is left alone (repeat setup); a
// different one is removed and re-added (upgrade). Other entries are untouched.
export async function registerMcp(client,server,{apply=false,home=os.homedir(),env=process.env,runImpl=run}={}){
  if(client==='copilot'||client==='antigravity')return registerJson(client,server,{apply,home,env});
  if(client==='muse')return registerMuse(server,{apply,home,env,runImpl});
  const current=client==='claude'?await claudeEntry({home,env}):await codexEntry({env,runImpl});
  const wanted=client==='claude'?server:{command:server.command,args:server.args};
  const label=client==='claude'?'Claude Code user config (claude mcp add-json --scope user)':'$CODEX_HOME/config.toml (codex mcp add)';
  if(current&&same(current,wanted))return {file:label,changed:false};
  if(!apply)return {file:label,changed:true,applied:false,replaces:Boolean(current)};
  if(current){const r=await removeMcp(client,{apply:true,env,runImpl,home});if(!r.changed)throw Error('Could not remove the old '+MCP_NAME[client]+' entry.');}
  const r=client==='claude'
    ?await runImpl('claude',['mcp','add-json','--scope','user',MCP_NAME.claude,JSON.stringify(server)],{env})
    :await runImpl('codex',['mcp','add',MCP_NAME.codex,'--',server.command,...server.args],{env});
  if(r.code!==0)throw Error(`${client} mcp add failed: `+String(r.stderr||r.stdout).trim().slice(0,200));
  const after=client==='claude'?await claudeEntry({home,env}):await codexEntry({env,runImpl});
  if(!after||!same(after,wanted))throw Error('The client did not save the expected '+MCP_NAME[client]+' entry; review it with `'+client+' mcp get '+MCP_NAME[client]+'`.');
  return {file:label,changed:true,applied:true,replaced:Boolean(current)};
}

export async function removeMcp(client,{apply=false,home=os.homedir(),env=process.env,runImpl=run}={}){
  if(client==='copilot'||client==='antigravity')return removeJson(client,{apply,home,env});
  if(client==='muse')return removeMuse({apply,home,env,runImpl});
  const current=client==='claude'?await claudeEntry({home,env}):await codexEntry({env,runImpl});
  if(!current)return {changed:false};
  if(!apply)return {changed:true,applied:false};
  const r=client==='claude'?await runImpl('claude',['mcp','remove','--scope','user',MCP_NAME.claude],{env}):await runImpl('codex',['mcp','remove',MCP_NAME.codex],{env});
  return {changed:r.code===0,applied:r.code===0};
}

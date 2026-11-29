// New connections use immutable private key files. The legacy store remains
// readable for upgrades and removable on uninstall.
import {spawn} from 'node:child_process';
import {mkdir,writeFile,readFile,chmod,open,unlink,readdir} from 'node:fs/promises';
import {join,dirname} from 'node:path';
import os from 'node:os';
import {randomUUID} from 'node:crypto';

export const VARIABLE=/^HEURCHAIN_LOCAL_[A-Z0-9]{2,24}_KEY(?:_[A-F0-9]{32})?$/;
export const STAGED=/^HEURCHAIN_LOCAL_[A-Z0-9]{2,24}_KEY_[A-F0-9]{32}$/;
// Keys minted by POST /admin/tenants on the self-hosted broker.
export const KEY=/^hc_[0-9a-f]{32}$/;
export const variableFor=client=>'HEURCHAIN_LOCAL_'+client.toUpperCase()+'_KEY';
export const connectionReference=client=>variableFor(client)+'_'+randomUUID().replaceAll('-','').toUpperCase();
const keysDir=home=>join(home,'.heurchain','keys');

export async function connectionReferences(client,home){
  try{
    return (await readdir(keysDir(home))).filter(name=>name.startsWith(variableFor(client)+'_')&&STAGED.test(name));
  }catch(error){if(error.code==='ENOENT')return [];throw error;}
}

function powershell(script,{variable,input}){
  return new Promise((resolve,reject)=>{
    const p=spawn('powershell.exe',['-NoProfile','-NonInteractive','-Command',script],
      {env:{...process.env,HC_VARIABLE_NAME:variable},stdio:[input===undefined?'ignore':'pipe','pipe','ignore'],windowsHide:true});
    let out='';p.stdout.on('data',d=>out+=d);
    p.on('error',reject);p.on('close',code=>code===0?resolve(out):reject(Error('Could not update the Windows user environment.')));
    if(input!==undefined)p.stdin.end(input+'\n');
  });
}
// [Environment]::SetEnvironmentVariable(..., 'User') writes HKCU\Environment and
// broadcasts the change, so newly started processes see it.
const setUser=(variable,value)=>powershell("$v=[Console]::In.ReadLine(); [Environment]::SetEnvironmentVariable($env:HC_VARIABLE_NAME,$v,'User'); if([Environment]::GetEnvironmentVariable($env:HC_VARIABLE_NAME,'User') -ne $v){exit 3}",{variable,input:value});
const removeUser=variable=>powershell("[Environment]::SetEnvironmentVariable($env:HC_VARIABLE_NAME,$null,'User'); if($null -ne [Environment]::GetEnvironmentVariable($env:HC_VARIABLE_NAME,'User')){exit 3}",{variable});
const hasUser=async variable=>(await powershell("if($null -ne [Environment]::GetEnvironmentVariable($env:HC_VARIABLE_NAME,'User')){'yes'}",{variable})).trim()==='yes';

const envFile=home=>join(home,'.heurchain','credentials.env');

export async function persistKey(variable,value,{platform=process.platform,home=os.homedir(),setUserVariable=setUser}={}){
  if(!VARIABLE.test(variable)||!KEY.test(value))throw Error('Refusing to store an unexpected variable name or key format (expected hc_ followed by 32 hex characters).');
  if(STAGED.test(variable)){
    const dir=keysDir(home),file=join(dir,variable);
    await mkdir(dir,{recursive:true,mode:0o700});
    const handle=await open(file,'wx',0o600);
    try{await handle.writeFile(value+'\n');await handle.sync();}finally{await handle.close();}
    return {method:'private-connection-file',location:file};
  }
  if(platform==='win32'){
    await setUserVariable(variable,value);
    return {method:'windows-user-environment',location:'HKCU\\Environment\\'+variable,
      note:'Readable by programs running as your Windows user. Programs started from a terminal opened before setup keep their old environment; the bridge, headers helper and hook read the registry directly.'};
  }
  const file=envFile(home);
  await mkdir(dirname(file),{recursive:true,mode:0o700});
  let lines=[];try{lines=(await readFile(file,'utf8')).split('\n').filter(l=>l&&!l.startsWith(`export ${variable}=`));}catch(e){if(e.code!=='ENOENT')throw e;}
  lines.push(`export ${variable}='${value}'`);
  await writeFile(file,lines.join('\n')+'\n',{mode:0o600});await chmod(file,0o600);
  return {method:'private-env-file',location:file,note:'File mode 0600. The bridge, headers helper and hook read this file directly; no shell profile change is needed.'};
}

export async function removeKey(variable,{platform=process.platform,home=os.homedir(),removeUserVariable=removeUser}={}){
  if(!VARIABLE.test(variable))throw Error('Refusing to remove an unexpected variable name.');
  if(STAGED.test(variable)){
    const file=join(keysDir(home),variable);
    try{await unlink(file);return {removed:true};}
    catch(error){if(error.code==='ENOENT')return {removed:false};throw error;}
  }
  if(platform==='win32'){await removeUserVariable(variable);return {removed:true,location:'HKCU\\Environment\\'+variable};}
  const file=envFile(home);let text;
  try{text=await readFile(file,'utf8');}catch(e){if(e.code==='ENOENT')return {removed:false,location:file};throw e;}
  const lines=text.split('\n').filter(Boolean),kept=lines.filter(l=>!l.startsWith(`export ${variable}=`));
  if(kept.length!==lines.length){await writeFile(file,kept.length?kept.join('\n')+'\n':'',{mode:0o600});await chmod(file,0o600);}
  return {removed:kept.length!==lines.length,location:file};
}

// Presence only; the value is never returned.
export async function hasKey(variable,{platform=process.platform,home=os.homedir(),hasUserVariable=hasUser}={}){
  if(!VARIABLE.test(variable))return false;
  if(STAGED.test(variable)){
    try{return KEY.test((await readFile(join(keysDir(home),variable),'utf8')).trim());}
    catch(error){if(error.code==='ENOENT')return false;throw error;}
  }
  if(platform==='win32')return hasUserVariable(variable);
  try{return (await readFile(envFile(home),'utf8')).split('\n').some(l=>l.startsWith(`export ${variable}=`));}catch{return false;}
}

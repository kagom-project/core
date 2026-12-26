package passkey

const page = `<!doctype html><html lang="ja"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>パスキーで始める</title>
<main><h1>パスキーで始める</h1><p>メールアドレスは不要。端末の生体認証やPINを使います。</p>
<label>表示名 <input id="name" maxlength="50" autocomplete="nickname"></label>
<button id="register">登録する</button><button id="login">パスキーでログイン</button>
<details><summary>復旧コードを再発行する</summary><p>現在のパスキーで本人確認します。成功すると古い復旧コードとログインは無効になります。</p><button id="rotate">新しい復旧コードを発行</button></details>
<hr><details><summary>パスキーを紛失した</summary><p>保存した復旧コードを使うと、新しいパスキーを登録し、古い鍵とログインを無効にします。鍵と復旧コードを両方失うと復旧できません。</p><label>復旧コード <input id="code" type="password" autocomplete="off"></label><button id="recover">復旧する</button></details>
<p id="status" role="status"></p><section id="backup" hidden><h2>復旧コードを保存してください</h2><p>一度だけ表示します。誰にも教えず安全な場所に保管してください。</p><input id="backupCode" readonly><button id="continue">保存したので続ける</button></section>
</main><script src="/passkey/app.js" defer></script></html>`

const js = `"use strict";
const $=id=>document.getElementById(id);
let busy=false;
async function send(path,body){
 const r=await fetch("/passkey/"+path,{method:"POST",headers:{"Content-Type":"application/json","X-Passkey-Intent":"1"},body:JSON.stringify(body)});
 if(!r.ok)throw new Error("failed");
 return r.json();
}
function bytes(v){return Uint8Array.from(atob(v.replace(/-/g,"+").replace(/_/g,"/").padEnd(Math.ceil(v.length/4)*4,"=")),c=>c.charCodeAt(0))}
function encode(v){return v===null?null:btoa(String.fromCharCode(...new Uint8Array(v))).replace(/\+/g,"-").replace(/\//g,"_").replace(/=+$/,"")}
function serialize(c){const r=c.response;return {id:c.id,rawId:encode(c.rawId),type:c.type,authenticatorAttachment:c.authenticatorAttachment,clientExtensionResults:c.getClientExtensionResults(),response:{clientDataJSON:encode(r.clientDataJSON),...(r.attestationObject?{attestationObject:encode(r.attestationObject),transports:r.getTransports?.()||[]}:{authenticatorData:encode(r.authenticatorData),signature:encode(r.signature),userHandle:encode(r.userHandle)})}}}
async function run(kind){
 if(busy)return;busy=true;$("status").textContent="認証を確認しています…";
 try{
  if(!navigator.credentials||!window.PublicKeyCredential)throw new Error("not supported");
  const data=(await send(kind+"/begin",kind==="register"?{name:$("name").value}:kind==="recover"?{recovery:$("code").value}:{})).publicKey;
  data.challenge=bytes(data.challenge);
  if(data.user)data.user.id=bytes(data.user.id);
  for(const k of ["allowCredentials","excludeCredentials"])for(const c of data[k]||[])c.id=bytes(c.id);
  const c=kind==="login"||kind==="rotate"?await navigator.credentials.get({publicKey:data}):await navigator.credentials.create({publicKey:data});
  if(!c)throw new Error("cancelled");
  const out=await send(kind+"/finish",serialize(c));
  $("code").value="";
  if(out.recovery){$("backupCode").value=out.recovery;$("backup").hidden=false;$("status").textContent="復旧コードを保管してください。";$("continue").onclick=()=>{location.assign(out.callback)};return}
  location.assign(out.callback);
 }catch(e){$("status").textContent="認証できませんでした。最初からやり直してください。";busy=false}
}
$("register").onclick=()=>run("register");$("login").onclick=()=>run("login");$("recover").onclick=()=>run("recover");$("rotate").onclick=()=>run("rotate");`

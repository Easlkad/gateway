// Browser check of the gateway's live panel with Chrome's DevTools protocol
// and Node's stdlib only: no overflow at 400 px and on desktop, no console
// or CSP errors, every route gets a card, a burst at /demo/echo runs into
// 429 with RateLimit-* headers, and breaking the canary opens its breaker,
// which refuses requests with 503. Screenshots go to .artifacts/.
// GATEWAY_URL is the panel (default http://localhost:8087); the canary must
// not have been broken within its cooldown.
import {spawn} from 'node:child_process';
import {mkdtemp, readFile, writeFile, mkdir} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import assert from 'node:assert/strict';

const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const profile = await mkdtemp(join(tmpdir(), 'gateway-panel-'));
const chrome = process.env.CHROME_BIN || 'C:/Program Files/Google/Chrome/Application/chrome.exe';
const browser = spawn(chrome, ['--headless=new','--disable-gpu','--disable-background-networking','--no-first-run','--no-default-browser-check','--remote-debugging-port=0',`--user-data-dir=${profile}`], {windowsHide:true,stdio:'ignore'});
const base = process.env.GATEWAY_URL || 'http://localhost:8087';
let ws;
try {
  let port;
  for (let i=0;i<100;i++) {
    try { port=Number((await readFile(join(profile,'DevToolsActivePort'),'utf8')).split('\n')[0]);break; } catch { await sleep(100); }
  }
  assert(port,'Chrome did not expose DevTools');
  const target = await fetch(`http://127.0.0.1:${port}/json/new?about:blank`,{method:'PUT'}).then(r=>r.json());
  ws = new WebSocket(target.webSocketDebuggerUrl);
  await new Promise((resolve,reject)=>{ws.addEventListener('open',resolve,{once:true});ws.addEventListener('error',reject,{once:true});});
  let seq=0;
  const pending=new Map(), errors=[];
  ws.addEventListener('message',event=>{
    const msg=JSON.parse(event.data);
    if(msg.id){const item=pending.get(msg.id);if(item){pending.delete(msg.id);msg.error?item.reject(new Error(JSON.stringify(msg.error))):item.resolve(msg.result);}}
    if(msg.method==='Runtime.exceptionThrown') errors.push(msg.params.exceptionDetails.text);
    if(msg.method==='Runtime.consoleAPICalled'&&msg.params.type==='error') errors.push(JSON.stringify(msg.params.args.map(a=>a.value)));
    // The demo answers 429 and 503 on purpose; the browser logs those.
    if(msg.method==='Log.entryAdded'&&msg.params.entry.level==='error'&&!/status of (429|502|503)/.test(msg.params.entry.text)) errors.push(msg.params.entry.text+' '+(msg.params.entry.url||''));
  });
  const send=(method,params={})=>new Promise((resolve,reject)=>{const id=++seq;pending.set(id,{resolve,reject});ws.send(JSON.stringify({id,method,params}));});
  const evaluate=async expression=>{
    const result=await send('Runtime.evaluate',{expression,returnByValue:true,awaitPromise:true});
    if(result.exceptionDetails) throw new Error(JSON.stringify(result.exceptionDetails));
    return result.result.value;
  };
  const until=async(expression,timeout=15000)=>{
    const end=Date.now()+timeout;while(Date.now()<end){if(await evaluate(expression))return;await sleep(200);}
    throw new Error(`Timed out: ${expression}\n${await evaluate('document.querySelector("main").innerText')}`);
  };
  const width=async w=>send('Emulation.setDeviceMetricsOverride',{width:w,height:900,deviceScaleFactor:1,mobile:false});
  const go=async(url,ready='true')=>{await send('Page.navigate',{url});await until(`document.readyState==="complete" && ${ready}`);};
  const noOverflow=async what=>assert(await evaluate('document.documentElement.scrollWidth<=document.documentElement.clientWidth'),`${what} overflows`);
  const screenshot=async name=>{
    const metrics=await send('Page.getLayoutMetrics');
    const shot=await send('Page.captureScreenshot',{format:'png',captureBeyondViewport:true,clip:{x:0,y:0,width:metrics.cssContentSize.width,height:metrics.cssContentSize.height,scale:1}});
    await writeFile(join('.artifacts',name),Buffer.from(shot.data,'base64'));
  };
  const has=async text=>evaluate(`document.body.innerText.includes(${JSON.stringify(text)})`);
  const click=selector=>evaluate(`document.querySelector(${JSON.stringify(selector)}).click()`);
  const shots=id=>`[...document.querySelectorAll("#${id} .shot")].map(s=>s.dataset.kind)`;
  const live='document.querySelectorAll(".route").length>0';
  await mkdir('.artifacts',{recursive:true});
  await send('Page.enable');await send('Runtime.enable');await send('Log.enable');

  // Phone width: the built-in routes have cards, the canary its breaker.
  await width(400);
  await go(base+'/',live);
  assert(await has('Every demo on this site goes through this gateway'),'no intro');
  for (const name of ['echo','canary','panel']) assert(await evaluate(`[...document.querySelectorAll("#builtin .route h3")].some(h=>h.innerText===${JSON.stringify(name)})`),`no card for ${name}`);
  await until('document.getElementById("canary-breaker").innerText==="closed"');
  await noOverflow('400 px');

  // A burst of ten at the echo: the first few pass, the rest are refused
  // with 429, and the last answer's headers are shown.
  await click('[data-echo="10"]');
  await until(`${shots('echo-shots')}.length===10 && !${shots('echo-shots')}.includes("pending")`);
  const kinds=await evaluate(shots('echo-shots'));
  assert(kinds.includes('ok')&&kinds.includes('limited'),`echo burst: ${kinds}`);
  assert.match(await evaluate('document.querySelector("[data-h=\\"RateLimit-Limit\\"]").innerText'),/^\d+$/,'no RateLimit-Limit shown');
  assert.match(await evaluate('document.getElementById("echo-sum").innerText'),/refused with 429/);
  // The panel's own chart counts them a second later.
  await until('/[1-9]\\d* rate limited/.test([...document.querySelectorAll("#builtin .route")].find(c=>c.querySelector("h3").innerText==="echo").innerText)',5000);
  await noOverflow('400 px after the burst');
  await screenshot('panel-400.png');

  // Break the canary: its breaker opens and its requests get 503 at once.
  await click('#break');
  await until('document.getElementById("canary-state").innerText.startsWith("broken")',5000);
  await until('document.getElementById("break").disabled');
  await until('document.getElementById("canary-breaker").innerText==="open"',15000);
  await click('#poke');
  await until(`${shots('canary-shots')}.length===5 && !${shots('canary-shots')}.includes("pending")`,10000);
  assert((await evaluate(shots('canary-shots'))).includes('open'),'no breaker refusal shown');
  await until('document.getElementById("events").innerText.includes("closed → open")',5000);

  await width(1280);
  await sleep(300);
  await noOverflow('desktop');
  await screenshot('panel-desktop.png');
  assert.deepEqual(errors,[],'console errors');
  console.log('panel check passed');
} finally {
  ws?.close();
  browser.kill();
}

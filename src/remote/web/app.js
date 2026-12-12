'use strict';
const $ = id => document.getElementById(id);
const show = (id, yes) => { $(id).hidden = !yes; };
const text = (id, value) => { $(id).textContent = value; };
const wait = ms => new Promise(resolve => setTimeout(resolve, ms));
const toBytes = s => Uint8Array.from(atob(s.replaceAll('-', '+').replaceAll('_', '/')), b => b.charCodeAt(0));
const toString64 = bytes => btoa(String.fromCharCode(...new Uint8Array(bytes))).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
let invitation = location.hash.slice(1);
if (location.hash) history.replaceState(null, '', '/');
text('domain', location.hostname);

async function auth(action, body = '{}') {
  const res = await fetch('/auth/' + action, {
    method: 'POST', headers: {'Content-Type':'application/json'}, body, cache: 'no-store'
  });
  if (!res.ok) throw new Error(res.status === 429 ? 'please wait a few seconds' : 'locked');
  return res.json();
}

function gate(message) {
  disconnect();
  drafts.clear();
  current = '';
  text('code','');
  $('empty').querySelector('h2').textContent = '';
  $('empty').querySelector('p').textContent = '';
  lastRun = '';
  items = [];
  $('draft').value = '';
  $('screen').replaceChildren();
  $('tabs').replaceChildren();
  $('list').replaceChildren();
  $('modes').replaceChildren();
  text('message', message);
  text('hint', invitation ? 'confirm the matching code on your computer.' : 'new device? scan the qr code in remote control.');
  $('unlock').querySelector('span').textContent = invitation ? 'pair with passkey' : 'sign in with passkey';
  $('unlock').disabled = false;
  show('workspace', false);
  show('code', false);
  show('unlock', true);
  show('gate', true);
}

function credentialJSON(credential) {
  const response = {};
  for (const key of ['clientDataJSON','attestationObject','authenticatorData','signature','userHandle']) {
    if (credential.response[key]) response[key] = toString64(credential.response[key]);
  }
  return JSON.stringify({id:credential.id, rawId:toString64(credential.rawId), type:credential.type,
    response, clientExtensionResults:{}});
}

$('unlock').onclick = async () => {
  $('unlock').disabled = true;
  const pair = !!invitation;
  try {
    text('message', pair ? 'creating your passkey…' : 'checking your passkey…');
    const {publicKey} = await auth(pair ? 'pair' : 'begin', invitation || '{}');
    invitation = '';
    publicKey.challenge = toBytes(publicKey.challenge);
    if (pair) publicKey.user.id = toBytes(publicKey.user.id);
    for (const key of publicKey.excludeCredentials || []) key.id = toBytes(key.id);
    const credential = pair ? await navigator.credentials.create({publicKey}) : await navigator.credentials.get({publicKey});
    const result = await auth('finish', credentialJSON(credential));
    if (result.code) {
      text('code', result.code.slice(0,3) + ' ' + result.code.slice(3));
      show('code', true);
      show('unlock', false);
      text('message','check the code on your computer');
      text('hint','press y in commander only if both codes match.');
      do { await wait(900); } while ((await auth('confirm')).waiting);
    }
    sessionStorage.removeItem('locked');
    await enter();
  } catch (e) {
    invitation = '';
    gate(pair ? 'pairing incomplete. press p on the computer to scan again.' :
      e.message === 'locked' ? 'passkey not recognized' : 'could not sign in. try again.');
  }
};

let terminalFiles;
async function enter() {
  if (!terminalFiles) {
    const css = document.createElement('link');
    css.rel = 'stylesheet';
    css.href = '/terminal.css';
    const js = document.createElement('script');
    js.src = '/terminal.js';
    terminalFiles = Promise.all([css, js].map(el => new Promise((ok, fail) => {
      el.onload = ok;
      el.onerror = fail;
      document.head.append(el);
    })));
  }
  try { await terminalFiles; }
  catch (error) { terminalFiles = null; throw error; }
  lastActivity = Date.now();
  show('gate', false);
  show('workspace', true);
  connect(current);
}

const drafts = new Map();
let socket, terminal, fit, current = '', lastRun = '', items = [], owned = false;
let reconnect, lastFrame, noticeTimer, lastActivity = 0, ctrl = false, confirming = false;
let menuRevision = '', size = '', lastPulse = 0;
function network(status) {
  text('network', status);
  $('network').classList.toggle('good', status === 'online');
}
function notice(message) {
  clearTimeout(noticeTimer);
  text('notice', message);
  show('notice', true);
  noticeTimer = setTimeout(() => show('notice', false), 3500);
}
function disconnect() {
  clearTimeout(reconnect);
  socket?.close();
  socket = null;
  terminal?.dispose();
  $('screen').replaceChildren();
  terminal = fit = null;
  owned = false;
  size = menuRevision = '';
  clearStop();
  control(false);
  show('follow',false);
  show('dock',false);
  show('list',false);
  show('notice',false);
  $('all').setAttribute('aria-expanded','false');
}

function send(action, extra = {}) {
  if (socket?.readyState !== 1 || socket.bufferedAmount > 64000) {
    notice('not sent · check your connection');
    return false;
  }
  socket.send(JSON.stringify({action,run:lastRun,...extra}));
  return true;
}

function connect(id) {
  if (current && terminal) drafts.set(current,$('draft').value);
  disconnect();
  current = id;
  lastRun = '';
  $('draft').value = '';
  $('start').disabled = true;
  network('connecting');
  let replay = true;
  const ws = new WebSocket('wss://' + location.host + '/live');
  socket = ws;
  lastFrame = Date.now();
  ws.onopen = () => { if (ws === socket) ws.send(current); };
  ws.onmessage = event => {
    if (ws !== socket) return;
    lastFrame = Date.now();
    const frame = JSON.parse(event.data);
    if (frame.error) {
      $('start').disabled = false;
      notice(frame.error);
      return;
    }
    network('online');
    if (!terminal) {
      current = frame.id;
      $('draft').value = drafts.get(current) || '';
      makeTerminal();
    }
    if (frame.reset) terminal.reset();
    lastRun = frame.run || '';
    if (frame.data) {
      const term = terminal;
      const bytes = toBytes(frame.data);
      if (replay) term.replaying = true;
      replay = replay && bytes.length === 65536;
      term.write(bytes, replay ? undefined : () => { term.replaying = false; });
    } else replay = false;
    const next = JSON.stringify([frame.items,frame.owned,frame.local]);
    if (menuRevision !== next) {
      items = frame.items;
      owned = !!frame.owned;
      render(!menuRevision, frame.local);
      menuRevision = next;
    }
  };
  ws.onclose = async event => {
    if (ws !== socket) return;
    if (event.code === 1008) return gate('session locked');
    network('reconnecting');
    $('send').disabled = true;
    $('start').disabled = true;
    reconnect = setTimeout(async () => {
      if (ws !== socket) return;
      try { await auth('check'); }
      catch (e) { if (e.message === 'locked' && ws === socket) return gate('session locked'); }
      if (ws === socket) connect(current);
    }, 1400);
  };
}

function makeTerminal() {
  terminal = new Terminal({
    theme:{background:'#0d1012',foreground:'#e9edef',cursor:'#8af2c9',selectionBackground:'#365249',
      green:'#88e5b6',cyan:'#82d9ec',blue:'#8cbafa',red:'#ff998d',yellow:'#f1ca7f'},
    fontFamily:'ui-monospace, "SFMono-Regular", Consolas, monospace',
    fontSize:window.innerWidth < 500 ? 12 : 14, lineHeight:1.16, scrollback:2500,
    cursorBlink:false, rightClickSelectsWord:true, allowProposedApi:false
  });
  fit = new FitAddon.FitAddon();
  terminal.loadAddon(fit);
  terminal.open($('screen'));
  terminal.parser.registerOscHandler(52, () => true);
  terminal.onScroll(() => {
    if (terminal) show('follow', terminal.buffer.active.viewportY < terminal.buffer.active.baseY - 1);
  });
  const term = terminal;
  term.onData(data => {
    if (!owned || term !== terminal) return;
    // Native agents query cursor position and terminal capabilities at startup.
    if (!term.replaying && /^\x1b\[[?>]?[\d;]+[Rcn]$/.test(data)) send('input',{text:data});
    else if (document.activeElement === term.textarea) type(data);
  });
}
function measure() {
  if (!fit || $('screen').hidden || !$('screen').clientWidth) return;
  fit.fit();
  const key = terminal.cols + 'x' + terminal.rows;
  if (key !== size && owned) {
    if (send('resize', dimensions())) size = key;
  }
}
function dimensions() {
  return {cols:terminal?.cols || 48,rows:terminal?.rows || 24};
}
new ResizeObserver(() => requestAnimationFrame(measure)).observe($('screen'));
function viewport() {
  const v = window.visualViewport;
  if (!v || v.scale !== 1) return;
  document.body.classList.toggle('compact',v.height < 500);
  document.body.style.height = Math.round(v.height) + 'px';
  document.body.style.transform = 'translateY(' + v.offsetTop + 'px)';
}
window.visualViewport?.addEventListener('resize',viewport);
window.visualViewport?.addEventListener('scroll',viewport);
viewport();

function selectButton(item, label, active, dot) {
  const b = document.createElement('button');
  b.setAttribute('aria-current',String(active));
  if (dot) {
    const status = document.createElement('i');
    status.className = 'dot' + (item.busy ? ' live' : item.running ? ' connected' : item.run ? ' alert' : '');
    b.append(status);
  }
  const span = document.createElement('span');
  span.textContent = label;
  b.append(span);
  b.onclick = () => { if (item.id !== current) connect(item.id); else toggleList(false); };
  return b;
}

function render(first, local) {
  const group = current.split('/')[0];
  const item = items.find(i => i.id === current);
  if (!item) return gate('session unavailable');
  const tabs = [], list = [], modes = [];
  for (const entry of items) {
    const base = entry.id.split('/')[0];
    if (base === group) modes.push(selectButton(entry,entry.agent,current === entry.id,false));
    if (entry.id !== base) continue;
    const active = group === base;
    const tab = selectButton(entry,entry.name,active,true);
    const row = selectButton(entry,entry.name,active,true);
    const small = document.createElement('small');
    small.textContent = entry.agent;
    row.append(small);
    tabs.push(tab);
    list.push(row);
  }
  $('tabs').replaceChildren(...tabs);
  $('modes').replaceChildren(...modes);
  $('list').replaceChildren(...list);
  if (first) $('tabs').querySelector('[aria-current=true]')?.scrollIntoView({block:'nearest',inline:'nearest'});
  const running = !!item.running;
  text('state', running ? owned ? item.busy ? 'active' : 'running' : 'view only' : item.run ? 'ended' : 'ready');
  show('empty', !item.run);
  show('screen', !!item.run);
  if (!item.run) {
    $('empty').querySelector('h2').textContent = item.name;
    $('empty').querySelector('p').textContent = item.agent === 'shell' ? 'full shell access on the host' : 'new chat on ' + location.hostname;
  }
  if (!running) clearStop();
  show('stop',running && owned);
  show('dock',running || !!item.run);
  show('keys',running && owned);
  show('composer',running && owned);
  show('take',running && !owned);
  $('take').disabled = !!local;
  text('take', local ? 'keyboard in use on computer' : 'take control');
  $('start').disabled = false;
  text('start',(item.run ? 'restart ' : 'start ') + item.agent);
  if (!running) (item.run ? $('dock') : $('empty')).append($('start'));
  show('start',!running);
  resizeDraft();
  measure();
}

function toggleList(open) {
  show('list',open);
  $('all').setAttribute('aria-expanded',String(open));
}
$('all').onclick = () => toggleList($('list').hidden);
$('surface').addEventListener('pointerdown',() => toggleList(false));
$('signout').onclick = () => {
  gate('locked');
  $('unlock').disabled = true;
  sessionStorage.setItem('locked', 'yes');
  auth('lock').catch(() => text('message','offline · locked here. server access expires after inactivity.'))
    .finally(() => { $('unlock').disabled = false; });
};
$('start').onclick = () => {
  if (send('start',dimensions())) $('start').disabled = true;
};
$('take').onclick = () => send('take',dimensions());
$('follow').onclick = () => terminal?.scrollToBottom();
function clearStop() {
  confirming = false;
  text('stop','stop');
  show('cancel',false);
}
$('cancel').onclick = clearStop;
$('stop').onclick = () => {
  if (confirming) { send('stop'); clearStop(); return; }
  confirming = true;
  text('stop','end now');
  show('cancel',true);
};

function type(value) {
  if (!owned || !value) return false;
  if (ctrl) {
    if (/^[a-z]$/i.test(value)) value = String.fromCharCode(value.toUpperCase().charCodeAt(0)-64);
    control(false);
  }
  if (!send('input',{text:value})) return false;
  terminal.scrollToBottom();
  return true;
}
function control(on) {
  ctrl = on;
  document.querySelector('[data-key=ctrl]').setAttribute('aria-pressed',String(ctrl));
}
const keys = {esc:'\x1b',tab:'\t',up:'\x1b[A',down:'\x1b[B',right:'\x1b[C',left:'\x1b[D',enter:'\r'};
$('keys').onpointerdown = e => e.preventDefault();
$('keys').onclick = e => {
  const k = e.target.dataset.key;
  if (k === 'ctrl') { control(!ctrl); if (ctrl) $('draft').focus(); }
  else if (keys[k]) type(keys[k]);
};
$('raw').onclick = () => terminal?.focus();
function resizeDraft() {
  const d = $('draft');
  d.style.height = 'auto';
  d.style.height = Math.min(d.scrollHeight,130) + 'px';
  $('send').disabled = !d.value.trim() || !owned;
}
$('draft').onbeforeinput = event => {
  if (ctrl && event.cancelable && /^[a-z]$/i.test(event.data || '')) {
    event.preventDefault();
    type(event.data);
  }
};
$('draft').oninput = () => {
  control(false);
  resizeDraft();
};
$('draft').onkeydown = event => {
  if (event.key === 'Enter' && (event.metaKey || event.ctrlKey) && !event.isComposing) {
    event.preventDefault();
    $('composer').requestSubmit();
  }
};
$('composer').onsubmit = e => {
  e.preventDefault();
  const d = $('draft');
  if (!d.value.trim() || !owned) return;
  if (/[\x00-\x08\x0b-\x1f\x7f]/.test(d.value) || new TextEncoder().encode(d.value).length > 16000) {
    return notice('remove control characters or shorten the message');
  }
  if (d.value.includes('\n') && !terminal.modes.bracketedPasteMode) {
    return notice('this terminal needs one line at a time');
  }
  const value = terminal.modes.bracketedPasteMode ? '\x1b[200~'+d.value+'\x1b[201~' : d.value;
  if (type(value+'\r')) {
    d.value = '';
    drafts.delete(current);
    resizeDraft();
    d.focus();
  }
};

for (const name of ['pointerdown','keydown','input']) {
  document.addEventListener(name,() => {
    if (socket?.readyState !== 1) return;
    if (Date.now()-lastPulse > 15000) {
      lastPulse = Date.now();
      send('active');
    }
    lastActivity = Date.now();
  });
}
document.addEventListener('visibilitychange',() => {
  document.body.classList.toggle('veiled',document.hidden);
  if (!document.hidden && socket && Date.now()-lastFrame>10000) {
    show('screen',false);
    connect(current);
  }
});
setInterval(() => {
  if (socket && Date.now()-lastActivity>300000) $('signout').click();
  else if (!document.hidden && socket && Date.now()-lastFrame>20000) connect(current);
},5000);
if (!window.PublicKeyCredential) {
  text('message','open in a browser with passkey support');
  show('unlock',false);
} else if (sessionStorage.getItem('locked') && !invitation) {
  gate('locked');
} else if (invitation) {
  gate('pair this device with your computer');
} else {
  auth('check').then(enter).catch(() => gate('use your passkey to continue'));
}

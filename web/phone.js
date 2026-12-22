'use strict';

const el = id => document.getElementById(id);
const errors = {
  403: 'Проверьте номер и пароль SIP',
  404: 'Такого номера нет',
  408: 'Нет ответа',
  480: 'Телефон не в сети',
  481: 'Вызов уже недоступен или его состояние изменилось',
  486: 'Номер занят',
  603: 'Вызов отклонён',
  487: 'Вызов отменён',
  488: 'Не удалось согласовать звук. Проверьте WebRTC и поддержку G.711 PCMU.',
  502: 'Не удалось установить соединение',
  503: 'АТС временно недоступна'
};
let socket, context, call, ringtone;
let extension = '';
el('server').textContent = location.host;
function notice(text, error = false) {
  el('notice').textContent = text;
  el('notice').classList.toggle('error', error);
}
function send(type, fields = {}) {
  if (socket?.readyState === WebSocket.OPEN) socket.send(JSON.stringify({ type, ...fields }));
}
function oscillator(frequency, volume, destination) {
  const wave = context.createOscillator();
  const gain = context.createGain();
  wave.frequency.value = frequency;
  gain.gain.value = volume;
  wave.connect(gain).connect(destination);
  wave.start();
  return wave;
}
function ring(incoming) {
  stopRing();
  const beep = () => {
    const wave = oscillator(incoming ? 740 : 425, 0.05, context.destination);
    wave.stop(context.currentTime + (incoming ? 0.35 : 0.8));
  };
  beep();
  ringtone = setInterval(beep, incoming ? 1500 : 4000);
}
function stopRing() {
  clearInterval(ringtone);
}
function finish(text, error = false) {
  if (!call) return;
  const current = call;
  call = null;
  stopRing();
  clearInterval(current.timer);
  current.tone?.stop();
  current.stream?.getTracks().forEach(t => t.stop());
  current.pc?.close();
  current.node?.disconnect();
  current.audio?.close();
  el('remote').srcObject = null;
  el('call').hidden = true;
  el('dialer').hidden = false;
  el('exit').disabled = false;
  document.title = 'Телефон · do-zvon';
  notice(text, error);
}
function logout(text = '') {
  socket?.close();
  socket = null;
  finish('');
  extension = '';
  el('line').hidden = el('exit').hidden = true;
  el('signin').hidden = el('login-button').disabled = false;
  el('pass').value = el('target').value = '';
  el('tone').checked = false;
  notice(text, !!text);
}
el('exit').onclick = () => logout();
window.addEventListener('pagehide', () => logout());

el('signin').onsubmit = event => {
  event.preventDefault();
  if (!isSecureContext || !window.RTCPeerConnection) {
    notice('Откройте телефон через HTTPS или 127.0.0.1 в браузере с WebRTC.', true);
    return;
  }
  context ??= new AudioContext();
  context.resume();
  notice('Подключение…');
  el('login-button').disabled = true;
  const url = new URL('/phone/socket', location.href);
  url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const conn = socket = new WebSocket(url);
  conn.onopen = () => {
    if (socket !== conn) return;
    send('login', { number: el('user').value, password: el('pass').value, local_audio: !!context.audioWorklet });
    el('pass').value = '';
  };
  conn.onmessage = e => {
    if (socket === conn) receive(JSON.parse(e.data));
  };
  conn.onclose = () => {
    if (socket === conn) logout(extension ? 'Регистрация завершена. Подключитесь снова.' : 'Нет связи с АТС или звонки отключены.');
  };
};

function begin(id, number, incoming) {
  notice('');
  call = { id, number, incoming };
  el('exit').disabled = el('dialer').hidden = true;
  el('call').hidden = false;
  el('peer').textContent = number;
  el('phase').textContent = incoming ? 'Входящий вызов' : 'Подключение…';
  el('answer').hidden = !incoming;
  el('call-tools').hidden = true;
  el('destination').value = '';
  el('mute').hidden = el('sound').hidden = true;
  el('hangup').textContent = incoming ? 'Отклонить' : 'Отменить';
  el('source').textContent = el('tone').checked ? 'Тестовый тон · микрофон выключен' : '';
  if (incoming) {
    document.title = 'Входящий · ' + number;
    ring(true);
  }
}

function receive(msg) {
  if (msg.type === 'error') return logout(errors[msg.code] || 'Ошибка подключения');
  if (msg.type === 'ready') {
    extension = msg.number;
    el('extension').textContent = extension + ' · В сети';
    el('domain-name').textContent = msg.domain;
    el('rec').hidden = !msg.recording;
    el('pickup').hidden = !msg.pickup;
    el('claim').querySelector('summary').textContent = msg.pickup ? 'Парковка и перехват' : 'Парковка';
    el('claim-note').textContent = msg.pickup
      ? 'В поле выше укажите номер коллеги из группы. Для своей парковки оставьте поле пустым. Затем ответьте на вызов.'
      : 'Можно вернуть свой припаркованный вызов. Для этого ответьте на обратный звонок.';
    el('signin').hidden = true;
    el('line').hidden = el('exit').hidden = false;
    notice('');
    el('target').focus();
    return;
  }
  if (msg.type === 'incoming') {
    if (call) return send('hangup', { id: msg.id });
    return begin(msg.id, msg.number, true);
  }
  if (msg.type === 'control-result') {
    if (msg.id && msg.id !== call?.id) return;
    if (call) call.parking = false;
    if (!msg.code) return notice('Ожидайте входящего вызова');
    return notice(msg.code === 403 ? 'Операция недоступна для этого номера' : errors[msg.code] || 'Не удалось выполнить действие', true);
  }
  if (!call || call.id !== msg.id) return;
  const current = call;
  switch (msg.type) {
    case 'state':
      showControls(msg.state, msg.number);
      if (msg.code) notice((errors[msg.code] || 'Соединение не удалось') + '. Исходный разговор восстановлен.', true);
      break;
    case 'sdp':
      current.localAudio = msg.local_audio;
      current.pc.setRemoteDescription({ type: 'answer', sdp: msg.sdp })
        .catch(() => { if (!current.localAudio) fail(current, errors[488]); });
      break;
    case 'local-audio':
      connectLocalAudio(current);
      break;
    case 'samples':
      if (current.node && msg.samples) {
        const bytes = Uint8Array.from(atob(msg.samples), ch => ch.charCodeAt(0));
        current.node.port.postMessage(new Int16Array(bytes.buffer), [bytes.buffer]);
      }
      break;
    case 'ringing':
      el('phase').textContent = 'Вызов…';
      ring(false);
      break;
    case 'connected': {
      stopRing();
      showControls('talk', current.number);
      el('hangup').textContent = 'Завершить';
      el('mute').hidden = false;
      el('mute').textContent = current.tone ? 'Выключить тон' : 'Выключить микрофон';
      const start = Date.now();
      const tick = () => {
        const sec = Math.floor((Date.now() - start) / 1000);
        el('phase').textContent = Math.floor(sec / 60) + ':' + String(sec % 60).padStart(2, '0');
      };
      tick();
      current.timer = setInterval(tick, 500);
      break;
    }
    case 'end':
      finish(msg.code ? errors[msg.code] || 'Ошибка SIP ' + msg.code : current.parking ? 'Вызов на парковке ' + extension + '. Возврат через минуту.' : current.timer ? 'Разговор завершён' : 'Вызов завершён', !!msg.code);
  }
}

function showControls(state, peer) {
  const direct = state === 'talk' || state === 'hold';
  call.parking = false;
  notice('');
  el('call-tools').hidden = false;
  el('peer').textContent = state === 'conference' ? 'Конференция' : peer || call.number;
  el('call-state').textContent = {
    hold: 'Абонент слышит музыку', waiting: 'Вас поставили на удержание',
    dialing: 'Вызываем коллегу. Абонент на удержании.',
    consulting: 'Разговор с коллегой. Абонент вас не слышит.',
    guest: 'Консультация с коллегой', parked: 'Вызов на парковке',
    conference: 'В разговоре три участника'
  }[state] || '';
  el('hold').hidden = state !== 'talk';
  el('park').hidden = el('transfer').hidden = !direct;
  el('complete').hidden = el('conference').hidden = state !== 'consulting';
  el('resume').hidden = !['hold', 'dialing', 'consulting'].includes(state);
  el('hangup').textContent = ['consulting', 'dialing'].includes(state) ? 'Завершить все вызовы' : 'Завершить';
}

for (const state of ['hold', 'resume', 'park', 'consult', 'blind', 'complete', 'conference', 'pickup', 'retrieve']) {
  el(state).onclick = () => {
    const idle = state === 'pickup' || state === 'retrieve';
    const input = el(idle ? 'target' : 'destination');
    let number = input.value;
    if (state === 'retrieve' && (!number || el('pickup').hidden)) number = extension;
    if (idle || state === 'consult' || state === 'blind') {
      if (!/^[0-9]{2,12}$/.test(number) || (number === extension && state !== 'retrieve')) {
        input.focus();
        return notice('Укажите внутренний номер', true);
      }
    }
    notice('');
    if (state === 'park') {
      call.parking = true;
      el('target').value = '';
    }
    send('control', { id: call?.id, state, number });
  };
}

function fail(current, text) {
  if (current !== call) return;
  send('hangup', { id: current.id });
  finish(text, true);
}
async function connectLocalAudio(current) {
  current.pc.close();
  current.pc = null;
  el('remote').srcObject = null;
  el('sound').hidden = true;
  try {
    const audio = current.audio = new AudioContext({ sampleRate: 8000 });
    await audio.resume();
    await audio.audioWorklet.addModule('/local-audio.js');
    if (call !== current) return;
    const node = current.node = new AudioWorkletNode(audio, 'local-audio', {
      channelCount: 1, channelCountMode: 'explicit', outputChannelCount: [1]
    });
    audio.createMediaStreamSource(current.stream).connect(node).connect(audio.destination);
    node.onprocessorerror = () => fail(current, 'Ошибка обработки звука');
    node.port.onmessage = ({ data }) => {
      if (call !== current || !current.timer || socket.bufferedAmount > 8192) return;
      send('samples', { id: current.id, samples: btoa(String.fromCharCode(...new Uint8Array(data))) });
    };
    el('source').textContent = [el('source').textContent, 'Звук через WebSocket'].filter(Boolean).join(' · ');
    send('audio-ready', { id: current.id });
  } catch {
    fail(current, 'Не удалось запустить звук через WebSocket');
  }
}
async function connect() {
  const current = call;
  stopRing();
  el('answer').hidden = true;
  el('phase').textContent = 'Подключение…';
  try {
    await context.resume();
    if (call !== current) return;
    if (el('tone').checked) {
      const dest = context.createMediaStreamDestination();
      current.tone = oscillator(current.incoming ? 660 : 440, 0.22, dest);
      current.stream = dest.stream;
    } else {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      if (call !== current) return stream.getTracks().forEach(track => track.stop());
      current.stream = stream;
    }
    const pc = current.pc = new RTCPeerConnection({ iceServers: [] });
    pc.ontrack = e => {
      if (current !== call || current.pc !== pc) return;
      el('remote').srcObject = new MediaStream([e.track]);
      el('remote').play().catch(() => { if (current === call && current.pc === pc) el('sound').hidden = false; });
    };
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'failed' && current.pc === pc && (!current.localAudio || current.timer)) {
        fail(current, 'Соединение WebRTC потеряно');
      }
    };
    const track = current.stream.getAudioTracks()[0];
    track.onended = () => fail(current, 'Микрофон отключён');
    pc.addTrack(track, current.stream);
    await pc.setLocalDescription(await pc.createOffer());
    if (call !== current) return;
    send(current.incoming ? 'answer' : 'dial', {
      id: current.id, number: current.number, sdp: pc.localDescription.sdp
    });
  } catch {
    fail(current, 'Не удалось подключить звук. Проверьте микрофон и разрешение на его использование.');
  }
}
el('dialer').onsubmit = event => {
  event.preventDefault();
  if (call) return;
  if (el('target').value === extension) return notice('Введите номер другого абонента', true);
  begin(crypto.randomUUID(), el('target').value, false);
  connect();
};
el('answer').onclick = connect;
el('hangup').onclick = () => {
  send('hangup', { id: call.id });
  finish(call.timer ? 'Разговор завершён' : 'Вызов завершён');
};
el('mute').onclick = () => {
  const track = call.stream.getAudioTracks()[0];
  track.enabled = !track.enabled;
  el('mute').textContent = (track.enabled ? 'Выключить ' : 'Включить ') + (call.tone ? 'тон' : 'микрофон');
};
el('sound').onclick = async () => {
  await el('remote').play();
  el('sound').hidden = true;
};
for (const digit of '1234567890') {
  const key = document.createElement('button');
  key.type = 'button';
  key.className = 'secondary';
  key.textContent = digit;
  key.onclick = () => {
    if (el('target').value.length < 12) el('target').value += digit;
  };
  el('pad').insertBefore(key, el(digit === '0' ? 'back' : 'clear'));
}
el('clear').onclick = () => { el('target').value = ''; };
el('back').onclick = () => { el('target').value = el('target').value.slice(0, -1); };

'use strict';

const liveStates = {
  talk: 'Разговор', hold: 'Удержание', dialing: 'Вызов коллеги',
  parked: 'Парковка', consulting: 'Консультация', conference: 'Конференция'
};
const liveModes = { listen: 'Слушать', whisper: 'Подсказать', barge: 'Участвовать' };
let liveStream;
let liveSnapshot;

function liveButton(text, handler) {
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = text;
  button.className = 'secondary';
  button.onclick = handler;
  return button;
}

async function liveAction(row, action, side, target) {
  const text = action === 'transfer'
    ? 'Вместо ' + side + ' вызвать ' + target + '? После ответа перевод завершится автоматически.'
    : 'Завершить разговор ' + row.from + ' и ' + row.to + ' для всех участников?';
  if (!confirm(text)) return;
  el('live-error').textContent = '';
  try {
    await api('live/' + row.id, { method: 'POST', body: JSON.stringify({ action, side, target }) });
  } catch {
    el('live-error').textContent = 'Команда не выполнена. Проверьте состояние звонка и доступность номера.';
  }
}

function liveRow(row) {
  const item = document.createElement('article');
  const heading = document.createElement('div');
  heading.className = 'section-heading';
  const title = document.createElement('strong');
  title.textContent = [row.from, row.to, row.third].filter(Boolean).join(row.third ? ' + ' : ' → ');
  const time = document.createElement('time');
  time.dateTime = row.started;
  heading.append(title, time);
  const status = document.createElement('p');
  status.textContent = liveStates[row.state] + ' · ' + { off: 'Без записи', on: 'Запись включена', failed: 'Сбой записи' }[row.recording];
  const actions = document.createElement('div');
  actions.className = 'controls';
  if (row.state === 'talk') {
    const side = document.createElement('select');
    side.setAttribute('aria-label', 'Управляемая сторона');
    for (const n of [row.to, row.from]) side.add(new Option('Оператор · ' + n, n));
    if (can('live.transfer') || can('live.whisper')) actions.append(side);
    for (const [mode, label] of Object.entries(liveModes)) {
      if (can('live.' + mode)) actions.append(liveButton(label, () => connectLive(row, mode, side.value)));
    }
    if (can('live.transfer')) {
      const input = document.createElement('input');
      input.setAttribute('aria-label', 'Номер для перевода');
      input.placeholder = 'Кому перевести';
      input.inputMode = 'numeric';
      input.maxLength = 12;
      actions.append(input, liveButton('Перевести', () => {
        if (!/^[0-9]{2,12}$/.test(input.value) || [row.from, row.to].includes(input.value)) {
          el('live-error').textContent = 'Введите номер другого абонента.';
          return input.focus();
        }
        liveAction(row, 'transfer', side.value, input.value);
      }));
    }
  }
  if (can('live.hangup')) {
    const end = liveButton('Завершить', () => liveAction(row, 'hangup'));
    end.classList.add('end');
    actions.append(end);
  }
  item.append(heading, status);
  if (actions.childElementCount) item.append(actions);
  return item;
}

async function pollLive() {
  const list = el('live-list');
  const signal = session.signal;
  try {
    const rows = await api('live');
    if (signal.aborted) return;
    const snapshot = JSON.stringify(rows);
    if (liveSnapshot !== snapshot) {
      liveSnapshot = snapshot;
      list.replaceChildren(...rows.map(liveRow));
      if (!rows.length) list.textContent = 'Сейчас нет активных звонков';
      el('live-count').textContent = 'На линии · ' + rows.length;
    }
    for (const time of list.querySelectorAll('time')) {
      time.textContent = durationText(Math.max(0, Date.now() - Date.parse(time.dateTime)));
    }
  } catch {
    liveSnapshot = null;
    list.textContent = 'Нет данных от АТС';
    el('live-count').textContent = '';
  }
  if (!signal.aborted) setTimeout(() => { if (!signal.aborted) pollLive(); }, 1000);
}

function disconnectLive(message = '') {
  const stream = liveStream;
  liveStream = null;
  stream?.socket?.close();
  stream?.mic?.getTracks().forEach(track => track.stop());
  stream?.node?.disconnect();
  stream?.context?.close();
  el('live-audio').hidden = true;
  el('live-error').textContent = message;
}

async function connectLive(row, mode, side) {
  disconnectLive();
  const stream = liveStream = {};
  el('live-audio').hidden = false;
  el('live-mode').textContent = 'Подключение…';
  try {
    const audio = stream.context = new AudioContext({ sampleRate: 8000 });
    await audio.resume();
    await audio.audioWorklet.addModule('/local-audio.js');
    if (stream !== liveStream) return;
    const node = stream.node = new AudioWorkletNode(audio, 'local-audio', {
      channelCount: 1, channelCountMode: 'explicit', outputChannelCount: [1]
    });
    if (mode !== 'listen') {
      const mic = await navigator.mediaDevices.getUserMedia({ audio: true });
      if (stream !== liveStream) return mic.getTracks().forEach(track => track.stop());
      stream.mic = mic;
      mic.getAudioTracks()[0].onended = () => {
        if (liveStream === stream) disconnectLive('Микрофон отключён.');
      };
      audio.createMediaStreamSource(mic).connect(node);
    }
    node.connect(audio.destination);
    const url = new URL('/live/socket', location.href);
    url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = stream.socket = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    ws.onopen = () => ws.send(JSON.stringify({ token, id: row.id, mode, side }));
    ws.onmessage = event => {
      if (liveStream !== stream) return;
      if (!stream.ready) {
        stream.ready = true;
        const description = mode === 'listen' ? 'Прослушивание · микрофон выключен'
          : mode === 'whisper' ? 'Вас слышит только ' + side : 'Вас слышат оба участника';
        el('live-mode').textContent = row.from + ' → ' + row.to + ' · ' + description;
      }
      node.port.postMessage(new Int16Array(event.data), [event.data]);
    };
    if (mode !== 'listen') node.port.onmessage = ({ data }) => {
      if (liveStream === stream && stream.ready && ws.readyState === WebSocket.OPEN && ws.bufferedAmount < 3200) ws.send(data);
    };
    ws.onclose = () => {
      if (liveStream === stream) disconnectLive(stream.ready ? 'Подключение завершено.' : 'Подключение недоступно. Проверьте права и состояние звонка.');
    };
  } catch {
    if (liveStream === stream) disconnectLive('Не удалось подключить звук. Проверьте HTTPS и разрешение на микрофон.');
  }
}

el('live-stop').onclick = () => disconnectLive();
window.addEventListener('pagehide', () => disconnectLive());

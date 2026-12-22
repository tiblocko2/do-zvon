'use strict';

const filters = el('history-filter');
const results = new Map(Array.from(filters.elements.result.options, item => [item.value, item.text]));
const directions = { internal: 'Внутренний', incoming: 'Входящий', outgoing: 'Исходящий' };
const recordingStates = { off: 'Без записи', pending: 'Сохранение…', saved: 'Запись сохранена', failed: 'Сбой записи' };
const changes = {
  live_transfer: 'Перевод из портала', live_hangup: 'Завершение из портала', live_listen: 'Прослушивание',
  live_whisper: 'Подсказка оператору', live_barge: 'Участие', live_disconnect: 'Супервизор отключился',
  started: 'Начало вызова', ringing: 'Идёт вызов', answered: 'Ответ',
  recording: 'Запись включена', saved: 'Запись сохранена', recording_failed: 'Сбой записи',
  hold: 'Удержание', resume: 'Возврат к разговору', consult: 'Консультация', blind: 'Слепой перевод',
  transfer: 'Перевод подтверждён', conference: 'Конференция', pickup: 'Перехват', park: 'Парковка',
  recall: 'Возврат с парковки', retrieve: 'Снятие с парковки', ended: 'Завершение вызова'
};
const reasons = {
  admin: 'Завершено из портала',
  switch: 'Смена участников',
  caller: 'Завершил звонящий', callee: 'Завершил ответивший', cancel: 'Отменил звонящий',
  no_ack: 'Нет подтверждения ответа', error: 'Ошибка соединения', limit: 'Достигнут лимит времени'
};
let query = new URLSearchParams();
let cursors = [''];
let nextCursor;
let historyRequest;
let historySnapshot;
let recentAudio = new Map();

function durationText(ms) {
  const seconds = Math.floor(ms / 1000);
  return Math.floor(seconds / 60) + ':' + String(seconds % 60).padStart(2, '0');
}

function historyRow(row) {
  const item = document.createElement('details');
  item.dataset.id = row.call_id;
  const summary = document.createElement('summary');
  function column(text, note, style = '') {
    const cell = document.createElement('span');
    const label = document.createElement('small');
    cell.className = style;
    cell.textContent = text;
    label.textContent = note;
    cell.append(label);
    summary.append(cell);
  }
  const date = new Date(row.started);
  const title = row.third ? [row.from, row.to, row.third].join(' + ') : row.from + ' → ' + row.to;
  column(title, row.third ? 'Конференция' : directions[row.direction]);
  column(clock.format(date), date.toLocaleDateString('ru-RU'));
  const state = results.get(row.result);
  column(row.missed ? 'Пропущен · ' + state : state, recordingStates[row.recording],
    row.missed || row.recording === 'failed' ? 'missed' : row.result);
  column('Всего ' + durationText(row.duration_ms), 'Разговор ' + durationText(row.talk_ms));
  const timeline = document.createElement('div');
  timeline.className = 'timeline';
  if (row.held_ms) {
    const held = document.createElement('p');
    held.textContent = 'На удержании · ' + durationText(row.held_ms);
    timeline.append(held);
  }
  for (const ev of row.events) {
    const line = document.createElement('p');
    const text = reasons[ev.reason] || changes[ev.kind];
    line.textContent = [clock.format(new Date(ev.at)), text, ev.actor, ev.target, ev.code && 'SIP ' + ev.code].filter(Boolean).join(' · ');
    timeline.append(line);
  }
  const recording = recentAudio.get(row.recording_id);
  if (row.recording_id && (recording || principal.scope === 'branch')) {
    const file = recording || { ...row, id: row.recording_id };
    const button = document.createElement('button');
    button.className = 'secondary';
    button.type = 'button';
    if (can('recordings.play')) {
      button.textContent = 'Слушать запись';
      button.onclick = () => playRecord(file, title);
    } else if (can('recordings.download')) {
      button.textContent = 'Скачать WAV';
      button.onclick = () => downloadRecord(file, button, 'history-error');
    }
    timeline.append(button);
  }
  item.append(summary, timeline);
  return item;
}

function updateHistory(enabled, records) {
  recentAudio = new Map((records || []).map(row => [row.id, row]));
  const own = principal.scope === 'own';
  filters.hidden = !enabled || (own && !principal.number);
  el('history-hint').textContent = !enabled ? 'История выключена. Для сбора событий подключите Event Logger.'
    : own && !principal.number ? 'Для просмотра истории нужен личный SIP-номер.'
    : own ? 'Вызовы номера ' + principal.number + ' с момента привязки. Направление указано для этого номера.'
    : 'Для входящих и исходящих вызовов укажите номер, относительно которого искать.';
  if (!filters.hidden && !historyRequest) loadHistory();
}

async function loadHistory() {
  historyRequest?.abort();
  const request = historyRequest = new AbortController();
  const params = new URLSearchParams(query);
  if (cursors.at(-1)) params.set('before', cursors.at(-1));
  try {
    const data = await api('history?' + params, { signal: AbortSignal.any([request.signal, session.signal]) });
    if (request.signal.aborted) return;
    el('history-error').textContent = '';
    const snapshot = JSON.stringify([data, cursors.length, [...recentAudio.keys()]]);
    if (historySnapshot === snapshot) return;
    historySnapshot = snapshot;
    nextCursor = data.next;
    const list = el('history-list');
    const expanded = new Set(Array.from(list.querySelectorAll('details[open]'), item => item.dataset.id));
    list.replaceChildren(...data.rows.map(row => {
      const item = historyRow(row);
      item.open = expanded.has(row.call_id);
      return item;
    }));
    if (!data.rows.length) list.textContent = 'Звонков по этим условиям нет';
    el('history-count').textContent = data.rows.length ? 'На странице · ' + data.rows.length : '';
    el('history-pages').hidden = !nextCursor && cursors.length === 1;
    el('older').disabled = !nextCursor;
    el('newer').disabled = cursors.length === 1;
  } catch (error) {
    if (request.signal.aborted) return;
    el('history-error').textContent = 'Не удалось обновить историю. Проверьте связь с Event Logger.';
  } finally {
    if (historyRequest === request) historyRequest = null;
  }
}

filters.onsubmit = event => {
  event.preventDefault();
  const params = new URLSearchParams(new FormData(filters));
  if (params.get('direction') && !params.get('number') && principal.scope === 'branch') {
    el('history-error').textContent = 'Для выбора направления укажите номер.';
    filters.elements.number.focus();
    return;
  }
  if (params.get('until') && params.get('since') > params.get('until')) {
    el('history-error').textContent = 'Начало периода должно быть не позже конца.';
    return;
  }
  for (const key of ['since', 'until']) {
    if (!params.get(key)) continue;
    const date = new Date(params.get(key) + 'T00:00:00');
    if (key === 'until') date.setDate(date.getDate() + 1);
    params.set(key, date.toISOString());
  }
  cursors = [''];
  query = params;
  loadHistory();
};
filters.onreset = () => {
  cursors = [''];
  query = new URLSearchParams();
  loadHistory();
};
el('newer').onclick = () => { cursors.pop(); loadHistory(); };
el('older').onclick = () => { cursors.push(nextCursor); loadHistory(); };

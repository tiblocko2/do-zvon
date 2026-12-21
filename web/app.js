const el = id => document.getElementById(id);
const number = new Intl.NumberFormat('ru-RU');
const clock = new Intl.DateTimeFormat('ru-RU', { timeStyle: 'medium' });
const services = ['calls', 'event_logger', 'recording'];
let token = '';
let session;
let timer;
let pendingRefresh;
let lastAccounts;
let lastRecords;

async function api(path, { signal = session.signal, audio = false, ...options } = {}) {
  const response = await fetch('/api/' + path, {
    signal: AbortSignal.any([signal, AbortSignal.timeout(audio ? 120000 : 10000)]),
    ...options,
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
  });
  if (response.status === 401) throw new Error('Ключ администратора не принят');
  if (response.status === 409) throw new Error('Этот номер уже занят');
  if (response.status === 403) throw new Error('Регистрация телефонов отключена в подписке');
  if (response.status === 422) throw new Error('Достигнут лимит номеров филиала');
  if (response.status === 400 && path === 'config') throw new Error('Укажите SIP-домен в формате branch1.pbx.test');
  if (!response.ok) throw new Error(`Ошибка сервера (${response.status})`);
  if (audio) return response.blob();
  return response.status === 204 ? null : response.json();
}

function status(id, active, text) {
  const item = el(id);
  item.classList.toggle('active', active);
  if (item.textContent !== text) item.textContent = text;
}

function renderAccounts(accounts) {
  // Keep keyboard focus on the current row when a poll returns the same data.
  const snapshot = JSON.stringify(accounts);
  if (snapshot === lastAccounts) return;
  lastAccounts = snapshot;
  const list = el('numbers');
  list.replaceChildren();
  if (!accounts.length) list.textContent = 'В этом филиале ещё нет номеров';
  for (const { number, expires } of accounts) {
    const row = el('row').content.firstElementChild.cloneNode(true);
    row.querySelector('strong').textContent = number;
    const registration = row.querySelector('.status');
    registration.classList.toggle('active', Boolean(expires));
    registration.textContent = expires ? 'До ' + new Date(expires).toLocaleString('ru-RU') : 'Нет регистрации';
    row.querySelector('.edit').onclick = () => openEditor(number);
    row.querySelector('.remove').onclick = async event => {
      if (!confirm(`Удалить номер ${number} и его регистрацию?`)) return;
      await save(event.currentTarget, 'result', 'accounts/' + number, 'DELETE', null, `Номер ${number} удалён`);
    };
    list.append(row);
  }
}

function renderRecords(data, rows) {
  const enabled = data.capabilities.recording;
  el('record-hint').textContent = enabled
    ? 'Левый канал — звонящий, правый — ответивший. Здесь появятся последние 50 разговоров.'
    : 'Запись выключена. Для записи подключите сервер Recorder.';
  status('recording', enabled && !!rows, !enabled ? 'Выключено' : rows ? 'Подключено' : 'Нет связи');
  const failed = data.last_recording_error;
  const warning = !rows ? 'Нет связи с Recorder. Звонки продолжают работать.' : '';
  const detail = failed
    ? `Ошибок записи с запуска АТС — ${data.recording_errors}. Последняя — ${failed.from} → ${failed.to}, ${new Date(failed.started).toLocaleString('ru-RU')}.` : '';
  el('record-error').textContent = [warning, detail].filter(Boolean).join(' ');
  el('record-count').textContent = enabled && rows ? `Записей · ${rows.length}` : '';
  const snapshot = JSON.stringify(rows);
  if (lastRecords === snapshot) return;
  lastRecords = snapshot;
  el('record-list').replaceChildren();
  for (const row of rows || []) {
    const item = el('record-row').content.firstElementChild.cloneNode(true);
    const seconds = Math.floor(row.duration_ms / 1000);
    const duration = `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`;
    const title = `${row.from} → ${row.to}`;
    item.querySelector('strong').textContent = title;
    item.querySelector('p').textContent = new Date(row.started).toLocaleString('ru-RU') + ' · ' + duration;
    const [left, right] = row.packets;
    const state = item.querySelector('span');
    state.textContent = row.dropped ? `Пропуски · ${row.dropped}` : left && right ? 'Оба канала'
      : left ? 'Только левый канал' : right ? 'Только правый канал' : 'Нет RTP';
    state.className = left && right && !row.dropped ? 'status active' : 'status';
    item.querySelector('button').onclick = () => playRecord(row, title);
    el('record-list').append(item);
  }
}

const audio = el('player').querySelector('audio');
let loading;
async function playRecord(row, title) {
  loading = new AbortController();
  const signal = AbortSignal.any([loading.signal, session.signal]);
  el('record-title').textContent = title;
  el('record-detail').textContent = 'Загрузка записи…';
  audio.hidden = el('download').hidden = true;
  el('player').showModal();
  try {
    const blob = await api('recordings/' + row.id, { audio: true, signal });
    if (signal.aborted) return;
    audio.src = el('download').href = URL.createObjectURL(blob);
    el('download').download = `do-zvon-${row.from}-${row.to}-${row.id}.wav`;
    el('record-detail').textContent = `RTP-пакеты · слева ${row.packets[0]}, справа ${row.packets[1]} · пропущено при записи ${row.dropped}`;
    audio.hidden = el('download').hidden = false;
    audio.play().catch(() => {});
  } catch {
    if (!signal.aborted) el('record-detail').textContent = 'Не удалось загрузить запись';
  }
}
el('close-player').onclick = () => el('player').close();
el('player').onclose = () => {
  loading?.abort();
  audio.pause();
  URL.revokeObjectURL(audio.src);
  audio.removeAttribute('src');
  audio.load();
  el('download').removeAttribute('href');
};

function showSubscription(data, used) {
  const plan = data.subscription;
  const limit = data.accounts_limit;
  const enabled = data.capabilities.register;
  el('company').hidden = el('allocation').hidden = !plan;
  if (plan) {
    el('company').textContent = `${plan.company.name} / ${plan.branch.name}`;
    el('allocation').textContent = `Лимит компании — ${number.format(plan.account_limit)} · Филиалы — ${plan.branch_count}\u00a0из\u00a0${plan.branch_limit}`;
  }
  el('quota').textContent = `${number.format(used)} из ${number.format(limit)}`;
  el('registration').textContent = enabled
    ? 'Один телефон на номер · UDP · Digest SHA-256' : 'Регистрация телефонов отключена в подписке';
  el('create').disabled = !enabled || used >= limit;
  const warning = used >= limit ? 'Квота филиала исчерпана' : '';
  if (el('quota-warning').textContent !== warning) el('quota-warning').textContent = warning;
}

function showNode(data, accounts) {
  // Preserve the draft domain while updating the counters.
  if (el('domain').value === el('branch').textContent) el('domain').value = data.domain;
  el('branch').textContent = data.domain;
  el('sipDomain').textContent = data.domain;
  el('requests').textContent = number.format(data.requests);
  el('rejected').textContent = number.format(data.rejected);
  el('registered').textContent = number.format(accounts.filter(account => account.expires).length);
  el('address').textContent = data.sip_address;
  el('updated').textContent = `Обновлено в ${clock.format(new Date())}`;
  status('connection', true, 'Подключено');
  showSubscription(data, accounts.length);
  for (const id of services) {
    const available = data.capabilities[id];
    status(id, available, available ? 'Доступно' : 'Недоступно');
  }
  renderAccounts(accounts);
}

async function refresh(initial = false) {
  clearTimeout(timer);
  pendingRefresh?.abort();
  pendingRefresh = new AbortController();
  const { signal } = pendingRefresh;
  try {
    const [data, accounts, records] = await Promise.all([
      api('status', { signal }), api('accounts', { signal }), api('recordings', { signal }).catch(() => null)
    ]);
    if (signal.aborted) return;
    showNode(data, accounts);
    renderRecords(data, records);
  } catch (error) {
    if (signal.aborted) return;
    if (initial) throw error;
    status('connection', false, 'Связь потеряна');
    for (const id of services) status(id, false, 'Нет данных');
    el('numbers').textContent = 'Нет данных о регистрации';
    el('registered').textContent = '—';
    el('create').disabled = true;
    el('quota').textContent = el('quota-warning').textContent = '';
    lastAccounts = undefined;
  }
  timer = setTimeout(refresh, 5000);
}

function selectSection() {
  const links = document.querySelectorAll('nav a');
  const current = Array.from(links).find(link => link.hash === location.hash) || links[0];
  for (const link of links) link.removeAttribute('aria-current');
  current.setAttribute('aria-current', 'location');
}
window.addEventListener('hashchange', selectSection);

el('auth').addEventListener('submit', async event => {
  event.preventDefault();
  const button = el('auth').querySelector('button');
  button.disabled = true;
  el('auth-error').textContent = '';
  session = new AbortController();
  token = el('token').value;
  try {
    await refresh(true);
    el('token').value = '';
    el('login').hidden = true;
    el('workspace').hidden = false;
    selectSection();
    el('branch').focus();
  } catch (error) {
    token = '';
    el('auth-error').textContent = error instanceof TypeError || error.name === 'TimeoutError'
      ? 'Не удалось подключиться к узлу' : error.message;
    el('token').select();
  } finally {
    button.disabled = false;
  }
});

async function save(button, result, path, method, body, message) {
  button.disabled = true;
  el(result).textContent = '';
  try {
    await api(path, { method, body: body && JSON.stringify(body) });
    if (path === 'config') {
      el('domain').value = body.domain;
      el('branch').textContent = body.domain;
    }
    if (button === el('saveAccount')) el('editor').close();
    status(result, true, message);
    await refresh();
  } catch (error) {
    if (error.name === 'AbortError') return;
    const target = button === el('saveAccount') ? 'account-error' : result;
    status(target, false, error instanceof TypeError || error.name === 'TimeoutError'
      ? 'Нет связи с узлом. Изменение не подтверждено.' : error.message);
  } finally {
    button.disabled = false;
  }
}

el('domain').oninput = () => { el('message').textContent = ''; };
el('config').onsubmit = async event => {
  event.preventDefault();
  const domain = el('domain').value.trim().toLowerCase();
  el('domain').readOnly = true;
  await save(event.submitter, 'message', 'config', 'PUT', { domain }, 'Домен сохранён');
  el('domain').readOnly = false;
};

function openEditor(extension = '') {
  el('result').textContent = '';
  el('account-error').textContent = '';
  el('number').value = extension;
  el('number').readOnly = Boolean(extension);
  el('editor-title').textContent = extension ? 'Смена пароля' : 'Новый номер';
  el('saveAccount').textContent = extension ? 'Сохранить' : 'Создать номер';
  el('editor').showModal();
  el(extension ? 'password' : 'number').focus();
}

el('create').onclick = () => openEditor();
el('cancel').onclick = () => el('editor').close();
el('editor').onclose = () => el('account').reset();
el('editor').oncancel = event => {
  if (el('saveAccount').disabled) event.preventDefault();
};
el('account').onsubmit = async event => {
  event.preventDefault();
  const editing = el('number').readOnly;
  const number = el('number').value;
  const path = editing ? 'accounts/' + number : 'accounts';
  const message = editing ? 'Пароль изменён. Подключите телефон заново.' : `Номер ${number} создан`;
  el('cancel').disabled = true;
  await save(el('saveAccount'), 'result', path, editing ? 'PUT' : 'POST',
    { number, password: el('password').value }, message);
  el('cancel').disabled = false;
};

el('logout').onclick = () => {
  el('player').close();
  lastRecords = undefined;
  el('record-list').replaceChildren();
  token = '';
  session.abort();
  pendingRefresh.abort();
  clearTimeout(timer);
  lastAccounts = undefined;
  el('numbers').replaceChildren();
  el('workspace').hidden = true;
  el('login').hidden = false;
  for (const id of ['message', 'result', 'branch']) el(id).textContent = '';
  el('domain').value = '';
  history.replaceState(null, '', location.pathname);
  el('token').focus();
};

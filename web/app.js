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
let principal;
const can = right => principal.rights?.includes(right);

async function api(path, { signal = session.signal, audio = false, ...options } = {}) {
  const key = token;
  const response = await fetch('/api/' + path, {
    signal: AbortSignal.any([signal, AbortSignal.timeout(audio ? 120000 : 10000)]),
    ...options,
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
  });
  if (response.status === 401) {
    if (key === token && !el('workspace').hidden) endSession('Сессия завершена. Войдите заново.');
    throw new Error(path === 'login' ? 'Проверьте логин и пароль' : 'Вход не выполнен. Проверьте ключ.');
  }
  if (response.status === 429) throw new Error('Слишком много попыток. Повторите вход позже.');
  if (!response.ok && /^(users|templates)/.test(path) && [400,403,404,409].includes(response.status)) {
    throw new Error((await response.text()).trim() || 'Проверьте права и данные пользователя');
  }
  if (response.status === 409) throw new Error('Этот номер уже занят');
  if (response.status === 403) throw new Error('Действие недоступно. Проверьте права и подписку.');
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
    row.querySelector('.edit').hidden = !can('accounts.password');
    row.querySelector('.remove').hidden = !can('accounts.delete');
    row.querySelector('.edit').onclick = () => openEditor(number);
    row.querySelector('.remove').onclick = async event => {
      if (!confirm(`Удалить номер ${number} и его регистрацию? Привязки пользователей портала к номеру будут сняты.`)) return;
      await save(event.currentTarget, 'result', 'accounts/' + number, 'DELETE', null, `Номер ${number} удалён`);
    };
    list.append(row);
  }
}

function renderRecords(data, rows) {
  const enabled = data.capabilities.recording;
  const own = principal.scope === 'own';
  el('record-hint').textContent = own && !principal.number
    ? 'Личный номер ещё не назначен. Обратитесь к администратору.'
    : own && enabled ? 'Разговоры номера ' + principal.number + ' с момента привязки среди последних 50 записей филиала.'
    : enabled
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
    const title = row.third ? [row.from, row.to, row.third].join(' + ') : `${row.from} → ${row.to}`;
    item.querySelector('strong').textContent = title;
    item.querySelector('p').textContent = new Date(row.started).toLocaleString('ru-RU') + ' · ' + duration;
    const [left, right] = row.packets;
    const state = item.querySelector('span');
    state.textContent = row.dropped ? `Пропуски · ${row.dropped}` : left && right ? 'Оба канала'
      : left ? 'Только левый канал' : right ? 'Только правый канал' : 'Нет RTP';
    state.className = left && right && !row.dropped ? 'status active' : 'status';
    const button = item.querySelector('button');
    button.hidden = !can('recordings.play') && !can('recordings.download');
    if (can('recordings.play')) button.onclick = () => playRecord(row, title);
    else {
      button.textContent = 'Скачать WAV';
      button.onclick = () => downloadRecord(row, button);
    }
    el('record-list').append(item);
  }
}

async function downloadRecord(row, button, errorTarget = 'record-error') {
  button.disabled = true;
  try {
    const blob = await api('recordings/' + row.id + '?download=1', { audio: true });
    const link = document.createElement('a');
    link.href = URL.createObjectURL(blob);
    link.download = 'do-zvon-' + row.from + '-' + row.to + '-' + row.id + '.wav';
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 10000);
  } catch (error) {
    if (error.name !== 'AbortError') el(errorTarget).textContent = 'Не удалось скачать запись';
  } finally {
    button.disabled = false;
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
    audio.src = URL.createObjectURL(blob);
    el('download').onclick = () => downloadRecord(row, el('download'), 'record-detail');
    el('record-detail').textContent = row.packets
      ? `RTP-пакеты · слева ${row.packets[0]}, справа ${row.packets[1]} · пропущено при записи ${row.dropped}`
      : new Date(row.started).toLocaleString('ru-RU');
    audio.hidden = false;
    el('download').hidden = !can('recordings.download');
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
  el('download').onclick = null;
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
  status('connection', true, 'Подключено');
  if (accounts) {
    showSubscription(data, accounts.length);
    renderAccounts(accounts);
  }
  if (!can('overview.view')) return;
  el('requests').textContent = number.format(data.requests);
  el('rejected').textContent = number.format(data.rejected);
  el('registered').textContent = number.format(data.registered);
  el('address').textContent = data.sip_address;
  el('updated').textContent = `Обновлено в ${clock.format(new Date())}`;
  for (const id of services) {
    const available = data.capabilities[id];
    status(id, available, available ? 'Доступно' : 'Недоступно');
  }
  const queue = data.outbox;
  status('event_logger', !!queue?.online, !queue ? 'Выключено' : queue.online ? 'Подключено' : 'Нет связи');
  if (queue) {
    el('queue-info').textContent = `В очереди · ${queue.pending} из ${queue.limit} · Потеряно с запуска АТС · ${queue.dropped}`;
    el('queue-info').classList.toggle('blocked', queue.dropped > 0);
  }
}

async function refresh(initial = false) {
  clearTimeout(timer);
  pendingRefresh?.abort();
  pendingRefresh = new AbortController();
  const { signal } = pendingRefresh;
  try {
    const [data, accounts, records, directory] = await Promise.all([
      api(can('overview.view') ? 'status' : 'session', { signal }),
      can('accounts.view') ? api('accounts', { signal }) : null,
      can('recordings.view') ? api('recordings', { signal }).catch(() => null) : null,
      can('users.manage') ? api('users', { signal }) : null
    ]);
    if (signal.aborted) return;
    showNode(data, accounts);
    if (can('recordings.view')) renderRecords(data, records);
    if (can('history.view')) updateHistory(data.capabilities.event_logger, records);
    if (directory) renderDirectory(directory, accounts);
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
  const links = document.querySelectorAll('nav a:not([hidden])');
  const current = Array.from(links).find(link => link.hash === location.hash) || links[0];
  for (const link of links) link.removeAttribute('aria-current');
  current?.setAttribute('aria-current', 'location');
}
window.addEventListener('hashchange', selectSection);

function signInMode(admin) {
  el('auth').reset();
  el('auth-error').textContent = '';
  el('as-user').setAttribute('aria-pressed', !admin);
  el('as-admin').setAttribute('aria-pressed', admin);
  el('credentials').hidden = el('username').disabled = el('passphrase').disabled = admin;
  el('admin-key').hidden = el('token').disabled = !admin;
  el(admin ? 'token' : 'username').focus();
}
el('as-admin').onclick = () => signInMode(true);
el('as-user').onclick = () => signInMode(false);

function configurePortal(user) {
  principal = user;
  el('identity').textContent = user.name + (user.login ? ' · ' + user.login : '');
  const sections = {
    overview: 'overview.view', services: 'overview.view', settings: 'settings.manage',
    accounts: 'accounts.view', users: 'users.manage', live: 'live.view', history: 'history.view', records: 'recordings.view'
  };
  for (const [id, right] of Object.entries(sections)) {
    el(id).hidden = document.querySelector('nav a[href="#' + id + '"]').hidden = !can(right);
  }
  el('no-sections').hidden = Object.values(sections).some(can);
  el('create').hidden = !can('accounts.create');
}

el('auth').addEventListener('submit', async event => {
  event.preventDefault();
  const button = el('auth').querySelector('button');
  button.disabled = true;
  el('auth-error').textContent = '';
  session = new AbortController();
  try {
    token = el('token').disabled ? (await api('login', {
      method: 'POST', body: JSON.stringify({ login: el('username').value, password: el('passphrase').value })
    })).token : el('token').value;
    configurePortal((await api('session')).user);
    await refresh(true);
    el('auth').reset();
    el('login').hidden = true;
    el('workspace').hidden = false;
    if (can('live.view')) pollLive();
    selectSection();
    el('branch').focus();
  } catch (error) {
    token = '';
    el('auth-error').textContent = error instanceof TypeError || error.name === 'TimeoutError'
      ? 'Не удалось подключиться к узлу' : error.message;
    el(el('token').disabled ? 'passphrase' : 'token').select();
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

function endSession(message = '') {
  disconnectLive();
  session.abort();
  pendingRefresh?.abort();
  clearTimeout(timer);
  token = '';
  el('workspace').hidden = true;
  for (const dialog of document.querySelectorAll('dialog[open]')) dialog.close();
  // Discard all data, including previously rendered cards and form drafts.
  history.replaceState(null, '', location.pathname);
  if (message) sessionStorage.setItem('signed-out', message);
  location.reload();
}

el('auth-error').textContent = sessionStorage.getItem('signed-out') || '';
sessionStorage.removeItem('signed-out');
el('logout').onclick = async () => {
  el('logout').disabled = true;
  try {
    await api('session', { method: 'DELETE' });
  } catch {
    // Forget the local token even if the node is offline.
  } finally {
    endSession();
  }
};

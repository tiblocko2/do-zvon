const groups = [
  ['Телефония', [
    ['accounts.view', 'Номера и регистрации'], ['accounts.create', 'Создание номеров'],
    ['accounts.password', 'Смена SIP-паролей'], ['accounts.delete', 'Удаление номеров']
  ]],
  ['История и записи', [
    ['history.view', 'История и события звонков'],
    ['recordings.view', 'Список разговоров'], ['recordings.play', 'Прослушивание'],
    ['recordings.download', 'Скачивание WAV']
  ]],
  ['Активные звонки', [
    ['live.view', 'Просмотр звонков'], ['live.transfer', 'Перевод'], ['live.hangup', 'Завершение'],
    ['live.listen', 'Прослушивание'], ['live.whisper', 'Подсказка оператору'], ['live.barge', 'Участие']
  ]],
  ['Управление', [
    ['overview.view', 'Обзор и сервисы'], ['settings.manage', 'Смена домена'],
    ['users.manage', 'Полный доступ и пользователи']
  ]]
];

let templates = [];
let availableNumbers = [];
let directorySnapshot;
const checks = new Map();
for (const [title, rights] of groups) {
  const group = document.createElement('fieldset');
  const legend = document.createElement('legend');
  legend.textContent = title;
  group.append(legend);
  for (const [key, text] of rights) {
    const label = document.createElement('label');
    label.className = 'check';
    const input = document.createElement('input');
    input.type = 'checkbox';
    input.value = key;
    input.onchange = () => updateRights(key);
    label.append(input, text);
    checks.set(key, input);
    group.append(label);
  }
  el('permissions').append(group);
}

function renderDirectory(data, accounts) {
  availableNumbers = accounts;
  templates = data.templates;
  const snapshot = JSON.stringify(data);
  if (directorySnapshot === snapshot) return;
  directorySnapshot = snapshot;
  const list = el('directory');
  list.replaceChildren();
  if (!data.users.length) list.textContent = 'Добавьте первого пользователя. Можно начать с шаблона или назначить права вручную.';
  for (const user of data.users) {
    const row = el('user-row').content.firstElementChild.cloneNode(true);
    row.querySelector('strong').textContent = user.name;
    row.querySelector('p').textContent = [user.login, user.number && 'SIP ' + user.number].filter(Boolean).join(' · ');
    const text = row.querySelector('span');
    const preset = templates.find(t => t.name === user.template);
    const modified = preset && (preset.scope !== user.scope || preset.rights.length !== user.rights.length ||
      preset.rights.some(right => !user.rights.includes(right)));
    text.textContent = preset ? preset.name + (modified ? ' · изменён' : '') : 'Индивидуальные права';
    if (user.disabled) {
      text.textContent += ' · заблокирован';
      text.className = 'blocked';
    }
    const edit = row.querySelector('.edit');
    const remove = row.querySelector('.remove');
    if (user.login === principal.login) {
      edit.hidden = remove.hidden = true;
      text.textContent += ' · это вы';
    }
    edit.onclick = () => editUser(user);
    remove.onclick = async () => {
      if (!confirm('Удалить пользователя ' + user.login + '? Номер SIP останется в АТС.')) return;
      await save(remove, 'user-result', 'users/' + user.login, 'DELETE', null, 'Пользователь удалён');
    };
    list.append(row);
  }
}

function updateRights(key) {
  const owner = checks.get('users.manage');
  if (key && key !== 'users.manage' && key !== 'history.view' && !key.startsWith('live.')) owner.checked = false;
  if (owner.checked && key === 'users.manage') {
    for (const input of checks.values()) input.checked = true;
    el('scope').value = 'branch';
  }
  el('owner-note').hidden = !owner.checked;
  for (const group of ['accounts', 'recordings', 'live']) {
    const parent = checks.get(group + '.view');
    if (key === parent.value && !parent.checked) {
      for (const input of checks.values()) {
        if (input.value.startsWith(group + '.')) input.checked = false;
      }
    } else if (key?.startsWith(group + '.') && checks.get(key).checked) {
      parent.checked = true;
    }
  }
  const own = el('scope').value === 'own';
  for (const [right, input] of checks) {
    if (right.startsWith('live.') && right !== 'live.view') {
      input.disabled = own;
      if (own) input.checked = false;
    }
  }
  el('scope').disabled = owner.checked || !['recordings.view', 'history.view', 'live.view'].some(right => checks.get(right).checked);
  el('scope-note').textContent = el('scope').disabled ? '' : !own ? 'Выбранные права действуют для звонков всего филиала.'
    : checks.get('live.view').checked ? 'Управление и подключение доступны только для области «Весь филиал». Смена области затронет также историю и записи.'
    : el('linked-number').value ? 'Доступны звонки с момента привязки номера.'
    : 'Пока номер не выбран, история и записи будут пустыми.';
}

function selectedTemplate() {
  return templates.find(t => t.name === el('preset').value);
}

function showTemplates(name) {
  el('preset').replaceChildren(new Option('Без шаблона', ''));
  for (const template of templates) el('preset').add(new Option(template.name, template.name));
  el('preset').value = templates.some(t => t.name === name) ? name : '';
  el('remove-preset').hidden = !selectedTemplate()?.id;
}

function applyPolicy(source) {
  for (const [key, input] of checks) input.checked = !!source?.rights?.includes(key);
  el('scope').value = source?.scope || 'own';
  updateRights();
}

function policyFields() {
  return {
    rights: [...checks.values()].filter(input => input.checked).map(input => input.value),
    scope: el('scope').value
  };
}

function editUser(user) {
  el('profile').reset();
  el('custom').open = false;
  el('user-result').textContent = el('profile-error').textContent = '';
  el('user-title').textContent = user ? 'Настройки пользователя' : 'Новый пользователь';
  el('blocked').checked = !!user?.disabled;
  el('user-name').value = user?.name || '';
  el('user-login').value = user?.login || '';
  el('user-login').readOnly = !!user;
  el('user-password').required = !user;
  el('password-note').textContent = user ? 'Оставьте пароль пустым, чтобы сохранить прежний. Сохранение завершит сессии пользователя.'
    : 'Пароль от 12 символов, максимум 72 байта. Для входа в телефон нужен отдельный пароль SIP.';
  el('linked-number').replaceChildren(new Option('Без номера', ''));
  for (const { number } of availableNumbers) el('linked-number').add(new Option(number, number));
  el('linked-number').value = user?.number || '';
  showTemplates(user?.template);
  applyPolicy(user);
  el('user-editor').showModal();
  el('user-editor').scrollTop = 0;
  el('user-name').focus();
}

el('add-user').onclick = () => editUser();
el('cancel-user').onclick = () => el('user-editor').close();
el('user-editor').onclose = () => el('profile').reset();
el('user-editor').oncancel = event => {
  if (el('save-user').disabled) event.preventDefault();
};
el('scope').onchange = () => updateRights('scope');
el('linked-number').onchange = () => updateRights();
el('preset').onchange = () => {
  const preset = selectedTemplate();
  el('remove-preset').hidden = !preset?.id;
  applyPolicy(preset);
};
el('save-preset').onclick = () => submitAccess('create-template');
el('remove-preset').onclick = () => {
  if (confirm('Удалить шаблон? Права пользователей сохранятся.')) submitAccess('delete-template');
};
el('profile').onsubmit = event => {
  event.preventDefault();
  submitAccess('save-user');
};

async function submitAccess(action) {
  const buttons = el('profile').querySelectorAll('button');
  for (const button of buttons) button.disabled = true;
  el('profile-error').textContent = '';
  try {
    const policy = policyFields();
    if (action === 'save-user') {
      const login = el('user-login').value.trim();
      const editing = el('user-login').readOnly;
      await api(editing ? 'users/' + login : 'users', {
        method: editing ? 'PUT' : 'POST',
        body: JSON.stringify({
          login, name: el('user-name').value.trim(), password: el('user-password').value,
          disabled: el('blocked').checked, number: el('linked-number').value,
          template: el('preset').value, ...policy
        })
      });
      el('user-editor').close();
      status('user-result', true, editing ? 'Доступ обновлён' : 'Пользователь добавлен');
      await refresh();
    } else {
      const name = el('preset-name').value.trim();
      if (action === 'create-template') {
        if (!name) throw new Error('Введите название шаблона');
        await api('templates', { method: 'POST', body: JSON.stringify({ name, ...policy }) });
      } else {
        await api('templates/' + selectedTemplate().id, { method: 'DELETE' });
      }
      await refresh();
      showTemplates(action === 'create-template' ? name : '');
      el('custom').open = false;
      el('preset-name').value = '';
    }
  } catch (error) {
    el('profile-error').textContent = error.message;
  } finally {
    for (const button of buttons) button.disabled = false;
  }
}

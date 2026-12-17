let token = '', timer;
const el = id => document.getElementById(id);
async function api(path, options = {}) {
 const response = await fetch(path, {...options, headers: {'Authorization': `Bearer ${token}`, 'Content-Type': 'application/json'}});
 if (response.status === 409) throw new Error('Этот номер уже занят.');
 if (response.status === 422) throw new Error('Достигнут лимит в 1000 номеров.');
 if (!response.ok) throw new Error(response.status === 401 ? 'Ключ администратора не принят.' : `Ошибка сервера (${response.status}). Изменение не подтверждено.`);
 return response.status === 204 ? null : response.json();
}
async function refresh(initial = false) {
 const [data, accounts] = await Promise.all([api('/api/status'), api('/api/accounts')]);
 el('sipDomain').textContent = data.domain;
 renderAccounts(accounts);
 el('requests').textContent = data.requests; el('rejected').textContent = data.rejected; el('address').textContent = data.sip_address;
 if (initial) el('domain').value = data.domain;
 el('connection').textContent = 'Подключено к do-zvon';
}
el('auth').addEventListener('submit', async event => {
 event.preventDefault(); token = el('token').value;
 try { await refresh(true); el('token').value=''; el('login').hidden=true; el('workspace').hidden=false; el('message').textContent=''; clearInterval(timer); timer=setInterval(() => refresh().catch(() => {el('connection').textContent='Связь потеряна';}),5000); }
 catch(error) {token=''; el('message').textContent=error.message;}
});
el('config').addEventListener('submit', async event => {
 event.preventDefault(); const button=event.submitter; button.disabled=true;
 try {await api('/api/config',{method:'PUT',body:JSON.stringify({domain:el('domain').value})}); await refresh(true); el('message').textContent='Настройки сохранены и применены.';}
 catch(error) {el('message').textContent=error.message;} finally {button.disabled=false;}
});
el('logout').addEventListener('click',() => {token=''; resetAccount(); el('numbers').replaceChildren(); el('result').textContent=''; clearInterval(timer); el('workspace').hidden=true; el('login').hidden=false; el('message').textContent=''; el('connection').textContent='Нет подключения';});

function resetAccount() {
 el('account').reset();
 el('number').readOnly = false;
 el('saveAccount').textContent = 'Создать номер';
 el('cancel').hidden = true;
}
el('cancel').onclick = resetAccount;
async function changeAccount(path, options, message) {
 try {
  await api('/api/accounts'+path, options);
  resetAccount();
  el('result').textContent = message;
  await refresh();
 } catch (error) {
  el('result').textContent = error.message;
 }
}
el('account').onsubmit = async event => {
 event.preventDefault();
 const number = el('number').value, editing = el('number').readOnly;
 el('saveAccount').disabled = true;
 await changeAccount(editing ? '/'+number : '', {
  method: editing ? 'PUT' : 'POST',
  body: JSON.stringify({number, password: el('password').value})
 }, editing ? 'Пароль изменён. Подключите телефон заново.' : 'Номер '+number+' создан.');
 el('saveAccount').disabled = false;
};
function renderAccounts(accounts) {
 const list = el('numbers');
 list.replaceChildren();
 if (!accounts.length) list.textContent = 'В этом филиале пока нет номеров.';
 for (const {number, expires} of accounts) {
  const row = el('row').content.firstElementChild.cloneNode(true);
  const [id,status,edit,remove] = row.children;
  id.textContent = number;
  status.textContent = expires ? 'Регистрация до '+new Date(expires).toLocaleString() : 'Нет регистрации';
  status.className = expires ? 'online' : 'pending';
  edit.onclick = () => {
   el('number').value = number;
   el('number').readOnly = true;
   el('password').value = '';
   el('password').focus();
   el('cancel').hidden = false;
   el('saveAccount').textContent = 'Сохранить пароль';
  };
  remove.onclick = () => {
   if (confirm('Удалить номер '+number+' и его регистрацию?')) changeAccount('/'+number,{method:'DELETE'},'Номер удалён.');
  };
  list.append(row);
 }
}

let token = '', timer;
const el = id => document.getElementById(id);
async function api(path, options = {}) {
 const response = await fetch(path, {...options, headers: {'Authorization': `Bearer ${token}`, 'Content-Type': 'application/json'}});
 if (!response.ok) throw new Error(response.status === 401 ? 'Ключ администратора не принят.' : `Ошибка сервера (${response.status}). Изменение не подтверждено.`);
 return response.status === 204 ? null : response.json();
}
async function refresh(initial = false) {
 const data = await api('/api/status');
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
el('logout').addEventListener('click',() => {token=''; clearInterval(timer); el('workspace').hidden=true; el('login').hidden=false; el('message').textContent=''; el('connection').textContent='Нет подключения';});

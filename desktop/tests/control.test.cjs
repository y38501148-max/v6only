const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');

async function desktop({installed = false, enabled = false, installError, flows = [], statusError = null, busyFailures = 0, version = '2.4.0', prefs = {}, summary = {}, health = {}, diagnosis = {}} = {}) {
  const elements = new Map(), calls = [];
  function element(id) {
    if (!elements.has(id)) elements.set(id, {
      value: 'all', textContent: '', hidden: false, disabled: false, style: {},
      children: [], classList: {toggle() {}}, append(...nodes) { this.children.push(...nodes); }, replaceChildren(...nodes) { this.children = nodes; }, setAttribute() {}, addEventListener() {},
    });
    return elements.get(id);
  }
  const context = vm.createContext({
    document: {getElementById: element, querySelector: element, querySelectorAll: () => [], createElement: () => element(Symbol()), hidden: false},
    window: {__TAURI__: {core: {invoke: async (command, args) => {
      calls.push([command, args?.action]);
      if (command === 'install_service') {
        assert.equal(element('control').disabled, true, 'disable button during installation');
        if (installError) throw Error(installError);
        installed = true;
        statusError = null;
        version = '2.4.0';
        return {installed, enabled};
      }
      if (!installed) throw Error('SERVICE_MISSING: Service not installed');
      if (['status', 'pulse'].includes(args.action) && statusError) throw Error(statusError);
      if (args.action === 'enable' && busyFailures-- > 0) throw Error('SERVICE_BUSY: watcher running');
      if (args.action === 'enable') enabled = true;
      if (args.action === 'disable') enabled = false;
      if (args.action === 'status') return {installed, enabled, health, flows,version};
      if (args.action === 'preferences') return prefs;
      if (args.action === 'summary') return summary;
      if (args.action === 'diagnose') return diagnosis;
      if (args.action === 'pulse') return {health, flows};
      if (args.action === 'save_preferences') return prefs = args.preferences;
      return {};
    }}}},
    setInterval() {}, setTimeout: callback => setImmediate(callback),
  });
  vm.runInContext(fs.readFileSync(path.join(__dirname, '../ui/app.js'), 'utf8'), context);
  for (let i = 0; i < 10 && vm.runInContext('polling', context); i++) await new Promise(setImmediate);
  calls.length = 0;
  return {element, calls, report: () => vm.runInContext('reportText',context), quick: () => vm.runInContext('refresh(true)',context), page: p => vm.runInContext('showPage('+JSON.stringify(p)+')',context), click: () => element('control').onclick(), refresh: () => vm.runInContext('refresh()', context), setStatusError: e => {statusError=e}, fallback: () => element('allow-fallback').onchange()};
}

test('Install and enable completes both operations in one click', async () => {
  const app = await desktop();
  await app.click();
  assert.deepEqual(app.calls.slice(0, 2), [['install_service', undefined], ['service', 'enable']]);
  assert.equal(app.element('control').textContent, '关闭转发');
  assert.equal(app.element('control').disabled, false);
});

test('Cancelled/failed authorization shows an error and does not enable', async () => {
  const app = await desktop({installError: 'Authorization cancelled'});
  await app.click();
  assert.ok(!app.calls.some(([, action]) => action === 'enable'));
  assert.match(app.element('notice').textContent, /Authorization cancelled/);
  assert.equal(app.element('control').disabled, false);
  assert.equal(app.element('control').textContent, '安装并启用');
});

test('An installed service enables and disables without reinstalling', async () => {
  const app = await desktop({installed: true});
  await app.click();
  assert.deepEqual(app.calls[0], ['service', 'enable']);
  app.calls.length = 0;
  await app.click();
  assert.deepEqual(app.calls[0], ['service', 'disable']);
  assert.equal(app.element('control').textContent, '启用转发');
});

// Windows PowerShell 5.1 attaches extended properties to Invoke-RestMethod
// arrays. A rendering error used to reset installed=false in refresh().
test('Windows PowerShell wrapped flow arrays do not masquerade as missing service', async () => {
  for (const flows of [{value: [], Count: 0}, {value: [{host: 'v4.example', remote: '127.0.0.1:80', network: 'tcp4'}], Count: 1}]) {
    const app = await desktop({installed: true, enabled: true, flows});
    assert.equal(app.element('control').textContent, '关闭转发');
    await app.click();
    assert.deepEqual(app.calls[0], ['service', 'disable']);
    assert.ok(!app.calls.some(([command]) => command === 'install_service'));
  }
});


test('Actual PowerShell nested wrappers render domain, address, protocol and traffic', async () => {
  const flow = {host: 'video.bilivideo.com', remote: '[2001:db8::80]:443', network: 'tcp6', upload_bytes: 2048, download_bytes: 3145728};
  for (const flows of [[flow], {value:[flow],Count:1}, [{value:[flow],Count:1}]]) {
    const app = await desktop({installed:true, enabled:true, flows});
    const rows = app.element('flows-body').children;
    assert.equal(rows.length, 1);
    assert.equal(rows[0].children[0].textContent, flow.host);
    assert.equal(rows[0].children[1].textContent, flow.remote);
    assert.equal(rows[0].children[2].children[0].textContent, 'IPv6');
    assert.equal(rows[0].children[3].textContent, '↑ 2.00 KiB / ↓ 3.00 MiB');
  }
});

test('Empty nested wrapper renders empty state, never a blank IPv4 connection', async () => {
  const app = await desktop({installed:true, enabled:true, flows:[{value:[],Count:0}]});
  const rows = app.element('flows-body').children;
  assert.equal(rows.length, 1);
  assert.equal(rows[0].children[0].textContent, '暂无符合条件的连接');
});


test('Temporary status errors preserve an installed service and the stop action', async () => {
  const app = await desktop({installed:true, enabled:true});
  app.setStatusError('controller timeout');
  await app.refresh();
  assert.equal(app.element('control').textContent, '关闭转发');
  assert.equal(app.element('header-state').textContent, '状态暂时不可用');
  await app.click();
  assert.deepEqual(app.calls[app.calls.findIndex(([,a]) => a === 'disable')], ['service','disable']);
  assert.ok(!app.calls.some(([command]) => command === 'install_service'));
});

test('An unknown unavailable service offers retry without installation', async () => {
  const app = await desktop({installed:true, statusError:'SERVICE_UNAVAILABLE: starting'});
  assert.equal(app.element('control').textContent, '重试连接');
  await app.click();
  assert.ok(!app.calls.some(([command]) => command === 'install_service'));
  app.setStatusError(null);
  await app.refresh();
  assert.equal(app.element('control').textContent, '启用转发');
});

test('A stopped Windows service can be started without changing forwarding', async () => {
  for (const enabled of [false, true]) {
    const app = await desktop({installed: true, enabled, statusError: 'SERVICE_STOPPED: stopped'});
    assert.equal(app.element('control').textContent, '启动后台服务');
    assert.equal(app.element('allow-fallback').disabled, true);
    await app.quick();
    assert.ok(!app.calls.some(([name]) => name === 'install_service'), 'polling must not prompt for UAC');
    await app.click();
    assert.equal(app.calls.filter(([name]) => name === 'install_service').length, 1);
    assert.ok(!app.calls.some(([, action]) => ['enable', 'disable'].includes(action)));
    assert.equal(app.element('control').textContent, enabled ? '关闭转发' : '启用转发');
  }
});

test('A crash during polling replaces the previous toggle until SCM recovery', async () => {
  const app = await desktop({installed: true, enabled: true});
  app.setStatusError('SERVICE_STOPPED: stopped');
  await app.quick();
  assert.equal(app.calls.at(-1)[1], 'pulse');
  assert.equal(app.element('control').textContent, '启动后台服务');
  assert.equal(app.element('save-prefs').disabled, true);
  app.setStatusError('SERVICE_UNAVAILABLE: starting');
  await app.quick();
  assert.equal(app.element('control').textContent, '重试连接');
  app.setStatusError(null);
  await app.quick();
  assert.equal(app.element('control').textContent, '关闭转发');
  assert.equal(app.element('save-prefs').disabled, false);
  assert.ok(!app.calls.some(([name]) => name === 'install_service'));
});

test('Cancelling a service start leaves a retryable start button and no forwarding command', async () => {
  const app = await desktop({installed: true, statusError: 'SERVICE_STOPPED: stopped', installError: 'UAC cancelled'});
  await app.click();
  assert.match(app.element('notice').textContent, /UAC cancelled/);
  assert.equal(app.element('control').textContent, '启动后台服务');
  assert.equal(app.element('control').disabled, false);
  assert.ok(!app.calls.some(([, action]) => ['enable', 'disable'].includes(action)));
});

test('IPv4 fallback is an explicit service action and off by default', async () => {
  const app = await desktop({installed:true});
  assert.equal(app.element('allow-fallback').checked, false);
  app.element('allow-fallback').checked = true;
  await app.fallback();
  assert.deepEqual(app.calls[0], ['service','set_fallback']);
});


test('One click waits for a busy watcher and enables without a second click', async () => {
  const app=await desktop({installed:true,busyFailures:1});
  await app.click();
  assert.equal(app.calls.filter(([,a])=>a==='enable').length,2);
  assert.equal(app.element('control').textContent,'关闭转发');
  assert.equal(app.element('notice').textContent,'');
});

test('Proxy labels distinguish IPv6 and IPv4 loopback without claiming public egress', async () => {
  for (const [network,label] of [['tcp6_proxy','IPv6 本机代理'],['tcp4_proxy','IPv4 本机代理']]) {
    const app = await desktop({installed:true, enabled:true, flows:[{host:'chatgpt.com',remote:network==='tcp6_proxy'?'[::1]:7890':'127.0.0.1:7890',network,reason:'chatgpt_proxy'}]});
    assert.equal(app.element('flows-body').children[0].children[2].children[0].textContent,label);
  }
});


test('An outdated service is upgraded without toggling forwarding off', async () => {
 const app = await desktop({installed:true, enabled:true, version:'2.3.0'});
 assert.equal(app.element('control').textContent,'更新后台服务');
 await app.click();
 assert.deepEqual(app.calls[0],['install_service',undefined]);
 assert.ok(!app.calls.some(([,action])=>action==='disable'));
 assert.equal(app.element('control').textContent,'关闭转发');
});


test('A newer service is not downgraded by this desktop', async () => {
 const app=await desktop({installed:true,enabled:true,version:'2.5.0'});
 assert.equal(app.element('control').textContent,'关闭转发');
});

test('Recent connections are sorted by time instead of old cumulative traffic', async () => {
 const app=await desktop({installed:true,enabled:true,flows:[{host:'old.example',remote:'127.0.0.1:7890',network:'tcp4_proxy',time:'2026-10-10T10:00:00Z',download_bytes:999999},{host:'chatgpt.com',remote:'[::1]:7890',network:'tcp6_proxy',time:'2026-10-10T11:00:00Z',download_bytes:1}]});
 assert.equal(app.element('flows-body').children[0].children[0].textContent,'chatgpt.com');
});

test('Visible overview reads small summaries and routine refresh avoids the controller',async()=>{
 const app=await desktop({installed:true,enabled:true,prefs:{budget_mib:100},summary:{month_v4:90*1048576,today_v4:1024,reasons:{no_aaaa:90*1048576}}});
 await app.quick();
 assert.deepEqual(app.calls.map(row=>row[1]),['pulse','summary']);
 assert.equal(app.element('alert-budget').textContent,'已用 90%');
 app.page('analysis');
 assert.equal(app.element('budget-left').textContent,'10.00 MiB');
 assert.equal(app.element('breakdown').children[0].children[0].textContent,'未查到 IPv6 地址');
});

test('DNS-only state explains incomplete totals and protocol filters retain reasons',async()=>{
 const app=await desktop({installed:true,enabled:true,health:{policy:'dns-only',data_path_verified:true},flows:[
  {network:'tcp6',host:'edge.example',reason:'ipv6_required'},
  {network:'udp4',host:'192.0.2.1',reason:'dns_unknown'}
 ]});
 assert.match(app.element('connection-detail').textContent,/未计入/);
 app.element('flow-filter').value='ipv4';app.element('flow-filter').onchange();
 const rows=app.element('flows-body').children;
 assert.equal(rows.length,1);assert.equal(rows[0].children[4].textContent,'IPv6 解析异常');
});
test('Saving profile and budget is independent of the fallback action',async()=>{
 const app=await desktop({installed:true,enabled:true,summary:{month_v4:3*1048576}});
 app.element('pref-budget').value='2';
 app.element('pref-campus').value='strict';
 await app.element('preference-form').onsubmit({preventDefault(){}});
 assert.equal(app.calls[0][1],'save_preferences');
 assert.equal(app.element('alert-budget').textContent,'已用完预算');
 assert.ok(!app.calls.find(x=>x[1]==='set_fallback'));
});

test('DNS probe shows live sources and cache status without copying endpoint details', async () => {
  const app = await desktop({
    installed: true,
    diagnosis: {
      policy: 'ipv6-only-unless-no-aaaa', http_status: 403, dns_status: 'ipv6', dns_cache: 'miss', dns_scope: 'live',
      aaaa: ['2001:db8::7'], flows: [{network: 'tcp6', remote: '[2001:db8::7]:443'}],
      dns_attempts: [
        {source: '192.0.2.53', type: 'AAAA', transport: 'udp', purpose: 'network', status: 'cname', ms: 5, name: 'shop.example', cnames: ['other.example']},
        {source: '223.5.5.5', provider: 'dns.alidns.com', type: 'AAAA', transport: 'doh', purpose: 'view', status: 'cname', ms: 26, name: 'shop.example', view: '2408:8000::/24', cnames: ['edge.example']},
        {source: '223.5.5.5', provider: 'dns.alidns.com', type: 'AAAA', transport: 'doh', purpose: 'recheck', status: 'answer', ms: 58, name: 'shop.example', aaaa: ['2001:db8::7']},
      ],
    },
  });
  app.element('diagnostic-url').value = 'https://shop.example/file?token=private';
  await app.element('diagnostic-form').onsubmit({preventDefault(){}});
  const text = (n) => [n.textContent, ...n.children.map(text)].join('\n');
  const screen = text(app.element('diagnostic-result'));
  assert.match(screen, /已查到 IPv6 地址 · 新查询 · 运行中的核心/);
  assert.match(screen, /shop.example → other.example/);
  assert.match(screen, /新连接复查 · DoH · dns.alidns.com 223.5.5.5/);
  assert.match(screen, /ECS 2408:8000::\/24/);
  assert.match(screen, /2001:db8::7/);
  assert.doesNotMatch(app.report(), /shop|example|private|192\.0|223\.5|db8|alidns|2408:/);
  assert.deepEqual(JSON.parse(app.report()).protocols, ['tcp6']);
});

test('DNS conflict, partial failure and an IPv6 connection failure remain distinct', async () => {
  const app = await desktop({
    installed:true, enabled:true,
    diagnosis:{dns_status:'dns_conflict',dns_cache:'hit',dns_scope:'standalone',error:'阻止本次 IPv4 连接',dns_attempts:null},
    flows: ['dns_partial','dns_conflict','ipv6_failed_fallback'].map(reason=>({reason, network:'tcp4',host:'demo.example',remote:'192.0.2.1'})),
  });
  await app.element('diagnostic-form').onsubmit({preventDefault(){}});
  const lines=app.element('diagnostic-result').children[0].children.map(n=>n.textContent);
  assert.match(lines.join(' '),/别名不一致.*命中缓存 · 独立检测/);
  assert.deepEqual(app.element('flows-body').children.map(row=>row.children[4].textContent),
    ['部分 DNS 查询失败','CDN 别名不一致','IPv6 失败后回退 IPv4']);
});

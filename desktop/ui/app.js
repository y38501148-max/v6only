const $ = (id) => document.getElementById(id);
const invoke = window.__TAURI__?.core.invoke;
const DESKTOP_VERSION = '2.4.0';
// macOS still ships the 2.3.0 backend.
const REQUIRED_SERVICE_VERSION = /Mac/.test(window.navigator?.platform || '') ? '2.3.0' : DESKTOP_VERSION;
let needsUpgrade = false,
  preferences = null,
  summary = null,
  snapshot = null,
  lastFull = 0,
  reportText = '',
  rangeEpoch = 0;
function needsServiceUpgrade(version) {
  const found = String(version || '')
      .split('.')
      .map(Number),
    wanted = REQUIRED_SERVICE_VERSION.split('.').map(Number);
  if (found.length !== 3 || found.some((n) => !Number.isInteger(n) || n < 0)) return false;
  for (let i = 0; i < 3; i++) {
    if (found[i] !== wanted[i]) return found[i] < wanted[i];
  }
  return false;
}
let serviceState = 'unknown',
  enabled = false,
  busy = false,
  page = 'overview',
  range = 'today',
  custom = null,
  lastTotal = null,
  lastTime = null,
  polling = false,
  lastFlows = [],
  statusEpoch = 0;
function notice(s) {
  $('notice').textContent = s;
  $('notice').hidden = !s;
}
function bytes(n) {
  if (!Number.isFinite(n)) return '—';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (n >= 1024 && i < 4) {
    n /= 1024;
    i++;
  }
  return `${n.toFixed(i ? 2 : 0)} ${units[i]}`;
}
function number(r, k) {
  return Number(r[k] || 0);
}
function sums(r) {
  const v6 = number(r, 'v6_up') + number(r, 'v6_down'),
    v4 = number(r, 'v4_up') + number(r, 'v4_down');
  return {
    v6,
    v4,
    total: v6 + v4,
    up: number(r, 'v4_up') + number(r, 'v6_up'),
    down: number(r, 'v4_down') + number(r, 'v6_down'),
  };
}
function date(ts) {
  return new Date(ts * 1000).toLocaleString('zh-CN', { hour12: false });
}
async function call(action, args = {}) {
  if (!invoke) throw Error('请在 V6Only 桌面应用中打开，浏览器预览不能控制后台服务。');
  return invoke('service', { action, ...args });
}
async function controlCall(action, args = {}) {
  const until = Date.now() + 80000;
  for (;;) {
    try {
      const result = await call(action, args);
      notice('');
      return result;
    } catch (e) {
      if (!String(e).includes('SERVICE_BUSY:') || Date.now() >= until) throw e;
      notice('正在等待后台网络操作完成…');
      await new Promise((resolve) => setTimeout(resolve, 1000));
    }
  }
}
function setControl() {
  const b = $('control');
  b.disabled = busy;
  b.setAttribute('aria-busy', String(busy));
  $('allow-fallback').disabled = busy || serviceState !== 'ready';
  $('save-prefs').disabled = busy || serviceState !== 'ready' || needsUpgrade || !preferences;
  if (busy) b.textContent = '正在配置…';
  else if (serviceState === 'unknown') b.textContent = '重试连接';
  else if (serviceState === 'missing') b.textContent = '安装并启用';
  else if (serviceState === 'stopped') b.textContent = '启动后台服务';
  else if (needsUpgrade) b.textContent = '更新后台服务';
  else b.textContent = enabled ? '关闭转发' : '启用转发';
}
function showPage(p) {
  page = p;
  for (const x of document.querySelectorAll('.page')) x.hidden = x.id !== p;
  for (const b of document.querySelectorAll('nav button'))
    b.classList.toggle('selected', b.dataset.page === p);
  $('page-title').textContent = {
    overview: '网络概览',
    analysis: 'IPv4 分析',
    settings: '网络策略',
    traffic: '流量记录',
    diagnose: '连接检测',
    logs: '运行日志',
  }[p];
  if (p === 'traffic' && serviceState === 'ready') loadRange();
  if (p === 'settings' && !preferences) loadPreferences();
  if (p === 'analysis') renderAnalysis();
  if (p === 'logs') refresh();
  window.scrollTo?.(0, 0);
}
for (const b of document.querySelectorAll('nav button'))
  b.addEventListener('click', () => showPage(b.dataset.page));
for (const b of document.querySelectorAll('[data-goto]')) b.onclick = () => showPage(b.dataset.goto);
const reasons = {
  mapping_expired: '域名映射过期',
  shared_ip: '多个域名共用地址',
  chatgpt_ipv4: 'ChatGPT 直连',
  dns_unknown: 'IPv6 解析异常',
  dns_partial: '部分 DNS 查询失败',
  dns_conflict: 'CDN 别名不一致',
  rule_ipv4: '自定义 IPv4 直连',
  dns: 'DNS 查询',
  unknown: '历史未分类',
  chatgpt_proxy: 'ChatGPT 本机代理',
  chatgpt_ipv4_proxy: 'ChatGPT IPv4 代理',
  ipv6_failed_fallback: 'IPv6 失败后回退 IPv4',
  ipv6_required: '域名有 IPv6',
  ipv6_response: 'IPv6 已响应',
  no_aaaa: '未查到 IPv6 地址',
  literal_ipv4: '裸地址 / 域名未识别',
  literal_or_unidentified_ipv4: '裸地址 / 域名未识别',
  udp_response_pending: 'UDP 等待响应',
};
function normalizeFlows(flows) {
  if (Array.isArray(flows)) return flows.flatMap(normalizeFlows);
  if (Array.isArray(flows?.value)) return normalizeFlows(flows.value);
  return flows && typeof flows.host === 'string' && typeof flows.network === 'string' ? [flows] : [];
}
function renderFlows(flows) {
  lastFlows = normalizeFlows(flows);
  const body = $('flows-body');
  body.replaceChildren();
  const selected = lastFlows
    .filter(
      (f) =>
        $('flow-filter').value === 'all' ||
        ($('flow-filter').value === 'ipv4'
          ? f.network.endsWith('4')
          : $('flow-filter').value === 'fallback'
            ? f.reason === 'ipv6_failed_fallback'
            : /bilibili|bilivideo|biliapi|hdslb|bilicdn/.test(f.host)),
    )
    .sort(
      (a, b) =>
        new Date(b.time || 0) - new Date(a.time || 0) ||
        (b.upload_bytes || 0) + (b.download_bytes || 0) - ((a.upload_bytes || 0) + (a.download_bytes || 0)),
    )
    .slice(0, 12);
  if (!selected.length) {
    const tr = document.createElement('tr'),
      td = document.createElement('td');
    td.colSpan = 5;
    td.className = 'empty';
    td.textContent = '暂无符合条件的连接';
    tr.append(td);
    body.append(tr);
    return;
  }
  for (const f of selected) {
    const tr = document.createElement('tr');
    const ipv6 = /^(tcp|udp)6(?:_proxy)?$/.test(f.network || '');
    for (const [i, v] of [
      f.host,
      f.remote,
      (ipv6 ? 'IPv6' : 'IPv4') + (f.network?.endsWith('_proxy') ? ' 本机代理' : ''),
      `↑ ${bytes(f.upload_bytes || 0)} / ↓ ${bytes(f.download_bytes || 0)}`,
      reasons[f.reason] || '—',
    ].entries()) {
      const td = document.createElement('td');
      if (i === 2) {
        const b = document.createElement('span');
        b.className = 'protocol' + (ipv6 ? '' : ' ipv4');
        b.textContent = v;
        b.title = reasons[f.reason] || f.reason || '';
        if (f.reason === 'ipv6_failed_fallback') b.textContent = 'IPv4 回退';
        td.append(b);
      } else td.textContent = v;
      tr.append(td);
    }
    body.append(tr);
  }
}
$('flow-filter').onchange = () => renderFlows(lastFlows);
function renderStatus(s) {
  $('runtime-version').textContent = s.version ? `后台核心 ${s.version}` : 'V6Only';
  serviceState = s.installed ? 'ready' : 'missing';
  enabled = s.enabled;
  needsUpgrade = needsServiceUpgrade(s.version);
  $('allow-fallback').checked = !!s.allow_ipv4_fallback;
  const verified = s.health?.data_path_verified;
  const good = enabled && verified;
  $('header-state').textContent = good ? '转发运行中' : enabled ? '正在验证链路' : '转发未启用';
  $('state-dot').classList.toggle('on', good);
  $('connection-title').textContent = good ? '已连接' : enabled ? '正在连接' : '当前使用系统默认网络';
  $('connection-detail').textContent = good
    ? '正在记录流量。'
    : enabled
      ? '请稍候。'
      : s.suspended
        ? '已暂停。'
        : '连接后开始记录流量。';
  $('core-status').textContent = enabled ? '运行中' : '未运行';
  $('path-status').textContent = verified ? '已验证' : '尚未验证';
  $('interface-status').textContent = s.ipv6_interface?.match(/inet6 ([23][0-9a-f:]+)/i)
    ? '可用'
    : '暂无全球 IPv6 地址';
  $('proxy-status').textContent =
    s.pac?.includes('http://127.0.0.1:17890/proxy.pac') && s.pac?.includes('Enabled: Yes')
      ? '已开启'
      : s.proxy?.includes('Enabled: Yes')
        ? '已开启'
        : '已关闭';
  $('last-update').textContent = new Date().toLocaleTimeString('zh-CN', { hour12: false });
  $('logs-text').textContent = s.logs || '暂无日志';
  renderFlows(s.flows);
  setControl();
  const m = s.health?.metrics;
  const mode = s.health?.policy || s.policy;
  $('active-policy').textContent =
    mode === 'dns-only' ? 'DNS 轻量模式' : mode?.includes('preferred') ? 'IPv6 优先 · 允许回退' : '严格 IPv6';
  if (enabled && mode === 'dns-only')
    $('connection-detail').textContent = '系统选择连接协议，业务流量未计入统计。';
  $('telemetry').textContent = m
    ? [
        'DNS 缓存命中 ' + m.hits + ' / ' + m.queries,
        '竞速尝试 ' + m.attempts,
        '备用端口胜出 ' + m.extra_wins,
        'UDP 会话 ' + m.udp,
        'DNS 会话 ' + m.dns,
        m.doh ? 'DoH 补查' : '常规补查',
        m.tuning ? '在线参数 v' + m.tuning : '内置参数',
      ].join('　·　')
    : '等待核心启动';
  if (page === 'analysis') renderAnalysis();
}
function renderAll(r) {
  const a = sums(r);
  $('all-total').textContent = bytes(a.total);
  $('all-v6').textContent = bytes(a.v6);
  $('all-v4').textContent = bytes(a.v4);
  $('all-v6-detail').textContent = `↑ ${bytes(r.v6_up)}　↓ ${bytes(r.v6_down)}`;
  $('all-v4-detail').textContent = `↑ ${bytes(r.v4_up)}　↓ ${bytes(r.v4_down)}`;
  $('share-v6-bytes').textContent = bytes(a.v6);
  $('share-v4-bytes').textContent = bytes(a.v4);
  const share = a.total ? a.v6 / a.total : 0;
  document.querySelector('.donut').classList.toggle('no-data', !a.total);
  $('v6-share').textContent = a.total ? (share * 100).toFixed(1) + '%' : '—';
  $('donut-v6').style.strokeDasharray = `${share * 302} 302`;
  $('record-start').textContent = r.started_at ? `记录始于 ${date(r.started_at)}` : '尚未开始记录';
  const now = Date.now();
  if (lastTotal !== null && lastTime && a.total >= lastTotal)
    $('current-rate').textContent = bytes((a.total - lastTotal) / ((now - lastTime) / 1000)) + '/s';
  lastTotal = a.total;
  lastTime = now;
}
function getRange() {
  const now = Math.floor(Date.now() / 1000) + 1;
  if (range === 'custom' && custom) return custom;
  let start = new Date();
  if (range === 'today') start.setHours(0, 0, 0, 0);
  else if (range === 'week') start = new Date((now - 7 * 86400) * 1000);
  else if (range === 'month') start = new Date((now - 30 * 86400) * 1000);
  else return { from: 0, to: now };
  return { from: Math.floor(start.getTime() / 1000), to: now };
}
function renderRange(r) {
  const a = sums(r);
  $('range-total').textContent = bytes(a.total);
  $('range-v6').textContent = bytes(a.v6);
  $('range-v4').textContent = bytes(a.v4);
  $('range-up-down').textContent = `↑ ${bytes(a.up)}　↓ ${bytes(a.down)}`;
  $('range-v6-detail').textContent = `↑ ${bytes(r.v6_up)}　↓ ${bytes(r.v6_down)}`;
  $('range-v4-detail').textContent = `↑ ${bytes(r.v4_up)}　↓ ${bytes(r.v4_down)}`;
  $('range-caption').textContent = `${date(r.from || r.started_at)} → ${date(r.to)}`;
  $('export').disabled = !r.points?.length;
  drawChart(r);
}
function drawChart(r) {
  const container = $('chart');
  container.replaceChildren();
  if (!r.points?.length) {
    const d = document.createElement('div');
    d.className = 'chart-empty';
    d.textContent = '这个时段暂无流量记录';
    container.append(d);
    return;
  }
  const start = Math.max(r.from, r.started_at),
    duration = Math.max(r.to - start, 1),
    bins = 48,
    step = Math.max(Math.ceil(duration / bins), r.resolution);
  const n = Math.ceil(duration / step);
  const values = Array.from({ length: n }, () => ({ v4: 0, v6: 0 }));
  for (const p of r.points) {
    const i = Math.max(0, Math.min(n - 1, Math.floor((p.at - start) / step)));
    const s = sums(p);
    values[i].v4 += s.v4;
    values[i].v6 += s.v6;
  }
  const max = Math.max(...values.map((p) => p.v4 + p.v6), 1),
    w = 800,
    h = 190,
    left = 65,
    bottom = 27,
    top = 12,
    plot = h - bottom - top,
    bw = (w - left - 10) / n;
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  function el(tag, attrs, text) {
    const e = document.createElementNS(NS, tag);
    for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
    if (text) e.textContent = text;
    svg.append(e);
    return e;
  }
  for (let i = 0; i < 4; i++) {
    const y = top + (plot * i) / 3;
    el('line', { x1: left, x2: w - 8, y1: y, y2: y, stroke: '#e4eaf3' });
    el('text', { x: 0, y: y + 4 }, bytes(max * (1 - i / 3)));
  }
  for (let i = 0; i < n; i++) {
    const p = values[i],
      v6 = (p.v6 / max) * plot,
      v4 = (p.v4 / max) * plot;
    for (const [ht, y, color] of [
      [v4, top + plot - v4, '#bd651d'],
      [v6, top + plot - v4 - v6, '#087c74'],
    ]) {
      const b = el('rect', {
        x: left + i * bw + 1,
        y,
        width: Math.max(bw - 3, 1),
        height: ht,
        fill: color,
        rx: 2,
      });
      const title = document.createElementNS(NS, 'title');
      title.textContent = `${date(start + i * step)}：IPv6 ${bytes(p.v6)} / IPv4 ${bytes(p.v4)}`;
      b.append(title);
    }
  }
  for (const [f, anchor] of [
    [0, 'start'],
    [0.5, 'middle'],
    [1, 'end'],
  ])
    el(
      'text',
      { x: left + (w - left - 10) * f, y: h - 5, 'text-anchor': anchor },
      new Date((start + duration * f) * 1000).toLocaleString('zh-CN', {
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        hour12: false,
      }),
    );
  container.append(svg);
}
async function loadRange() {
  const epoch = ++rangeEpoch;
  try {
    const r = await call('stats', getRange());
    if (epoch === rangeEpoch) renderRange(r);
  } catch (e) {
    if (epoch === rangeEpoch) $('range-caption').textContent = String(e);
  }
}
async function refresh(quick = false) {
  if (polling || busy || document.hidden) return;
  polling = true;
  const epoch = statusEpoch;
  try {
    let s;
    if (quick && snapshot && Date.now() - lastFull < 30000 && !needsUpgrade && page !== 'logs') {
      const pulse = await call('pulse');
      if (Boolean(pulse.health) === Boolean(snapshot.enabled)) s = { ...snapshot, ...pulse };
    }
    if (!s) {
      s = await call('status');
      lastFull = Date.now();
    }
    if (epoch !== statusEpoch) return;
    snapshot = s;
    renderStatus(s);
    if (!needsUpgrade && !preferences) await loadPreferences();
    try {
      const current = needsUpgrade
        ? await call('stats', { from: 0, to: Math.floor(Date.now() / 1000) + 1 })
        : await call('summary');
      if (epoch !== statusEpoch) return;
      summary = current;
      renderAll(current);
      renderAnalysis();
    } catch (e) {
      $('record-start').textContent = summary ? '暂时无法更新，显示上次记录' : '暂无可用记录';
      $('range-caption').textContent = String(e);
    }
    if (page === 'traffic' && (range !== 'custom' || !quick)) await loadRange();
  } catch (e) {
    if (epoch !== statusEpoch) return;
    snapshot = null;
    const message = String(e?.message ?? e);
    if (message.startsWith('SERVICE_MISSING:') || message.startsWith('SERVICE_STOPPED:')) {
      const stopped = message.startsWith('SERVICE_STOPPED:');
      serviceState = stopped ? 'stopped' : 'missing';
      enabled = false;
      needsUpgrade = false;
      $('header-state').textContent = stopped ? '后台服务已停止' : '后台服务未安装';
      $('connection-title').textContent = stopped ? '后台服务已停止' : '尚未安装后台服务';
      $('connection-detail').textContent = stopped
        ? '点击「启动后台服务」并确认管理员授权。启动后会沿用上次的转发设置。'
        : '点击「安装并启用」完成配置。';
    } else {
      // Keep a working toggle on a transient controller error, but never
      // offer elevation based on an old missing/stopped observation.
      if (serviceState !== 'ready') serviceState = 'unknown';
      $('header-state').textContent = '状态暂时不可用';
      $('connection-title').textContent = '暂时无法读取状态';
      $('connection-detail').textContent = '请稍后刷新，正在执行的网络操作会继续完成。';
    }
    $('state-dot').classList.toggle('on', false);
    $('core-status').textContent = '无法连接';
    $('path-status').textContent = '尚未验证';
    $('logs-text').textContent = String(e);
    setControl();
  } finally {
    polling = false;
  }
}
$('control').onclick = async () => {
  if (busy) return;
  if (serviceState === 'unknown') {
    await refresh();
    return;
  }
  statusEpoch++;
  busy = true;
  setControl();
  notice('');
  try {
    if (serviceState === 'missing') {
      await invoke('install_service');
      await controlCall('enable');
    } else if (serviceState === 'stopped' || needsUpgrade) {
      const started = await invoke('install_service');
      if (started?.installed) renderStatus(started);
    } else await controlCall(enabled ? 'disable' : 'enable');
  } catch (e) {
    notice(String(e));
  } finally {
    busy = false;
    setControl();
    await refresh();
  }
};
$('allow-fallback').onchange = async () => {
  const requested = $('allow-fallback').checked;
  statusEpoch++;
  busy = true;
  setControl();
  notice('');
  try {
    await controlCall('set_fallback', { allowFallback: requested });
  } catch (e) {
    $('allow-fallback').checked = !requested;
    notice(String(e));
  } finally {
    busy = false;
    setControl();
    await refresh();
  }
};
$('refresh').onclick = $('refresh-logs').onclick = () => refresh();
for (const b of document.querySelectorAll('[data-range]'))
  b.onclick = () => {
    range = b.dataset.range;
    for (const x of document.querySelectorAll('[data-range]')) x.classList.toggle('active', x === b);
    $('custom-range').hidden = range !== 'custom';
    if (range !== 'custom') loadRange();
  };
function inputDate(d) {
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 19);
}
$('range-from').value = inputDate(new Date(new Date().setHours(0, 0, 0, 0)));
$('range-to').value = inputDate(new Date());
$('apply-range').onclick = () => {
  const from = Math.floor(new Date($('range-from').value).getTime() / 1000),
    to = Math.floor(new Date($('range-to').value).getTime() / 1000);
  if (!Number.isFinite(from) || !Number.isFinite(to) || to <= from) {
    notice('结束时间须晚于开始时间。');
    return;
  }
  custom = { from, to };
  notice('');
  loadRange();
};
$('export').onclick = async () => {
  try {
    const path = await invoke('save_export', getRange());
    notice(`CSV 已保存：${path}`);
  } catch (e) {
    notice(String(e));
  }
};
const dnsStatus = {
  ipv6: '已查到 IPv6 地址',
  no_aaaa: '本轮未查到 AAAA',
  dns_partial: '本轮未查到 AAAA，部分查询失败',
  dns_conflict: '各入口的 CDN 别名不一致，本轮未查到 AAAA',
  dns_failed: 'DNS 查询失败',
  ipv4_policy: '按策略使用 IPv4',
  literal: '直接使用 IP 地址',
};
const dnsCache = {hit: '命中缓存', shared: '复用并发查询', miss: '新查询'};
const dnsScope = {live: '运行中的核心', standalone: '独立检测'};
const dnsPurpose = {
  network: '网络 DNS', public: '公网补查', check: '加密核对', recheck: '新连接复查',
  aliases: '查询别名', terminal: '追查别名', view: '调度补查', remembered: '复查有效别名',
};
const dnsOutcome = {
  answer: '有记录', cname: '仅别名', nodata: '无记录', nxdomain: '域名不存在',
  timeout: '超时', failed: '失败', canceled: '已取消',
};

function renderDnsTrace(container, result) {
  const attempts = result.dns_attempts;
  if (!Array.isArray(attempts) || !attempts.length) return;
  const details = document.createElement('details');
  details.className = 'dns-trace';
  const summary = document.createElement('summary');
  summary.textContent = `查看 DNS 查询详情（${attempts.length} 条）`;
  const body = document.createElement('pre');
  body.textContent = attempts.map((a) => {
    const source = [a.provider, a.source].filter(Boolean).join(' ');
    const method = a.transport === 'doh' ? 'DoH' : a.transport?.toUpperCase();
    const state = dnsOutcome[a.status] || a.status;
    const title = [dnsPurpose[a.purpose], method, source, a.type, state, a.ms >= 0 ? a.ms + ' ms' : ''];
    const path = [a.name, ...(a.cnames || [])].filter(Boolean).join(' → ');
    return [title.filter(Boolean).join(' · '), a.view && `ECS ${a.view}`, path, ...(a.aaaa || [])].filter(Boolean).join('\n');
  }).join('\n\n');
  details.append(summary, body);
  container.append(details);
}

$('diagnostic-form').onsubmit = async (e) => {
  e.preventDefault();
  const button = $('diagnostic-button');
  button.disabled = true;
  button.textContent = '正在检测…';
  const container = $('diagnostic-result');
  container.hidden = true;
  $('copy-report').hidden = true;
  notice('');
  try {
    const r = await call('diagnose', { url: $('diagnostic-url').value.trim() });
    container.replaceChildren();
    const panel = document.createElement('div');
    panel.className = 'diagnostic-summary' + (r.error ? ' failed' : '');
    const h = document.createElement('h3');
    h.textContent = r.error ? '连接未成功' : `连接成功 · HTTP ${r.http_status}`;
    panel.append(h);
    for (const text of [
      ...(r.error ? [r.error] : []),
      `耗时 ${r.duration_ms ?? 0} ms`,
      ...(dnsStatus[r.dns_status] ? [[dnsStatus[r.dns_status], dnsCache[r.dns_cache], dnsScope[r.dns_scope]].filter(Boolean).join(' · ')] : []),
      ...(r.flows || []).map((f) => {
        const family = f.network.startsWith('tcp6') ? 'IPv6' : 'IPv4';
        const path = f.network.endsWith('_proxy') ? ' 本机代理' : '';
        const fallback = f.reason === 'ipv6_failed_fallback' ? ' · ' + reasons[f.reason] : '';
        return `${family}${path} → ${f.remote}${fallback}`;
      }),
    ]) {
      const p = document.createElement('p');
      p.textContent = text;
      panel.append(p);
    }
    const stages = document.createElement('div');
    stages.className = 'stages';
    for (const [key, label] of [
      ['dns_ms', 'DNS 解析'],
      ['connect_ms', '建立连接'],
      ['tls_ms', 'TLS 握手'],
      ['http_ms', 'HTTP 首字节'],
    ]) {
      const item = document.createElement('div'),
        value = document.createElement('strong');
      item.textContent = label;
      value.textContent = Number.isFinite(r[key]) ? r[key] + ' ms' : '—';
      item.append(value);
      stages.append(item);
    }
    panel.append(stages);
    container.append(panel);
    reportText = JSON.stringify(
      {
        version: DESKTOP_VERSION,
        policy: r.policy,
        success: !r.error,
        http_status: r.http_status,
        dns_ms: r.dns_ms,
        connect_ms: r.connect_ms,
        tls_ms: r.tls_ms,
        http_ms: r.http_ms,
        duration_ms: r.duration_ms,
        protocols: (r.flows || []).map((f) => f.network),
      },
      null,
      2,
    );
    $('copy-report').hidden = false;
    const dns = document.createElement('div');
    dns.className = 'dns-grid';
    for (const [label, records] of [
      ['IPv6 地址', r.aaaa],
      ['IPv4 地址', r.a],
    ]) {
      const d = document.createElement('div'),
        h = document.createElement('h3'),
        p = document.createElement('pre');
      h.textContent = label;
      p.textContent = records?.length ? records.join('\n') : r.error ? '未取得地址' : '无记录';
      d.append(h, p);
      dns.append(d);
    }
    container.append(dns);
    renderDnsTrace(container, r);
    container.hidden = false;
  } catch (e) {
    notice(String(e));
  } finally {
    button.disabled = false;
    button.textContent = '开始检测';
  }
};
function renderBars(id, rows, total, empty) {
  const container = $(id);
  container.replaceChildren();
  if (!rows.length) {
    const p = document.createElement('p');
    p.className = 'empty';
    p.textContent = empty;
    container.append(p);
    return;
  }
  for (const [name, n] of rows) {
    const row = document.createElement('div');
    row.className = 'bar-row';
    const label = document.createElement('span'),
      value = document.createElement('strong'),
      track = document.createElement('progress');
    label.textContent = name;
    value.textContent = bytes(n);
    track.max = total || 1;
    track.value = n;
    track.setAttribute('aria-label', name);
    row.append(label, track, value);
    container.append(row);
  }
}
function renderAnalysis() {
  const budget = (preferences?.budget_mib || 0) * 1048576,
    used = summary?.month_v4;
  $('monthly-total').textContent = $('month-bytes').textContent = bytes(used);
  $('today-bytes').textContent = bytes(summary?.today_v4);
  $('budget-left').textContent = budget && Number.isFinite(used) ? bytes(Math.max(0, budget - used)) : '—';
  const pct = budget && Number.isFinite(used) ? Math.floor((used / budget) * 100) : null;
  $('alert-budget').textContent = pct === null ? '' : pct >= 100 ? '已用完预算' : '已用 ' + pct + '%';
  $('alert-budget').classList.toggle('warning', pct >= 80);
  $('budget-share').textContent = budget ? '月度预算 ' + bytes(budget) : '未设预算';
  if (page !== 'analysis') return;
  const desc = (a, b) => b[1] - a[1];
  const rows = Object.entries(summary?.reasons || {})
    .sort(desc)
    .map(([k, n]) => [reasons[k] || '未分类', n]);
  renderBars('breakdown', rows, used, '本月暂无 IPv4 记录');
  const top = new Map();
  for (const f of lastFlows.filter((f) => f.network.endsWith('4'))) {
    const n = number(f, 'download_bytes') + number(f, 'upload_bytes');
    if (n > 0) top.set(f.host, (top.get(f.host) || 0) + n);
  }
  const targets = [...top].sort(desc).slice(0, 8);
  renderBars('top-v4', targets, targets[0]?.[1], '暂无 IPv4 连接');
}
async function loadPreferences() {
  if (serviceState !== 'ready' || needsUpgrade) {
    $('pref-info').textContent = '请先在网络概览中连接后台服务。';
    return;
  }
  try {
    const p = (preferences = await call('preferences'));
    for (const k of ['campus', 'other', 'racing', 'rules'])
      $('pref-' + k).value = p[k] || (k === 'racing' ? 'auto' : '');
    for (const k of ['doh', 'hot']) $('pref-' + k).checked = !!p[k];
    $('pref-budget').value = p.budget_mib || '';
    $('other-field').hidden = /Mac/.test(window.navigator?.platform || '');
    setControl();
  } catch (e) {
    $('pref-info').textContent = String(e);
  }
}
$('preference-form').onsubmit = async (e) => {
  e.preventDefault();
  if (busy || serviceState !== 'ready' || needsUpgrade || !preferences) return;
  const p = { ...preferences };
  for (const k of ['campus', 'other', 'racing', 'rules']) p[k] = $('pref-' + k).value.trim();
  for (const k of ['doh', 'hot']) p[k] = $('pref-' + k).checked;
  p.budget_mib = Number($('pref-budget').value) || 0;
  busy = true;
  statusEpoch++;
  setControl();
  $('save-prefs').disabled = true;
  $('pref-info').textContent = '正在保存…';
  try {
    preferences = await controlCall('save_preferences', { preferences: p });
    $('pref-info').textContent = '已保存。切换网络时会自动应用对应策略。';
  } catch (err) {
    $('pref-info').textContent = String(err);
  } finally {
    busy = false;
    setControl();
    await refresh();
  }
};
$('copy-report').onclick = async () => {
  try {
    await window.navigator.clipboard.writeText(reportText);
    notice('脱敏报告已复制。');
  } catch (_) {
    const el = document.createElement('textarea');
    el.value = reportText;
    el.readOnly = true;
    $('diagnostic-result').append(el);
    el.select();
    notice('已选中脱敏报告，请复制。');
  }
};
refresh();
setInterval(() => refresh(true), 5000);

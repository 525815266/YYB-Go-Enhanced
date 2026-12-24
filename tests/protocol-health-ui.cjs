// Offline fixture: Playwright serves the checked-out console and synthetic responses.
const {chromium} = require('playwright');
const assert = require('node:assert/strict');
const path = require('node:path');

(async () => {
  const browser = await chromium.launch({headless: true, executablePath: process.env.CHROME_PATH || undefined});
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on('pageerror', e => errors.push(e.message));
    const primary = {id: 1, openid: 'test-pcmgr', status: 'alive', scan_product: 'pcmgr', nickname: '电脑管家'};
    const accounts = [primary];
    let lists = 0, proxyReads = 0, circuitReads = 0;
    let failProxy = false;
    await page.route('**/*', route => {
      const req = route.request();
      const {pathname, search} = new URL(req.url());
      if (req.method() !== 'GET') {
        errors.push(`unexpected ${req.method()} ${pathname}`);
        return route.abort();
      }
      if (pathname === '/') return route.fulfill({path: path.join(__dirname, '../resource/templates/index.html')});
      if (['/static/js/scan-channel.js', '/static/js/fleet-ui.js'].includes(pathname) ||
          /^\/static\/css\/[\w-]+\.css$/.test(pathname)) {
        return route.fulfill({path: path.join(__dirname, '../resource', pathname)});
      }
      if (pathname.startsWith('/static/') || pathname === '/accounts/avatar') return route.fulfill({status: 404, body: ''});
      let data = {};
      if (pathname === '/accounts') {
        lists++;
        if (search !== '?include_members=1') errors.push('missing member opt-in');
        data = accounts;
      }
      if (pathname === '/accounts/proxy') {
        proxyReads++;
        if (failProxy) return route.fulfill({status: 503, json: {code: 503, msg: 'unavailable'}});
        data = search === '?ref=2' ? {configured: true, mode: 'static', proxy_type: 'socks5'} : {configured: false, mode: 'direct'};
      }
      if (pathname === '/accounts/circuit-settings') {
        circuitReads++;
        data = {global_enabled: true, effective: search === '?ref=1'};
      }
      if (pathname === '/api/auth/me') data = {auth_enabled: false};
      return route.fulfill({json: {code: 0, msg: 'ok', data}});
    });
    await page.goto('http://console.invalid/?ref=1');
    await page.waitForFunction(() => !accountLoadsPending && document.querySelector('.account-card'));
    await page.waitForLoadState('networkidle');
    const poll = () => page.evaluate(() => refreshHeartbeatBars());
    const text = selector => page.locator(selector).innerText();
    const draft = page.locator('#accountRemarkInput');
    const circuit = page.locator('#accountCircuitEnabled');
    const proxy = () => text('#accountProxyStatus');
    assert.equal(await circuit.isChecked(), true);
    await circuit.uncheck();
    assert.equal(await page.locator('[data-hb-account]').count(), 0);
    await draft.fill('未保存的备注');
    const before = lists, initialProxies = proxyReads;
    primary.protocol_health = 'degraded';
    await page.evaluate(() => Promise.all([refreshHeartbeatBars(), refreshHeartbeatBars()]));
    assert.equal(lists, before + 1);
    assert.match(await text('.account-status'), /协议异常/);
    assert.equal(await text('#aliveCount'), '0');
    assert.equal(await text('#pendingCount'), '1');
    assert.equal(await draft.inputValue(), '未保存的备注');
    assert.equal(await circuit.isChecked(), false);
    primary.protocol_health = 'unverified';
    await poll();
    assert.match(await text('.account-status'), /待验证/);
    delete primary.protocol_health;
    primary.renewal_health = 'failing';
    await poll();
    assert.match(await text('.account-status'), /续期异常/);
    assert.equal(await text('#pendingCount'), '1');
    primary.protocol_health = 'degraded';
    await poll();
    assert.match(await text('.account-status'), /续期异常/);
    assert.match(await text('.account-status'), /协议异常/);
    delete primary.renewal_health;
    primary.protocol_health = 'unverified';
    primary.fleet_primary_id = 1;
    accounts.push({id: 2, openid: 'test-peer', status: 'alive', scan_product: 'appstore', fleet_primary_id: 1});
    await poll();
    assert.match(await text('.account-status'), /1\/2 可用/);
    assert.equal(proxyReads, initialProxies + 1, 'load only the new member');
    await page.locator('.fleet-expand').click();
    await page.locator('.fleet-member[data-account="2"] .fleet-member-select').click();
    await page.waitForFunction(() => !document.querySelector('#accountCircuitEnabled').disabled);
    assert.match(await proxy(), /静态代理.*SOCKS5/);
    assert.equal(await circuit.isChecked(), false);
    const selectedReads = circuitReads;
    await draft.fill('成员备注');
    delete primary.protocol_health;
    await poll();
    assert.match(await text('.account-status'), /2 个渠道可用/);
    assert.equal(await page.locator('.fleet-expand').getAttribute('aria-expanded'), 'true');
    assert.equal(await page.locator('.fleet-member.selected').getAttribute('data-account'), '2');
    assert.equal(await draft.inputValue(), '成员备注');
    assert.equal(proxyReads, initialProxies + 1, 'selection and health-only changes reuse proxy info');
    assert.equal(circuitReads, selectedReads);
    await page.selectOption('#accountStatusFilter', 'pending');
    assert.equal(await page.locator('.account-card').count(), 0);
    primary.protocol_health = 'degraded';
    await poll();
    assert.equal(await page.locator('.account-card').count(), 1);
    accounts.pop();
    delete primary.fleet_primary_id;
    await poll();
    assert.equal(await draft.inputValue(), '');
    assert.equal(await circuit.isChecked(), true);
    assert.match(await proxy(), /直连/);
    assert.equal(await page.evaluate(() => state.proxyConfigs.has('2')), false);
    primary.status = 'expired';
    await poll();
    assert.match(await proxy(), /需重扫/);
    await page.selectOption('#accountStatusFilter', 'all');
    accounts.length = 0;
    await poll();
    assert.equal(await circuit.isDisabled(), true);
    assert.match(await proxy(), /选择账号/);
    failProxy = true;
    accounts.push({id: 2, openid: 'added', status: 'alive', scan_product: 'pcmgr'});
    await poll();
    assert.match(await proxy(), /待确认/);
    assert.match(await text('.account-meta'), /待确认/);
    failProxy = false;
    await poll();
    assert.match(await proxy(), /静态代理/);
    assert.match(await text('.account-meta'), /静态代理/);
    const recovered = proxyReads;
    await draft.fill('旧账号备注');
    accounts[0].openid = 'replacement';
    await poll();
    assert.equal(proxyReads, recovered + 1, 'ID reuse requires a new proxy snapshot');
    assert.equal(await draft.inputValue(), '');
    assert.equal(circuitReads, selectedReads + 3);
    await poll();
    assert.equal(proxyReads, recovered + 1);
    assert.deepEqual(errors, []);
    console.log('protocol health UI: passed');
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exitCode = 1; });

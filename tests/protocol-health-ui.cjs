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
    let lists = 0, proxyReads = 0;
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
      if (pathname === '/accounts/proxy') proxyReads++;
      if (pathname === '/api/auth/me') data = {auth_enabled: false};
      return route.fulfill({json: {code: 0, msg: 'ok', data}});
    });
    await page.goto('http://console.invalid/?ref=1');
    await page.waitForFunction(() => !accountLoadsPending && document.querySelector('.account-card'));
    await page.waitForLoadState('networkidle');
    const poll = () => page.evaluate(() => refreshHeartbeatBars());
    const text = selector => page.locator(selector).innerText();
    const draft = page.locator('#accountRemarkInput');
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
    primary.protocol_health = 'unverified';
    await poll();
    assert.match(await text('.account-status'), /待验证/);
    delete primary.protocol_health;
    primary.renewal_health = 'failing';
    await poll();
    assert.match(await text('.account-status'), /续期异常/);
    assert.equal(await text('#pendingCount'), '1');
    delete primary.renewal_health;
    primary.protocol_health = 'unverified';
    primary.fleet_primary_id = 1;
    accounts.push({id: 2, openid: 'test-peer', status: 'alive', scan_product: 'appstore', fleet_primary_id: 1});
    await poll();
    assert.match(await text('.account-status'), /1\/2 可用/);
    await page.locator('.fleet-expand').click();
    await page.locator('.fleet-member[data-account="2"] .fleet-member-select').click();
    await draft.fill('成员备注');
    delete primary.protocol_health;
    await poll();
    assert.match(await text('.account-status'), /2 个渠道可用/);
    assert.equal(await page.locator('.fleet-expand').getAttribute('aria-expanded'), 'true');
    assert.equal(await page.locator('.fleet-member.selected').getAttribute('data-account'), '2');
    assert.equal(await draft.inputValue(), '成员备注');
    assert.equal(proxyReads, initialProxies + 1); // selection only
    await page.selectOption('#accountStatusFilter', 'pending');
    assert.equal(await page.locator('.account-card').count(), 0);
    primary.protocol_health = 'degraded';
    await poll();
    assert.equal(await page.locator('.account-card').count(), 1);
    await poll();
    assert.deepEqual(errors, []);
    console.log('protocol health UI: passed');
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exitCode = 1; });

// Offline: serve the real templates and synthetic accounts, including a device-only import.
const {chromium} = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

(async () => {
  const browser = await chromium.launch({headless: true, executablePath: process.env.CHROME_PATH || undefined});
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    const root = path.join(__dirname, '../resource');
    const origin = 'https://console.invalid';
    const qb = {id: 2, scan_product: 'qbbrowser', openid: 'qbbrowser:demo', channel_openid: 'demo', status: 'alive'};
    const appstore = {id: 1, scan_product: 'appstore', openid: 'demo', status: 'alive'};
    const accounts = [appstore, qb];
    await page.addInitScript(() => {
      Object.defineProperty(navigator, 'clipboard', {value: {writeText: async text => { window.copied = text; }}});
    });
    await page.route('**/*', route => {
      const {pathname} = new URL(route.request().url());
      if (['/scan', '/', '/runs', '/proxies', '/users'].includes(pathname)) {
        const file = path.join(root, 'templates', (pathname.slice(1) || 'index') + '.html');
        return route.fulfill({contentType: 'text/html', body: fs.readFileSync(file, 'utf8').replace('__YYB_PC_LOGIN_ENABLED__', 'false')});
      }
      if (pathname.startsWith('/static/')) return route.fulfill({path: path.join(root, pathname)});
      const data = {
        '/api/scan-settings': {effective: 'qbbrowser'}, '/api/proxy-profiles': [], '/api/proxy-profiles/areas/provinces': [],
        '/qr': {session_id: 'fake', image_base64: 'data:image/svg+xml,<svg xmlns="http://www.w3.org/2000/svg"/>'},
        '/qr/fake/poll': {status: 'authorized'}, '/qr/fake/confirm': qb,
        '/accounts': accounts, '/api/auth/users': [{id: 7, username: 'fixture'}], '/api/auth/users/7/accounts': {accounts},
      }[pathname] || {};
      return route.fulfill({json: {code: 0, msg: 'ok', data}});
    });
    await page.goto(origin + '/scan');
    await page.locator('#accountBox.visible').waitFor();
    assert.equal(await page.locator('#accountOpenid').textContent(), 'demo');
    assert.equal(await page.locator('#accountName').textContent(), 'demo');
    await page.click('#copyBtn');
    assert.equal(await page.evaluate(() => window.copied), 'demo');
    await page.evaluate(() => showAccount({id: 3, scan_product: 'qbbrowser', openid: 'qbbrowser:machine'}));
    assert(await page.isDisabled('#copyBtn'));
    assert.doesNotMatch(await page.locator('#accountBox').innerText(), /machine|qbbrowser:/);
    await page.evaluate(record => showAccount(record), appstore);
    assert(await page.isEnabled('#copyBtn'));
    assert.equal(await page.locator('#accountOpenid').textContent(), appstore.openid);

    await page.goto(origin + '/?ref=qbbrowser%3Ademo');
    const selected = page.locator('.account-card.selected');
    assert.equal(await selected.getAttribute('data-openid'), qb.openid);
    assert.equal(await selected.locator('.account-openid').getAttribute('title'), 'OpenID: demo');
    for (const [url, selector] of [['/runs?ref=qbbrowser%3Ademo', '#accountIdentity'], ['/proxies?ref=2', '#proxyAccountMeta'], ['/users', '.inspected-account:last-child']]) {
      await page.goto(origin + url);
      if (url === '/users') await page.click('[data-action="accounts"]');
      const info = page.locator(selector).filter({hasText: 'demo'});
      assert.doesNotMatch(await info.innerText(), /qbbrowser:/);
    }
    assert.deepEqual(errors, []);
    console.log('QQ Browser OpenID presentation, copy and stable account references: passed');
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });

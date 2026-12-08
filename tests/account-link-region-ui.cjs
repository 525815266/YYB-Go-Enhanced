// Browser fixture for the real link template. All upstream responses are local.
const {chromium} = require('playwright');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');

const root = join(__dirname, '..', 'resource');
const url = 'http://localhost/account-link/test';
const province = {code:'370000', name:'山东省'};
const cities = [{code:'370100', name:'济南市'}, {code:'370700', name:'潍坊市'}];
const reply = data => ({json:{code:0,data}});

(async () => {
  const browser = await chromium.launch(process.env.YYB_TEST_CHROME ? {executablePath:process.env.YYB_TEST_CHROME} : {});
  try {
    const context = await browser.newContext({
      viewport:{width:320,height:920}, geolocation:{latitude:36.71425,longitude:119.1647}, permissions:['geolocation'],
    });
    const qrBodies = [], locationBodies = [];
    let releaseRecommendation, late = false, available = true;
    await context.route('**/*', async route => {
      const {pathname} = new URL(route.request().url());
      if (pathname.startsWith('/static/')) {
        const contentType = pathname.endsWith('.js') ? 'text/javascript' : 'text/css';
        return route.fulfill({contentType, body: readFileSync(join(root, pathname))});
      }
      const path = pathname.replace('/account-link/test', '');
      if (path === '') return route.fulfill({contentType:'text/html',body:readFileSync(join(root, 'templates', 'account-link.html'))});
      if (path === '/meta') return route.fulfill(reply({
        kind:'update', account_id:1, product:'appstore', source_product:'appstore', expires_at:Math.floor(Date.now()/1000)+300,
        regional_proxy_required:true, regional_proxy:available,
      }));
      if (path === '/regions' && route.request().method() === 'POST') {
        const input = route.request().postDataJSON();
        locationBodies.push(input);
        const city = input.latitude ? cities[1] : late ? cities[0] : null;
        if (late) await new Promise(resolve => {releaseRecommendation = resolve;});
        return route.fulfill(reply({province:province.name,province_code:province.code,city:city?.name,city_code:city?.code}));
      }
      if (path === '/regions') return route.fulfill(reply(route.request().url().includes('?province=') ? cities : [province]));
      if (path === '/qr') {
        qrBodies.push(route.request().postDataJSON());
        return route.fulfill(reply({session_id:'fixture',link_expires_at:Math.floor(Date.now()/1000)+300}));
      }
      if (path.endsWith('/poll')) return route.fulfill(reply({status:'pending'}));
      return route.fulfill({status:404});
    });
    const page = await context.newPage();
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.goto(url);
    await page.getByText('公网 IP仅匹配到 山东省， 请选择城市。'.replace('， ', '，')).waitFor();
    assert(await page.locator('#linkRegionApply').isDisabled());
    assert(await page.locator('#linkRegionSkip').isHidden());
    assert.equal(qrBodies.length,0);
    await page.locator('#linkRegionLocate').click();
    await page.getByText(/手机定位推荐 山东省 · 潍坊市/).waitFor();
    assert.deepEqual(locationBodies.at(-1),{latitude:36.71,longitude:119.16});
    await page.locator('#linkCity').selectOption(cities[0].code);
    await page.locator('#linkRegionApply').click();
    await page.getByText('等待扫码',{exact:true}).waitFor();
    assert.deepEqual(qrBodies.at(-1).region,{province_code:province.code,city_code:cities[0].code});
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));

    late = true;
    await page.reload();
    await page.locator('#linkProvince').selectOption(province.code);
    await page.locator('#linkCity').selectOption(cities[1].code);
    assert(releaseRecommendation);
    const ipReply = page.waitForResponse(response => response.url().endsWith('/regions') && response.request().method()==='POST');
    releaseRecommendation();
    await ipReply;
    await page.locator('#linkRegionApply').click();
    await page.getByText('等待扫码',{exact:true}).waitFor();
    assert.equal(qrBodies.at(-1).region.city_code,cities[1].code);

    available = false;
    await page.reload();
    await page.getByText(/扫码代理配置档已不可用/).waitFor();
    assert.equal(qrBodies.length,2);
    assert.deepEqual(errors,[]);
    console.log('PASS province-only, GPS, manual correction, late IP response, deleted profile and mobile layout');
  } finally {
    await browser.close();
  }
})().catch(error => {console.error(error);process.exitCode=1;});

// Run against an isolated console. Intercept every account deletion and list read.
const { chromium } = require("playwright");
const assert = require("node:assert/strict");
const base = process.env.YYB_TEST_URL;
if (!base || !["localhost", "127.0.0.1"].includes(new URL(base).hostname)) {
  throw new Error("Set YYB_TEST_URL to an isolated local YYB service");
}

(async () => {
  const browser = await chromium.launch({headless:true, ...(process.env.YYB_TEST_CHROME ? {executablePath:process.env.YYB_TEST_CHROME} : {})});
  try {
    const ctx = await browser.newContext({reducedMotion:"reduce"});
    const login = await ctx.request.post(base+"/login",{data:{username:process.env.YYB_TEST_USER,password:process.env.YYB_TEST_PASS}});
    assert.equal((await login.json()).code,0);
    const fail = "删除面板环境变量失败，本地账号已保留";
    const accounts = [
      {id:1,openid:"fixture-primary",nickname:"主账号",status:"alive",scan_product:"pcmgr",fleet_primary_id:1},
      {id:2,openid:"fixture-expired",nickname:"失效子账号",status:"expired",scan_product:"appstore",fleet_primary_id:1}
    ].map(a=>({...a,created_at:123456,updated_at:123456}));
    for (const width of [1280, 375]) {
      const page = await ctx.newPage(), errors=[], confirmations=[], calls=[];
      page.setDefaultTimeout(6000);
      page.on("pageerror",e=>errors.push(e.message));
      await page.setViewportSize({width,height:950});
      let cancel = true, deleted=false, failReload=false, mode="fail";
      page.on("dialog", async dialog=>{
        confirmations.push(dialog.message());
        if (cancel) await dialog.dismiss(); else await dialog.accept();
      });
      const respond = (route,data,status=200,msg="ok")=>route.fulfill({status,contentType:"application/json",body:JSON.stringify({code:status===200?0:status,msg,data})});
      await page.route("**/accounts?*",async route=>{
        const req = route.request();
        if (req.method()==="GET") {
          if (failReload) return respond(route,null,500,"模拟列表读取失败");
          return respond(route, deleted ? [{...accounts[0],fleet_primary_id:null}] : accounts);
        }
        assert.equal(req.method(),"DELETE");
        const payload=req.postDataJSON();
        calls.push({query:new URL(req.url()).search, payload});
        if (mode==="fail") return respond(route,{local_only_key:"isolated-check",expires_at:1999000000},502,fail);
        if (mode==="mismatch") return respond(route,{deleted:1});
        deleted=true;
        failReload=width===375;
        return respond(route,{deleted:2,openid:"fixture-expired",qinglong_cleanup:payload.local_only_key?"local_only":"completed",env_entries_removed:0,tasks_deleted:0});
      });
      await page.route("**/accounts/proxy?*",route=>respond(route,{mode:"direct",configured:false}));
      await page.route("**/accounts/circuit-settings?*",route=>respond(route,{global_enabled:true,account_enabled:true,effective:true}));
      await page.goto(base+"/?ref=1");
      const expand = page.locator(".fleet-expand");
      await expand.click();
      const remove = page.locator('[data-account="2"] [data-delete-expired]');
      assert.equal(await page.locator("[data-delete-expired]").count(),1);
      assert(await remove.isVisible());
      await remove.click();
      assert.equal(calls.length,0);
      assert.match(confirmations[0],/ID 2/);
      cancel=false;
      await remove.click();
      await page.locator("#deleteLocalOnlyBtn").waitFor({state:"visible"});
      assert.equal(calls.length,1);
      assert.equal(calls[0].query,"?account_id=2");
      assert.equal(calls[0].payload.expected_openid,accounts[1].openid);
      assert.equal(calls[0].payload.expected_status,"expired");
      assert(!(calls[0].payload.local_only_key));
      assert((await page.locator("#deleteAccountMessage").textContent()).includes(fail));
      assert(await remove.isVisible());
      assert(await page.evaluate(()=>document.documentElement.scrollWidth <= window.innerWidth+1));
      if (width===1280) {
        cancel=true;
        await page.locator("#deleteLocalOnlyBtn").click();
        assert.equal(calls.length,1);
        assert.match(confirmations.at(-1),/仅删除本地.*ID 2/);
        cancel=false;
        mode="success";
        await page.locator("#deleteLocalOnlyBtn").click();
      } else {
        await page.locator('[data-account="2"] .fleet-member-select').click();
        mode="mismatch";
        await page.locator("#deleteAccountBtn").click();
        await page.locator("#deleteAccountMessage").filter({hasText:"未确认删除所选账号"}).waitFor();
        assert(await remove.isVisible());
        mode="success";
        await page.locator("#deleteAccountBtn").click();
      }
      const msg=page.locator("#deleteAccountMessage");
      await msg.filter({hasText:"已删除"}).waitFor();
      assert.equal(await page.locator("[data-delete-expired]").count(),0);
      assert.equal(await page.locator(".account-card").count(),1);
      assert.equal(await page.locator(".account-card").getAttribute("data-openid"),accounts[0].openid);
      assert.notEqual(new URL(page.url()).searchParams.get("ref"),"2");
      assert.equal(await page.locator("#deleteLocalOnlyBtn").isVisible(),false);
      assert(calls.every(c=>c.query==="?account_id=2"));
      if (width===1280) {
        assert.equal(calls.length,2);
        assert.equal(calls[1].payload.local_only_key,"isolated-check");
        assert.match(await msg.textContent(),/仅删除本地/);
      } else {
        assert.equal(calls.length,3);
        assert.match(await msg.textContent(),/列表刷新失败/);
      }
      assert.deepEqual(errors,[]);
      await page.close();
    }
    console.log("PASS expired fleet delete, cancel, guarded local-only retry, mismatched response and failed reload at 1280/375px");
  } finally { await browser.close(); }
})().catch(error=>{console.error(error);process.exitCode=1;});

// name: 龙湖天街
// cron: 40 11,23 * * *
// new Env('龙湖天街');
const axios = require("axios");
const crypto = require("crypto");
const fs = require("fs");
const path = require("path");
const { filterAccounts, markFromError, setStatus, refOf } = require("./yyb-account-guard");
// ====================== YYB Go 账号（环境变量 YYB_SERVER = 多行，每行 地址@微信账号标识） ======================
// 任何形如 [object Object] 或不含 @ 的脏行都会被自动跳过，不影响其他有效账号。
function buildServers() {
    const raw = String(process.env.YYB_SERVER || "").trim();
    if (!raw) {
        console.error("未配置环境变量 YYB_SERVER，请设置后重试（格式：地址@微信账号标识，多行换行）");
        process.exit(1);
    }
    const servers = raw
        .split(/\r?\n/)
        .map(s => String(s).trim())
        .filter(Boolean)
        .filter(line => {
            if (line === "[object Object]") {
                console.log("已跳过无效行: [object Object]");
                return false;
            }
            if (!line.includes("@")) {
                console.log("YYB_SERVER 格式应为 地址@微信账号标识，已跳过当前值: " + line);
                return false;
            }
            return true;
        });
    console.log(`YYB_SERVER 共加载 ${servers.length} 个账号`);
    return servers;
}
let SERVERS = buildServers();
if (!SERVERS.length) {
    console.error("未配置有效的 YYB_SERVER 账号（每行格式：地址@微信账号标识）");
    process.exit(1);
}
function parseYybGoEntry(rawValue) {
    const value = String(rawValue || "").trim();
    if (!value) return { server: "", ref: "" };
    const atIndex = value.indexOf("@");
    if (atIndex === -1) {
        console.log("YYB_SERVER 格式应为 地址@微信账号标识，当前值: " + value);
        return { server: "", ref: "" };
    }
    let server = value.slice(0, atIndex).trim();
    const ref = value.slice(atIndex + 1).trim();
    server = server.replace(/\/+$/, "");
    if (server && !/^https?:\/\//i.test(server)) server = `http://${server}`;
    if (!server || !ref) return { server: "", ref: "" };
    return { server, ref };
}

function createProxyAgent(proxyValue) {
    if (!proxyValue) return null;
    const normalized = String(proxyValue).replace(/^http-connect:\/\//i, "http://");
    if (/^socks/i.test(normalized)) {
        const { SocksProxyAgent } = require("socks-proxy-agent");
        return new SocksProxyAgent(normalized);
    }
    const { HttpsProxyAgent } = require("https-proxy-agent");
    return new HttpsProxyAgent(normalized);
}

async function getAccountProxy(entry, forceRefresh = false) {
    const token = String(process.env.YYB_INTEGRATION_TOKEN || "").trim();
    if (!token) return { configured: false, mode: "direct", proxy: "", masked: "" };
    const { server, ref } = parseYybGoEntry(entry);
    if (!server || !ref) return { configured: false, mode: "direct", proxy: "", masked: "" };
    const query = new URLSearchParams({ ref });
    if (forceRefresh) query.set("refresh", "1");
    const fallbackProfileID = String(process.env.LHTJ_PROXY_PROFILE_ID || "").trim();
    if (fallbackProfileID) query.set("fallback_profile_id", fallbackProfileID);
    const regionCode = String(process.env.LHTJ_PROXY_REGION_CODE || "").trim();
    if (regionCode) query.set("region_code", regionCode);
    const regionProvince = String(process.env.LHTJ_PROXY_REGION_PROVINCE || "").trim();
    if (regionProvince) query.set("region_province", regionProvince);
    const regionCity = String(process.env.LHTJ_PROXY_REGION_CITY || "").trim();
    if (regionCity) query.set("region_city", regionCity);
    const { data, status } = await axios.get(`${server}/integration/accounts/proxy?${query}`, {
        headers: { Authorization: `Bearer ${token}` },
        timeout: 20000,
        proxy: false,
        validateStatus: () => true,
    });
    if (status !== 200) throw new Error(`读取账号代理失败 HTTP ${status}: ${data?.error || data?.message || JSON.stringify(data)}`);
    return data?.data || data || { configured: false, mode: "direct", proxy: "", masked: "" };
}

async function getCode(server) {
    const { server: parsedServer, ref } = parseYybGoEntry(server);
    if (!parsedServer || !ref) return null;
    const url = parsedServer + "/wxapp/getCode";
    try {
        const { data } = await axios.post(url, { ref, app_id: MINI_APP_ID }, { timeout: 20000, proxy: false });
        const code = data && data.data && data.data.result && data.data.result.code;
        if (!data || data.code !== 0 || !code) {
            console.log(parsedServer + " 获取code失败: " + JSON.stringify(data));
            return null;
        }
        console.log(parsedServer + " 获取code成功");
        return code;
    } catch (e) {
        console.log(parsedServer + " 获取code异常: " + e.message);
        return null;
    }
}
function sleep(ms) { return new Promise(r => setTimeout(r, ms)); }
let userIdx = 1;

const MINI_APP_ID = "wx50282644351869da";
SERVERS = filterAccounts(SERVERS, refOf, { appId: MINI_APP_ID });
const PAGE_VERSION = "506";
const API_VERSION = "v2_1_0";
const APP_VERSION = "2.1.0";
const THIRD_TYPE = "WX_APPLET";
const CHANNEL = "C2";
const BU_CODE = "C20400";
const BASE_HOST = "https://gw2c-hw-open.longfor.com/supera";
const MEMBER_HOST = `${BASE_HOST}/member`;
const TASK_HOST = "https://gw2c-hw-open.longfor.com/lmarketing-task-api-mvc-prod";
const MEMBER_GAIA_KEY = "98717e7a-a039-46af-8143-be7558a089c0";
const TASK_GAIA_KEY = "c06753f1-3e68-437d-b592-b94656ea5517";
const MINI_SIGN_SECRET = "Q74eKtH5LePYfSjIiflUbCL2gxjTa7rF";
const DX_MINI_CONFIG = {
    appId: "d1a43734fc59aeae9f1562dbd70fdf54",
    server: "https://ly-sta.longhu.net/udid/w1",
    cache: true,
    gps: true,
};
const DX_ALPHABET = "S0DOZN9bBJyPV-qczRa3oYvhGlUMrdjW7m2CkE5_FuKiTQXnwe6pg8fs4HAtIL1x=";
const DX_LID_KEY = "_dx_uzZo5y";
const DX_TOKEN_KEY = "_dx_raAh8q";
const DX_KEY_MAP = {
    SDKVersion: "sv",
    accuracy: "ac",
    altitude: "att",
    available: "al",
    batteryLevel: "bl",
    benchmarkLevel: "bml",
    brand: "bd",
    BSSID: "bs",
    collectTime: "ct",
    discovering: "dc",
    fontSizeSetting: "fss",
    horizontalAccuracy: "ha",
    language: "lang",
    latitude: "lt",
    longitude: "lgt",
    model: "md",
    networkType: "nt",
    pixelRatio: "pr",
    platform: "pf",
    screenHeight: "sh",
    screenWidth: "sw",
    secure: "se",
    speed: "sp",
    signalStrength: "ss",
    statusBarHeight: "",
    supportMode: "sm",
    system: "sy",
    SSID: "si",
    version: "vs",
    verticalAccuracy: "va",
    windowHeight: "wh",
    windowWidth: "ww",
    gps: "gps",
};
const TOKEN_CACHE_FILE = path.join(__dirname, "token_caches", "longfor_token_cache.json");
const DX_CACHE_FILE = path.join(__dirname, "token_caches", "longfor_dx_cache.json");
try { fs.mkdirSync(path.dirname(TOKEN_CACHE_FILE), { recursive: true }); } catch (e) {}
const USER_AGENT =
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) MicroMessenger/3.9.12 MiniProgramEnv/Windows WindowsWechat/WMPF";

function readCache() {
    try {
        if (!fs.existsSync(TOKEN_CACHE_FILE)) return {};
        return JSON.parse(fs.readFileSync(TOKEN_CACHE_FILE, "utf8")) || {};
    } catch (e) {
        return {};
    }
}

function writeCache(cache) {
    try {
        fs.writeFileSync(TOKEN_CACHE_FILE, JSON.stringify(cache, null, 2), "utf8");
    } catch (e) {
        console.log(`写入token缓存失败: ${e.message || e}`);
    }
}

function readDxCache() {
    try {
        if (!fs.existsSync(DX_CACHE_FILE)) return {};
        return JSON.parse(fs.readFileSync(DX_CACHE_FILE, "utf8")) || {};
    } catch (e) {
        return {};
    }
}

function writeDxCache(cache) {
    try {
        fs.writeFileSync(DX_CACHE_FILE, JSON.stringify(cache, null, 2), "utf8");
    } catch (e) {
        console.log(`写入风控指纹缓存失败: ${e.message || e}`);
    }
}

class AccountDxStorage {
    constructor(account) {
        this.key = crypto.createHash("sha256").update(String(account || "")).digest("hex").slice(0, 24);
    }

    get(name) {
        return readDxCache()[this.key]?.[name] || "";
    }

    set(name, value) {
        const cache = readDxCache();
        cache[this.key] = {
            ...(cache[this.key] || {}),
            [name]: value,
            updatedAt: new Date().toISOString(),
        };
        writeDxCache(cache);
    }

    clear() {
        const cache = readDxCache();
        if (!cache[this.key]) return;
        delete cache[this.key];
        writeDxCache(cache);
    }
}

function shortValue(value = "") {
    const text = String(value || "");
    return text ? `${text.slice(0, 4)}***${text.slice(-4)}` : "";
}

function uuid() {
    return crypto.randomUUID().replace(/-/g, "");
}

function canonicalize(data = {}) {
    return Object.keys(data || {})
        .sort()
        .map((key) => {
            let value = data[key];
            if (Array.isArray(value)) {
                let text = "[";
                if (!value.length) text += "]";
                value.forEach((item, index) => {
                    if (Array.isArray(item)) text += JSON.stringify(item);
                    else if (typeof item === "object" && item !== null) text += `{${canonicalize(item)}}`;
                    else text += item;
                    text += index < value.length - 1 ? "," : "]";
                });
                value = text;
            } else if (typeof value === "object" && value !== null) {
                value = `{${canonicalize(value)}}`;
            }
            return `${value}`.trim() && `${value}` !== "null" ? `${key}=${value}` : "";
        })
        .filter(Boolean)
        .join("|");
}

function miniSign(data) {
    const timestamp = Date.now().toString();
    const body = canonicalize(JSON.parse(JSON.stringify(data || {})));
    const raw = `${body ? `${body}&` : ""}${timestamp}&${MINI_SIGN_SECRET}`;
    return {
        "X-LONGZHU-TimeStamp": timestamp,
        "X-Client-Type": "microApp",
        "X-LONGZHU-Sign": crypto.createHash("md5").update(raw).digest("hex"),
    };
}

function dxMakeLocalId(length = 32) {
    const chars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ";
    let value = "";
    for (let i = 0; i < length; i++) value += chars.charAt(Math.floor(Math.random() * chars.length));
    return value;
}

function dxEncrypt(data) {
    const text = JSON.stringify(data) || "";
    let output = "";
    for (let index = 0; index < text.length; ) {
        const first = text.charCodeAt(index++);
        const second = text.charCodeAt(index++);
        const third = text.charCodeAt(index++);
        const a = first >> 2;
        const b = ((first & 3) << 4) | (second >> 4);
        let c = ((second & 15) << 2) | (third >> 6);
        let d = third & 63;
        if (Number.isNaN(second)) c = d = 64;
        else if (Number.isNaN(third)) d = 64;
        output += DX_ALPHABET.charAt(a) + DX_ALPHABET.charAt(b) + DX_ALPHABET.charAt(c) + DX_ALPHABET.charAt(d);
    }
    return output;
}

function dxSelectMethod(param) {
    return param && param.length > 1024 ? "POST" : "GET";
}

function dxShorten(data = {}) {
    const output = {};
    for (const key in data) output[DX_KEY_MAP[key] ? DX_KEY_MAP[key] : key] = data[key];
    return output;
}

function dxSystemInfo() {
    return {
        brand: "microsoft",
        model: "Windows WeChat",
        pixelRatio: 1,
        screenWidth: 414,
        screenHeight: 896,
        windowWidth: 414,
        windowHeight: 896,
        statusBarHeight: 0,
        language: "zh_CN",
        version: "8.0.58",
        system: "Windows 10 x64",
        platform: "windows",
        fontSizeSetting: 16,
        SDKVersion: "3.9.12",
        benchmarkLevel: 1,
        batteryLevel: 100,
    };
}

async function dxCollect(options = {}) {
    const start = Date.now();
    const data = {
        networkType: "wifi",
        ...dxSystemInfo(),
    };
    if (options.gps) data.gps = process.env.longfor_gps || "116.397128,39.916527";
    data.collectTime = Date.now() - start;
    return dxShorten(data);
}

class MiniDxConstId {
    constructor(options = {}, storage = new Map()) {
        this.options = { ...DX_MINI_CONFIG, ...(options || {}) };
        this.storage = storage;
        this.proxyAgent = null;
        this.options.appId = this.options.appId || this.options.appKey;
        if (!this.options.server || !this.options.appId) throw new Error("missing dx server/appId");
    }

    setProxyAgent(agent) {
        this.proxyAgent = agent || null;
    }

    getToken() {
        return this.storage.get(DX_TOKEN_KEY) || "";
    }

    setToken(token) {
        this.storage.set(DX_TOKEN_KEY, token);
    }

    async getLid() {
        const lid = this.storage.get(DX_LID_KEY) || `${Date.now()}${dxMakeLocalId()}`;
        this.storage.set(DX_LID_KEY, lid);
        return lid;
    }

    mergeOptions(extra = {}) {
        const data = { ...extra };
        ["appId", "userId", "openId", "scene"].forEach((key) => {
            if (this.options[key]) data[key] = encodeURIComponent(this.options[key]);
        });
        data.appKey = data.appId;
        delete data.appId;
        return data;
    }

    async request(param, token = "") {
        const method = dxSelectMethod(param);
        const options = {
            method,
            url: this.options.server,
            headers: {
                Param: method === "POST" ? "" : param,
                "If-None-Match": token,
                "Content-Type": "application/x-www-form-urlencoded",
            },
            timeout: 15000,
            proxy: false,
            validateStatus: () => true,
        };
        if (this.proxyAgent) {
            options.httpAgent = this.proxyAgent;
            options.httpsAgent = this.proxyAgent;
        }
        if (method === "POST") options.data = new URLSearchParams({ Param: param }).toString();
        else options.params = { Param: "" };
        const { data } = await axios.request(options);
        return data;
    }

    async detect() {
        const lid = await this.getLid();
        const collected = await dxCollect(this.options);
        const param = dxEncrypt(this.mergeOptions({ lid, ...collected }));
        const data = await this.request(param, "");
        if (Number(data.status) === 2) {
            this.setToken(data.data);
            return data.data;
        }
        throw new Error(`dx status: ${data.status}`);
    }

    async generate() {
        const lid = await this.getLid();
        const param = dxEncrypt(this.mergeOptions({ lid, cache: !!this.options.cache }));
        const data = await this.request(param, this.getToken());
        const status = Number(data.status);
        if (status === 1 || status === 2) {
            this.setToken(data.data);
            return data.data;
        }
        if (status === -4 && data.data) {
            this.storage.set(DX_LID_KEY, data.data);
            return this.detect();
        }
        return this.detect();
    }
}

function ok(code) {
    return ["200", "0000", "10000"].includes(String(code));
}

function tokenError(error) {
    const code = String(error?.code || "");
    if (["801001", "801007", "900005", "900006"].includes(code)) return true;
    return /登录已过期|未登录|请重新登录|授权(?:已)?(?:失效|过期)|lmToken/i.test(String(error?.message || error));
}

function riskRetryable(error) {
    const code = String(error?.code || "");
    return ["801810", "8040016"].includes(code) || /活动太火爆|网络故障/.test(String(error?.message || error));
}

class Task {
    constructor(account) {
        this.index = userIdx++;
        this.account = String(account || "").trim();
        this.server = this.account;
        this.ref = parseYybGoEntry(this.account).ref;
        this.token = "";
        this.lmid = "";
        this.expire = 0;
        this.activityNo = "";
        this.proxyMode = "direct";
        this.proxyValue = "";
        this.proxyAgent = null;
        this.dxStorage = new AccountDxStorage(this.ref || this.account);
        this.dxClient = new MiniDxConstId({}, this.dxStorage);
    }

    transportOptions() {
        if (!this.proxyAgent) return { proxy: false };
        return { proxy: false, httpAgent: this.proxyAgent, httpsAgent: this.proxyAgent };
    }

    async prepareProxy(forceRefresh = false) {
        const resolved = await getAccountProxy(this.account, forceRefresh);
        const previous = this.proxyValue;
        this.proxyMode = resolved.mode || "direct";
        this.proxyValue = resolved.proxy || "";
        this.proxyAgent = createProxyAgent(this.proxyValue);
        this.dxClient.setProxyAgent(this.proxyAgent);
        if (!forceRefresh) {
            const label = resolved.source === "fallback_profile" ? "脚本临时代理" : "账号代理";
            console.log(`账号[${this.index}] 网络出口: ${this.proxyValue ? `${label} ${resolved.masked || "已配置"}` : "直连"}`);
        } else if (previous !== this.proxyValue) {
            console.log(`账号[${this.index}] 已刷新代理出口: ${resolved.masked || "已切换"}`);
        }
        return previous !== this.proxyValue;
    }

    resetDxIdentity() {
        this.dxStorage.clear();
        this.dxClient = new MiniDxConstId({}, this.dxStorage);
        this.dxClient.setProxyAgent(this.proxyAgent);
    }

    async getDxToken() {
        const configured = String(process.env.longfor_dx_token || "").trim();
        if (configured && SERVERS.length === 1) return configured;
        return this.dxClient.generate();
    }

    applyToken(data = {}) {
        this.token = data.token || "";
        this.lmid = data.lmid || "";
        this.expire = Number(data.expire || 0);
    }

    getCachedToken() {
        const item = readCache()[this.account];
        if (!item?.token) return null;
        if (item.expireAt && Number(item.expireAt) < Date.now() + 60000) return null;
        return item;
    }

    saveCachedToken() {
        if (!this.token) return;
        const cache = readCache();
        cache[this.account] = {
            token: this.token,
            lmid: this.lmid,
            expireAt: this.expire ? Date.now() + this.expire * 1000 : 0,
            updatedAt: new Date().toISOString(),
        };
        writeCache(cache);
    }

    removeCachedToken() {
        const cache = readCache();
        if (cache[this.account]) {
            delete cache[this.account];
            writeCache(cache);
        }
        this.token = "";
        this.lmid = "";
        this.expire = 0;
    }

    miniHeaders(data = null, member = false) {
        const headers = {
            "User-Agent": USER_AGENT,
            "Referer": `https://servicewechat.com/${MINI_APP_ID}/${PAGE_VERSION}/page-frame.html`,
            "Content-Type": "application/json",
            "lmToken": this.token || "",
            "X-LF-Bucode": BU_CODE,
            "X-LF-App-Version": APP_VERSION,
            "X-LF-RequestId": uuid(),
            "X-LF-Channel": CHANNEL,
            "X-LF-Api-Version": API_VERSION,
        };
        if (member) headers["X-Gaia-Api-Key"] = MEMBER_GAIA_KEY;
        if (data) Object.assign(headers, miniSign(data));
        return headers;
    }

    taskHeaders(dxToken = "") {
        const headers = {
            "User-Agent": USER_AGENT,
            "Referer": "https://longzhu.longfor.com/longball-homeh5/",
            "Content-Type": "application/json;charset=UTF-8",
            "X-GAIA-API-KEY": TASK_GAIA_KEY,
            "token": this.token,
            "X-LF-UserToken": this.token,
            "X-LF-Channel": CHANNEL,
            "X-LF-Bu-Code": BU_CODE,
        };
        if (dxToken) {
            headers["X-LF-DXRisk-Token"] = dxToken;
            headers["X-LF-DXRisk-Source"] = 3;
            headers["X-LF-DXRisk-Captcha-Token"] = "";
        }
        return headers;
    }

    async miniPost(url, data, member = false) {
        const { data: result, status } = await axios.post(url, data, {
            headers: this.miniHeaders(data, member),
            timeout: 20000,
            ...this.transportOptions(),
            validateStatus: () => true,
        });
        if (status !== 200) throw new Error(`HTTP ${status}: ${JSON.stringify(result)}`);
        if (!ok(result?.code)) {
            const err = new Error(result?.msg || result?.message || JSON.stringify(result));
            err.code = result?.code;
            throw err;
        }
        return result.data;
    }

    async miniGet(url, member = false) {
        const { data: result, status } = await axios.get(url, {
            headers: this.miniHeaders(null, member),
            timeout: 20000,
            ...this.transportOptions(),
            validateStatus: () => true,
        });
        if (status !== 200) throw new Error(`HTTP ${status}: ${JSON.stringify(result)}`);
        if (!ok(result?.code)) {
            const err = new Error(result?.msg || result?.message || JSON.stringify(result));
            err.code = result?.code;
            throw err;
        }
        return result.data;
    }

    async taskPost(pathname, data, dxToken = "") {
        const { data: result, status } = await axios.post(`${TASK_HOST}${pathname}`, data, {
            headers: this.taskHeaders(dxToken),
            timeout: 20000,
            ...this.transportOptions(),
            validateStatus: () => true,
        });
        if (status !== 200) throw new Error(`HTTP ${status}: ${JSON.stringify(result)}`);
        return result;
    }

    async getLoginCode() {
        const code = await getCode(this.server);
        if (!code) console.log(`账号[${this.index}] 获取微信code失败：请检查 YYB_SERVER 格式是否为 地址@微信账号标识（每行一个）且 YYB Go 服务可访问`);
        return code;
    }

    async loginByWxCode() {
        const fingerprint = await this.getDxToken();
        const checkCode = await this.getLoginCode();
        if (!checkCode) {
            throw new Error(`获取微信code失败：请检查 YYB_SERVER 中该账号在 YYB Go 是否已绑定龙湖天街小程序（appId ${MINI_APP_ID}）`);
        }
        const checkData = {
            appId: MINI_APP_ID,
            thirdType: THIRD_TYPE,
            fingerprint,
            authCode: checkCode,
        };
        const check = await this.miniPost(`${BASE_HOST}/mine/${API_VERSION}/publicApi/login/checkLoginType`, checkData);
        if (process.env.LHTJ_LOGIN_DEBUG === "1") {
            const summary = Object.fromEntries(Object.entries(check || {}).map(([key, value]) => [
                key,
                typeof value === "string" ? `<string:${value.length}>` : value,
            ]));
            console.log(`账号[${this.index}] 登录校验响应结构: ${JSON.stringify(summary)}`);
        }
        if (check?.isNew && !check?.maskPhone) {
            throw new Error("该微信账号尚未注册龙湖会员，请先在微信中打开龙湖天街小程序并授权手机号，再运行脚本");
        }
        const loginCode = await this.getLoginCode();
        if (!loginCode) throw new Error("登录前获取第二次微信code失败");
        const loginData = {
            appId: MINI_APP_ID,
            authCode: loginCode,
            isNew: Boolean(check?.isNew),
            thirdType: THIRD_TYPE,
            fingerprint,
            ticket: check?.ticket || "",
        };
        const login = await this.miniPost(`${BASE_HOST}/mine/${API_VERSION}/publicApi/login/loginByMiniApp`, loginData);
        this.applyToken(login);
        if (!this.token) throw new Error(`登录响应未返回 token: ${JSON.stringify(login)}`);
        this.saveCachedToken();
        console.log(`账号[${this.index}] 登录成功: token=${shortValue(this.token)} lmid=${shortValue(this.lmid)}`);
    }

    findActivityNo(payload) {
        return (JSON.stringify(payload || {}).match(/activity_no=([0-9]+)/) || [])[1] || "";
    }

    async getPageConfig() {
        const data = await this.miniPost(
            `${MEMBER_HOST}/api/bff/pages/${API_VERSION}/publicApi/v1/pageConfig`,
            { pageCode: "C2mine" },
            true
        );
        this.activityNo = this.findActivityNo(data);
        return data;
    }

    async checkToken() {
        try {
            await this.miniGet(`${MEMBER_HOST}/api/bff/pages/${API_VERSION}/v1/user-info`, true);
            return true;
        } catch (e) {
            if (tokenError(e)) return false;
            throw e;
        }
    }

    async getPageInfo() {
        const result = await this.taskPost("/openapi/task/v1/signature/page-info", { activity_no: this.activityNo });
        if (!ok(result?.code)) throw new Error(result?.message || result?.msg || JSON.stringify(result));
        return result.data || {};
    }

    todaySigned(pageInfo) {
        const today = Array.isArray(pageInfo?.seven_days_signs) ? pageInfo.seven_days_signs[0] : {};
        return Number(today?.sign_status) === 20;
    }

    rewardText(rewards = []) {
        if (!Array.isArray(rewards)) return "";
        return rewards
            .map((item) => {
                const num = item?.reward_num || item?.num || item?.amount;
                const name = item?.reward_name || item?.reward_type_name || item?.unit || "";
                return num ? `${name}${num}` : "";
            })
            .filter(Boolean)
            .join(",");
    }

    async signIn() {
        await this.getPageConfig();
        if (!this.activityNo) throw new Error("未在会员页配置中找到签到 activity_no");

        const pageInfo = await this.getPageInfo();
        console.log(`账号[${this.index}] 活动: ${pageInfo.task_name || "签到"} 今日=${this.todaySigned(pageInfo) ? "已签到" : "未签到"}`);
        if (this.todaySigned(pageInfo)) return;

        const dxToken = await this.getDxToken();
        console.log(`账号[${this.index}] 风控指纹${dxToken ? "获取成功（账号独立设备）" : "获取失败，直接尝试"}`);

        const result = await this.taskPost("/openapi/task/v1/signature/clock", { activity_no: this.activityNo }, dxToken);
        if (!ok(result?.code)) {
            const err = new Error(result?.message || result?.msg || JSON.stringify(result));
            err.code = result?.code;
            throw err;
        }
        console.log(`账号[${this.index}] 签到成功${this.rewardText(result?.data?.reward_info) ? `: ${this.rewardText(result.data.reward_info)}` : ""}`);
    }

    async run() {
        await this.prepareProxy();
        const cached = this.getCachedToken();
        if (cached) {
            this.applyToken(cached);
            console.log(`账号[${this.index}] 使用缓存token: ${shortValue(this.token)}`);
            if (!(await this.checkToken())) {
                this.removeCachedToken();
                console.log(`账号[${this.index}] 缓存token失效，重新登录`);
            }
        }
        if (!this.token) await this.loginByWxCode();
        if (!this.token) return false;

        try {
            await this.signIn();
            return true;
        } catch (e) {
            if (!tokenError(e)) {
                if (riskRetryable(e)) {
                    const delay = Math.max(0, Number(process.env.LHTJ_RISK_RETRY_DELAY_MS || 15000));
                    console.log(`账号[${this.index}] 风控或网络异常，${Math.round(delay / 1000)} 秒后更换出口/设备重试一次`);
                    if (delay) await sleep(delay);
                    try {
                        const proxyChanged = await this.prepareProxy(true);
                        this.resetDxIdentity();
                        if (proxyChanged) {
                            this.removeCachedToken();
                            await this.loginByWxCode();
                        }
                        await this.signIn();
                        return true;
                    } catch (retryError) {
                        console.log(`账号[${this.index}] 风控重试仍失败${retryError.code ? `(${retryError.code})` : ""}: ${retryError.message || retryError}`);
                        markFromError(this.ref, retryError.message || retryError, MINI_APP_ID);
                        return false;
                    }
                }
                console.log(`账号[${this.index}] 签到失败${e.code ? `(${e.code})` : ""}: ${e.message || e}`);
                markFromError(this.ref, e.message || e, MINI_APP_ID);
                return false;
            }
            this.removeCachedToken();
            console.log(`账号[${this.index}] 登录已过期，获取新 code 后重试一次`);
            try {
                await this.loginByWxCode();
                await this.signIn();
                return true;
            } catch (retryError) {
                if (tokenError(retryError)) this.removeCachedToken();
                console.log(`账号[${this.index}] 重登后仍失败${retryError.code ? `(${retryError.code})` : ""}: ${retryError.message || retryError}`);
                markFromError(this.ref, retryError.message || retryError, MINI_APP_ID);
                return false;
            }
        }
    }
}

!(async () => {
    const interval = Math.max(0, Number(process.env.LHTJ_ACCOUNT_INTERVAL_MS || 5000));
    for (let index = 0; index < SERVERS.length; index++) {
        const account = SERVERS[index];
        const task = new Task(account);
        try {
            if (await task.run()) setStatus(task.ref, "ready", "", MINI_APP_ID);
        } catch (e) {
            markFromError(task.ref, e.message || e, MINI_APP_ID);
            console.log(`账号[${task.index}] 处理异常已跳过: ${e.message || e}`);
        }
        if (interval && index < SERVERS.length - 1) await sleep(interval);
    }
})()
    .catch((e) => console.log(e.message || e))

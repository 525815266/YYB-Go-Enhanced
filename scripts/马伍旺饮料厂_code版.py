#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 马伍旺饮料厂
# cron: 31 17 * * *
# new Env('马伍旺饮料厂');

# ========== 企业微信推送配置（可选） ==========
QYWX_TOKEN = __import__("os").getenv("QYWX_TOKEN", "")  # 企业微信机器人 Webhook key（机器人地址 ?key= 后面的值，留空不推送）

# ==========================================================
# 功能说明：code 换 token（含缓存与自动刷新）
# 机制：本地 code 服务获取微信 code → 换取 token → 缓存到本地 JSON；
#       下次运行先读取缓存 token，并调用用户信息接口验证是否仍有效；
#       有效则直接复用（无需再获取 code）；失效或过期则重新获取 code 自动刷新。
# ==========================================================


"""
馬伍旺饮料厂（qmai）code 版

功能：
  1. 四端口本地服务获取微信 code
  2. /account-center/oauth/mini-app-login 使用 code 换 token
     —— 企迈 AES-GCM 加密登录（实证，同平台 qmai 脚本验证通过）；
     企迈全站接口（含签到/积分/用户信息等业务接口）统一走 AES-GCM 加密请求
  3. 获取用户信息（手机号）
  4. 每日签到（含 MD5 签名，签到活动 1103263769176125440）
  5. 查询当前积分 / 即将过期积分
  6. PushPlus 推送
  7. 品赞代理，业务请求优先代理，失败直连兜底

⚠️ 登录已改为企迈 AES-GCM 加密登录（实证，同平台 qmai/茉莉奶白 脚本验证）；
   业务端点路径沿用原值，未经真机验证，失败请抓包核对

环境变量：
  PLUSPLUS_TOKEN    PushPlus token，可选
  QYWX_TOKEN        企业微信机器人 Webhook key，可选（机器人地址 ?key= 后面的值）
  PROXY_API         品赞代理提取 API，可选
  PROXY_TYPE        http / socks5，默认 http
  CODE_SERVER       本地 code 服务地址，可选（默认 127.0.0.1:8088）

依赖：
  pip install requests pycryptodome
  socks5 代理需：
  pip install requests[socks]
"""

import base64
import hashlib
import json
import os
import random
import time
import traceback
from datetime import datetime
from typing import Any, Dict, List, Tuple
from urllib.parse import quote

import requests

try:
    from Crypto.Cipher import AES
except ImportError:
    AES = None


APP_NAME = "馬伍旺饮料厂"
APPID = "wxc1381dc6f2213b72"

SERVERS = ["127.0.0.1:8088"]

if os.getenv("CODE_SERVER"):
    SERVERS = [os.getenv("CODE_SERVER")]

PLUSPLUS_TOKEN = os.getenv("PLUSPLUS_TOKEN", "")
PROXY_API = os.getenv("PROXY_API", "")
PROXY_TYPE = os.getenv("PROXY_TYPE", "http").lower()

PROXY_RETRY_TIMES = 3
PROXY_VALIDATE_URL = "http://httpbin.org/ip"
PROXY_FETCH_INTERVAL = 3
ENABLE_DIRECT_FALLBACK = True
REQUEST_TIMEOUT = 30

BASE_URL = "https://webapi.qmai.cn"
LOGIN_URL = f"{BASE_URL}/web/account-center/oauth/mini-app-login"
CUSTOMER_CENTER_URL = f"{BASE_URL}/web/catering/crm/customer-center?appid={APPID}"
PERSONAL_INFO_URL = f"{BASE_URL}/web/catering/crm/personal-info"
SIGN_STATUS_URL = f"{BASE_URL}/web/cmk-center/sign/userSignStatistics"
SIGN_URL = f"{BASE_URL}/web/cmk-center/sign/takePartInSign"
POINTS_INFO_URL = f"{BASE_URL}/web/catering/crm/points-info"

# 签到活动ID
ACTIVITY_ID = "1103263769176125440"
# 签到门店/商家ID
STORE_ID = 215357
# 签名用固定 userId（照源脚本）
SIGN_USER_ID = 10086

# —— 企迈全站 AES-GCM 加密固定参数（源自解包 requestEncryptSdk，同平台脚本验证）——
KEY_RAW = "mN6KpXq8Sv2WxYz9LdFcRgHjMnBvCtDxZaS3QwE5rT0yU7I4O1A"
KEY_VERSION = "1.0.0"
META_HEADER = "QM-Encrypt-Meta"

COOKIE_FILE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "mwwcookie.json")

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/122.0.0.0 Safari/537.36 MicroMessenger/7.0.20.1781(0x6700143B) NetType/WIFI "
    "MiniProgramEnv/Windows WindowsWechat/WMPF WindowsWechat(0x63090a1b)XWEB/11097"
)


def now_text() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def sleep(seconds: float) -> None:
    time.sleep(seconds)


def mask(value: Any) -> str:
    value = str(value or "")
    if len(value) <= 12:
        return value
    return f"{value[:6]}...{value[-6:]}"


def json_preview(data: Any, limit: int = 800) -> str:
    try:
        return json.dumps(data, ensure_ascii=False)[:limit]
    except Exception:
        return str(data)[:limit]


def to_float(value: Any) -> float:
    try:
        return float(value or 0)
    except (TypeError, ValueError):
        return 0.0


def safe_data(resp: Dict[str, Any]) -> Dict[str, Any]:
    """Safely extract 'data' from an API response, handling null/missing."""
    return resp.get("data") or {}


def log_title() -> None:
    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🥤 馬伍旺饮料厂 code 版                        ║")
    print(f"║ 🕒 启动时间: {now_text():<32}║")
    print(f"║ 🔢 账号数量: {len(SERVERS):<34}║")
    print("╚" + "═" * 50 + "╝")


def log_account_header(index: int, total: int, server: str) -> None:
    print()
    print("┌" + "─" * 50 + "┐")
    print(f"│ 🧩 账号 {index} / {total:<37}│")
    print(f"│ 🌍 来源 {server:<40}│")
    print("└" + "─" * 50 + "┘")


def direct_session() -> requests.Session:
    session = requests.Session()
    session.trust_env = False
    return session


_PROXY_API_DISABLED_REASON = ""


def parse_proxy_response(text: Any) -> Dict[str, Any] | None:
    global _PROXY_API_DISABLED_REASON
    if not isinstance(text, str):
        text = json.dumps(text, ensure_ascii=False)

    text = text.strip()
    if not text:
        return None

    if text.startswith(("{", "[")):
        try:
            data = json.loads(text)
            proxy_obj = None
            if isinstance(data, dict):
                raw_data = data.get("data")
                if isinstance(raw_data, list) and raw_data:
                    proxy_obj = raw_data[0]
                elif isinstance(raw_data, dict):
                    if isinstance(raw_data.get("list"), list) and raw_data["list"]:
                        proxy_obj = raw_data["list"][0]
                    elif isinstance(raw_data.get("proxy_list"), list) and raw_data["proxy_list"]:
                        proxy_obj = raw_data["proxy_list"][0]
                    else:
                        proxy_obj = raw_data
                elif data.get("ip") and data.get("port"):
                    proxy_obj = data
                elif isinstance(data.get("result"), dict):
                    proxy_obj = data["result"]

                if isinstance(proxy_obj, str) and ":" in proxy_obj:
                    text = proxy_obj.strip()
                    proxy_obj = None

                if isinstance(proxy_obj, dict):
                    host = proxy_obj.get("ip") or proxy_obj.get("host")
                    port = proxy_obj.get("port")
                    if host and port and str(port).isdigit() and 1 <= int(port) <= 65535:
                        return {
                            "host": str(host).strip(),
                            "port": int(port),
                            "username": str(proxy_obj.get("user") or proxy_obj.get("username") or proxy_obj.get("account") or ""),
                            "password": str(proxy_obj.get("pass") or proxy_obj.get("password") or ""),
                        }
                msg = str(data.get("message") or data.get("msg") or "").strip()
                if msg and any(k in msg for k in ("白名单", "业务已关闭", "余额", "套餐", "过期", "禁用", "不存在")):
                    _PROXY_API_DISABLED_REASON = msg
            return None
        except Exception:
            return None

    if text.startswith("<"):
        return None

    first_line = text.splitlines()[0].strip()
    if ":" in first_line:
        parts = first_line.split(":")
        if len(parts) >= 2 and parts[0].strip() and parts[1].strip().isdigit():
            port_num = int(parts[1].strip())
            if 1 <= port_num <= 65535:
                return {
                    "host": parts[0].strip(),
                    "port": port_num,
                    "username": parts[2].strip() if len(parts) > 2 else "",
                    "password": parts[3].strip() if len(parts) > 3 else "",
                }

    return None


def build_proxy_dict(proxy_info: Dict[str, Any] | None) -> Dict[str, str] | None:
    if not proxy_info:
        return None

    host = proxy_info["host"]
    port = proxy_info["port"]
    username = proxy_info.get("username", "")
    password = proxy_info.get("password", "")

    auth = ""
    if username and password:
        auth = f"{quote(username)}:{quote(password)}@"

    scheme = "socks5" if PROXY_TYPE == "socks5" else "http"
    proxy_url = f"{scheme}://{auth}{host}:{port}"

    print(f"🛠️ [代理] 生成 {scheme.upper()} 代理 {host}:{port}")

    return {
        "http": proxy_url,
        "https": proxy_url,
    }


def validate_proxy(proxies: Dict[str, str] | None) -> Tuple[bool, str]:
    if not proxies:
        return False, ""

    try:
        response = requests.get(PROXY_VALIDATE_URL, proxies=proxies, timeout=15)
        if response.status_code == 200:
            try:
                ip = response.json().get("origin", "未知")
            except Exception:
                ip = "未知"
            print(f"✅ [代理] 验证通过，出口 IP: {ip}")
            return True, ip
    except Exception as exc:
        print(f"⚠️ [代理] 验证失败: {exc}")

    return False, ""


def get_valid_proxy(account_name: str) -> Tuple[Dict[str, str] | None, str]:
    if not PROXY_API:
        print(f"⚠️ [代理] {account_name} 未配置 PROXY_API，使用直连")
        return None, ""

    if _PROXY_API_DISABLED_REASON:
        print(f"⚠️ [代理] 代理接口暂不可用({_PROXY_API_DISABLED_REASON})，本轮直接直连")
        return None, ""

    print(f"🌐 [代理] {account_name} 正在获取品赞代理...")

    for index in range(1, PROXY_RETRY_TIMES + 1):
        try:
            response = direct_session().get(PROXY_API, timeout=15)
            proxy_info = parse_proxy_response(response.text)

            if not proxy_info:
                if _PROXY_API_DISABLED_REASON:
                    print(f"⚠️ [代理] 代理接口返回限制({_PROXY_API_DISABLED_REASON})，切换直连")
                    return None, ""
                print(f"⚠️ [代理] 第 {index} 次代理解析失败")
                continue

            print(f"✅ [代理] 提取到 {proxy_info['host']}:{proxy_info['port']}")
            proxies = build_proxy_dict(proxy_info)

            ok, ip = validate_proxy(proxies)
            if ok:
                return proxies, ip

            print(f"⚠️ [代理] 第 {index} 次代理不可用")
        except Exception as exc:
            print(f"⚠️ [代理] 第 {index} 次获取代理异常: {exc}")

        if index < PROXY_RETRY_TIMES:
            sleep(2)

    print("⚠️ [代理] 获取失败，使用直连")
    return None, ""


def request_with_proxy(
    method: str,
    url: str,
    *,
    proxies: Dict[str, str] | None = None,
    server: str = "",
    **kwargs,
) -> requests.Response:
    kwargs.setdefault("timeout", REQUEST_TIMEOUT)

    if proxies:
        try:
            return requests.request(method, url, proxies=proxies, **kwargs)
        except Exception as exc:
            print(f"⚠️ [代理] {server} 代理请求失败: {exc}")
            if not ENABLE_DIRECT_FALLBACK:
                raise
            print("🔁 [兜底] 切换直连重试")

    session = direct_session()
    return session.request(method, url, **kwargs)



def send_qywx(title, content):
    """企业微信机器人推送（Webhook）。未配置 QYWX_TOKEN 时自动跳过。"""
    if not QYWX_TOKEN:
        print("[企业微信] 未配置 QYWX_TOKEN，跳过推送")
        return False
    key = QYWX_TOKEN.split("key=")[-1].strip()
    import json as _qywx_json, urllib.request as _qywx_urllib
    try:
        text = "%s\n%s" % (title, content)
        if len(text.encode("utf-8")) > 2000:
            text = text.encode("utf-8")[:2000].decode("utf-8", "ignore")
        payload = _qywx_json.dumps({"msgtype": "text", "text": {"content": text}}).encode("utf-8")
        req = _qywx_urllib.Request("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + key,
                                   data=payload, headers={"Content-Type": "application/json"})
        res = _qywx_json.loads(_qywx_urllib.urlopen(req, timeout=10).read().decode("utf-8"))
        ok = res.get("errcode") == 0
        print("[企业微信] 推送%s errcode=%s errmsg=%s" % ("成功 ✓" if ok else "失败 ✗", res.get("errcode"), res.get("errmsg", "")))
        return ok
    except Exception as _exc:
        print("[企业微信] 推送异常:", _exc)
        return False
def send_pushplus(title: str, content: str) -> None:
    send_qywx(title, content)  # 企业微信推送（QYWX_TOKEN 未配置时自动跳过）
    if not PLUSPLUS_TOKEN:
        print("⚠️ [PushPlus] 未配置 PLUSPLUS_TOKEN，跳过推送")
        return

    try:
        requests.post(
            "https://www.pushplus.plus/send",
            json={
                "token": PLUSPLUS_TOKEN,
                "title": title,
                "content": content,
                "template": "txt",
            },
            timeout=10,
        )
        print("✅ [PushPlus] 推送成功")
    except Exception as exc:
        print(f"❌ [PushPlus] 推送失败: {exc}")


def get_code(server: str) -> str | None:
    url = f"http://{server}/login"
    print(f"🔐 [授权] 请求本地 code 服务: {url}")

    try:
        response = direct_session().get(
            url,
            params={"appId": APPID},
            timeout=20,
        )
        data = response.json()

        if data.get("err") != 0 or not data.get("code"):
            print(f"❌ [授权] code 获取失败: {json_preview(data)}")
            return None

        print("✅ [授权] code 获取成功")
        return data["code"]
    except Exception as exc:
        print(f"❌ [授权] code 获取异常: {exc}")
        return None


def b64relax(value: str) -> bytes:
    """宽松 base64 解码（自动补齐 padding）。"""
    return base64.b64decode(value + "=" * ((4 - len(value) % 4) % 4))


def derive_key(raw: str) -> bytes:
    """解包 M()：宽松 base64 解码，非 32 字节则取前 32 补零。"""
    try:
        b = b64relax(raw)
    except Exception:
        b = raw.encode("utf-8")
    if len(b) == 32:
        return b
    out = bytearray(32)
    out[: min(len(b), 32)] = b[:32]
    return bytes(out)


KEY = derive_key(KEY_RAW)


def gcm_encrypt(plaintext: str, iv: bytes) -> str:
    """AES-256-GCM：返回 base64(ciphertext + 16字节tag)。"""
    cipher = AES.new(KEY, AES.MODE_GCM, nonce=iv)
    enc, tag = cipher.encrypt_and_digest(plaintext.encode("utf-8"))
    return base64.b64encode(enc + tag).decode("utf-8")


def gcm_decrypt(payload_b64: str, iv: bytes) -> str:
    buf = base64.b64decode(payload_b64)
    tag = buf[-16:]
    data = buf[:-16]
    cipher = AES.new(KEY, AES.MODE_GCM, nonce=iv)
    return cipher.decrypt_and_verify(data, tag).decode("utf-8")


def common_headers(token: str | None = None) -> Dict[str, str]:
    """企迈平台固定头（参考源脚本与同平台契约）。"""
    headers = {
        "User-Agent": USER_AGENT,
        "Accept": "v=1.0",
        "Content-Type": "application/json",
        "xweb_xhr": "1",
        "qm-from-type": "catering",
        "qm-from": "wechat",
        "scene": "1101",
        "store-id": str(STORE_ID),
        "multi-store-id": "",
        "accept-language": "zh-CN",
        "sec-fetch-site": "cross-site",
        "sec-fetch-mode": "cors",
        "sec-fetch-dest": "empty",
        "Referer": f"https://servicewechat.com/{APPID}/26/page-frame.html",
    }
    if token:
        headers["qm-user-token"] = token
    return headers


def qmai_request(
    method: str,
    url: str,
    body: Dict[str, Any],
    token: str = "",
    extra_headers: Dict[str, str] | None = None,
    proxies: Dict[str, str] | None = None,
    server: str = "",
) -> Dict[str, Any]:
    """企迈加密请求：AES-GCM 请求体 + QM-Encrypt-Meta 头，响应加密时自动解密。"""
    if AES is None:
        return {"status": False, "code": -1, "message": "缺少 pycryptodome，请先 pip install pycryptodome"}

    payload_obj = dict(body or {})
    if not payload_obj.get("appid"):
        payload_obj["appid"] = APPID
    iv = os.urandom(12)
    ts = int(time.time() * 1000)
    meta = base64.b64encode(
        json.dumps({
            "version": KEY_VERSION,
            "timestamp": ts,
            "iv": base64.b64encode(iv).decode("utf-8"),
        }).encode("utf-8")
    ).decode("utf-8")

    headers = common_headers(token)
    headers[META_HEADER] = meta
    if extra_headers:
        headers.update(extra_headers)

    response = request_with_proxy(
        method,
        url,
        headers=headers,
        json={"payload": gcm_encrypt(json.dumps(payload_obj), iv)},
        proxies=proxies,
        server=server,
    )
    try:
        data = response.json()
    except Exception:
        return {"status": False, "code": -1, "message": f"JSON解析失败: {response.text[:300]}"}

    if isinstance(data, dict) and isinstance(data.get("payload"), str):
        rmeta = response.headers.get(META_HEADER) or response.headers.get(META_HEADER.lower())
        if not rmeta:
            return {"status": False, "code": -1, "message": "响应加密但缺少 QM-Encrypt-Meta"}
        try:
            meta_obj = json.loads(b64relax(rmeta).decode("utf-8"))
            return json.loads(gcm_decrypt(data["payload"], b64relax(meta_obj["iv"])))
        except Exception as exc:
            return {"status": False, "code": -1, "message": f"响应解密失败: {exc}"}

    return data


def extract_token(data: Any) -> str | None:
    if not isinstance(data, dict):
        return None

    candidates = [
        data.get("token"),
        data.get("accessToken"),
        data.get("access_token"),
        data.get("jwt"),
    ]

    inner = data.get("data")
    if isinstance(inner, dict):
        candidates.extend([
            inner.get("token"),
            inner.get("accessToken"),
            inner.get("access_token"),
            inner.get("jwt"),
        ])

        user = inner.get("user")
        if isinstance(user, dict):
            candidates.extend([
                user.get("token"),
                user.get("accessToken"),
                user.get("access_token"),
                user.get("jwt"),
            ])

    for item in candidates:
        if item and item != "null":
            return str(item)

    return None


def login_by_code(server: str, code: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    try:
        print("🔐 [登录] 使用 code 换 qm-user-token（企迈 AES-GCM 加密登录）")
        data = qmai_request(
            "POST",
            LOGIN_URL,
            {"code": code, "eVersion": "1.0"},
            proxies=proxies,
            server=server,
        )
        if not (data.get("status") is True and int(data.get("code") or 0) == 0):
            print(f"❌ [登录] 接口返回失败: {json_preview(data)}")
            return None, data

        token = extract_token(data)
        if token:
            print(f"✅ [登录] token 获取成功: {mask(token)}")
            return token, data

        print(f"❌ [登录] 未识别 token 字段: {json_preview(data)}")
        return None, data
    except Exception as exc:
        print(f"❌ [登录] 请求异常: {exc}")
        return None, None


def api_get(server: str, url: str, token: str, proxies: Dict[str, str] | None, payload: Dict[str, Any] | None = None) -> Dict[str, Any]:
    """业务 GET：企迈加密契约统一 POST + 加密 body（照 smallfawn qmai.js request()）。"""
    return qmai_request(
        "POST",
        url,
        payload or {},
        token=token or "",
        proxies=proxies,
        server=server,
    )


def api_post(server: str, url: str, token: str, proxies: Dict[str, str] | None, payload: Dict[str, Any]) -> Dict[str, Any]:
    """业务 POST：企迈接口走 AES-GCM 加密请求。"""
    return qmai_request(
        "POST",
        url,
        payload,
        token=token or "",
        proxies=proxies,
        server=server,
    )


def get_sign(timestamp: int, user_id: int) -> str:
    """签到签名：参数按 key 排序拼接后接 reversed(activityId)，MD5 大写"""
    params = {
        "activityId": ACTIVITY_ID,
        "sellerId": str(STORE_ID),
        "timestamp": timestamp,
        "userId": user_id,
    }
    sorted_keys = sorted(params.keys())
    encoded = "&".join(f"{key}={params[key]}" for key in sorted_keys)
    encoded += "&key=" + ACTIVITY_ID[::-1]
    return hashlib.md5(encoded.encode("utf-8")).hexdigest().upper()


# ====================== Token缓存管理 ======================
def load_token_cache() -> Dict[str, Any]:
    try:
        if os.path.exists(COOKIE_FILE):
            with open(COOKIE_FILE, "r", encoding="utf-8") as f:
                return json.load(f)
    except Exception as exc:
        print(f"⚠️ [缓存] 读取失败: {exc}")
    return {}


def save_token_cache(cache: Dict[str, Any]) -> None:
    try:
        with open(COOKIE_FILE, "w", encoding="utf-8") as f:
            json.dump(cache, f, ensure_ascii=False, indent=2)
        print("✅ [缓存] Token保存成功")
    except Exception as exc:
        print(f"❌ [缓存] 保存失败: {exc}")


def get_cached_token(server: str) -> str | None:
    cache = load_token_cache()
    data = cache.get(server)
    if data and data.get("token") and data.get("expireTime"):
        try:
            expire = datetime.fromisoformat(data["expireTime"]).timestamp() * 1000
            if time.time() * 1000 < expire - 3600 * 1000:
                print(f"✅ [缓存] 使用 {server} token")
                return data["token"]
        except Exception as exc:
            print(f"⚠️ [缓存] 过期时间解析异常: {exc}")
    return None


def set_cached_token(server: str, token: str, expire_time: str) -> None:
    cache = load_token_cache()
    cache[server] = {"token": token, "expireTime": expire_time, "updateTime": datetime.now().isoformat()}
    save_token_cache(cache)


def login_with_cache(server: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    """优先使用缓存 token（客户中心接口验证），失效自动 code 刷新"""
    cache_token = get_cached_token(server)
    if cache_token:
        print("🔍 [缓存] 验证 token")
        try:
            center_resp = api_get(server, CUSTOMER_CENTER_URL, cache_token, proxies)
            if center_resp.get("status"):
                print("✅ [缓存] token 有效")
                return cache_token, None
        except Exception as exc:
            print(f"⚠️ [缓存] 验证异常: {exc}")
        print("⚠️ [缓存] token 已失效，重新登录")

    code = get_code(server)
    if not code:
        return None, None

    token, raw_login = login_by_code(server, code, proxies)
    if not token:
        return None, raw_login

    expire_time = None
    if raw_login and isinstance(raw_login, dict):
        inner = raw_login.get("data")
        if isinstance(inner, dict):
            expire_time = inner.get("expireTime") or inner.get("expire_time")
            expires_in = inner.get("expiresIn")
            if not expire_time and isinstance(expires_in, (int, float)) and expires_in > 0:
                expire_time = datetime.fromtimestamp(time.time() + expires_in).isoformat()
    if not expire_time:
        expire_time = datetime.fromtimestamp(time.time() + 24 * 3600).isoformat()
    elif not isinstance(expire_time, str):
        expire_time = datetime.fromtimestamp(expire_time / 1000).isoformat()
    set_cached_token(server, token, expire_time)
    return token, raw_login


def get_user_info(server: str, token: str, proxies: Dict[str, str] | None) -> str:
    """获取用户信息，返回手机号"""
    data = api_get(server, PERSONAL_INFO_URL, token, proxies, {"appid": APPID})
    if data.get("status"):
        mobile = safe_data(data).get("mobilePhone", "")
        print(f"👤 [用户] {mobile} 登录成功~")
        return str(mobile)

    print(f"⚠️ [用户] 获取用户信息失败: {data.get('message') or json_preview(data, 300)}")
    return "-"


def get_sign_in_status(server: str, token: str, proxies: Dict[str, str] | None) -> str:
    """查询签到状态，未签到则自动签到"""
    data = api_post(server, SIGN_STATUS_URL, token, proxies, {
        "activityId": ACTIVITY_ID,
        "appid": APPID,
    })
    if not data.get("status"):
        msg = data.get("message") or json_preview(data, 300)
        print(f"⚠️ [签到] 查询签到状态失败: {msg}")
        return f"查询签到状态失败: {msg}"

    sign_data = safe_data(data)
    sign_days = sign_data.get("signDays", 0)
    sign_status = sign_data.get("signStatus")

    if sign_status == 1:
        print(f"✅ [签到] 今天已经签到过了")
        print(f"📅 [签到] 已连续签到{sign_days}天")
        return f"今天已签到 | 已连续签到{sign_days}天"

    wait_time = random.uniform(3.0, 5.0)
    print(f"⏳ [间隔] 签到前等待 {wait_time:.1f}s")
    sleep(wait_time)
    return sign(server, token, proxies)


def sign(server: str, token: str, proxies: Dict[str, str] | None) -> str:
    """签到（takePartInSign，带 MD5 签名）"""
    timestamp = int(time.time() * 1000)
    data = api_post(server, SIGN_URL, token, proxies, {
        "activityId": ACTIVITY_ID,
        "storeId": STORE_ID,
        "timestamp": timestamp,
        "signature": get_sign(timestamp, SIGN_USER_ID),
        "appid": APPID,
    })
    if data.get("status"):
        print("✅ [签到] 签到成功")
        return "签到成功"

    msg = data.get("message") or json_preview(data, 300)
    print(f"❌ [签到] 签到失败：{msg}")
    return f"签到失败: {msg}"


def points_info(server: str, token: str, proxies: Dict[str, str] | None) -> Tuple[str, str]:
    """积分查询，返回 (当前积分, 过期提示)"""
    data = api_post(server, POINTS_INFO_URL, token, proxies, {"appid": APPID})
    if not data.get("status"):
        print(f"⚠️ [积分] 获取积分失败: {data.get('message') or json_preview(data, 300)}")
        return "-", "-"

    points_data = safe_data(data)
    total_points = points_data.get("totalPoints", 0)
    soon_expired = points_data.get("soonExpiredPoints", 0)
    expired_time = points_data.get("expiredTime", "")

    print(f"💰 [积分] 当前积分：{total_points}")
    if to_float(soon_expired) > 0:
        expired_msg = f"{soon_expired}积分将在{expired_time}失效"
        print(f"⌛ [积分] {expired_msg}")
    else:
        expired_msg = "暂无过期积分"
        print(f"⌛ [积分] {expired_msg}")
    return str(total_points), expired_msg


def run_account(index: int, total: int, server: str) -> Dict[str, Any]:
    result = {
        "server": server,
        "success": False,
        "proxyStatus": "未使用代理",
        "proxyIp": "-",
        "token": "-",
        "mobile": "-",
        "signMsg": "-",
        "points": "-",
        "expiredMsg": "-",
        "error": "",
    }

    log_account_header(index, total, server)

    proxies, proxy_ip = get_valid_proxy(server)
    result["proxyStatus"] = "使用专属代理" if proxies else "使用直连"
    result["proxyIp"] = proxy_ip or "-"

    sleep(PROXY_FETCH_INTERVAL)

    delay = random.randint(2, 6)
    print(f"⏳ [延迟] 启动延迟 {delay}s")
    sleep(delay)

    token, raw_login = login_with_cache(server, proxies)
    if not token:
        result["error"] = f"登录失败: {json_preview(raw_login)}"
        return result

    result["token"] = mask(token)

    try:
        wait_time = random.uniform(0.8, 1.2)
        print(f"⏳ [间隔] 等待 {wait_time:.1f}s")
        sleep(wait_time)
        result["mobile"] = get_user_info(server, token, proxies)

        wait_time = random.uniform(1.0, 1.5)
        print(f"⏳ [间隔] 等待 {wait_time:.1f}s")
        sleep(wait_time)
        result["signMsg"] = get_sign_in_status(server, token, proxies)

        wait_time = random.uniform(1.0, 1.5)
        print(f"⏳ [间隔] 等待 {wait_time:.1f}s")
        sleep(wait_time)
        result["points"], result["expiredMsg"] = points_info(server, token, proxies)

        result["success"] = True
        return result

    except Exception as exc:
        result["error"] = traceback.format_exc().strip()
        print(f"❌ [账号] 执行失败: {exc}")
        return result


def build_notify(results: List[Dict[str, Any]]) -> str:
    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    content = f"""🥤 馬伍旺饮料厂任务结果

━━━━━━━━━━━━━━━━━━━━
🏁 总结：{success_count} 成功 / {fail_count} 失败
🕒 时间：{now_text()}
━━━━━━━━━━━━━━━━━━━━
"""

    for idx, res in enumerate(results, 1):
        icon = "✅" if res["success"] else "❌"

        content += f"""
🧩 账号 {idx}
📱 手机号：{res["mobile"]}
📝 签到：{res["signMsg"]}
💰 积分：{res["points"]}
⌛ 过期提示：{res["expiredMsg"]}
{icon} 结果：{"成功" if res["success"] else "失败"}
"""

        if not res["success"]:
            content += f"❌ 原因：{res['error']}\n"

        content += "━━━━━━━━━━━━━━━━━━━━\n"

    return content


def main() -> None:
    log_title()

    results: List[Dict[str, Any]] = []

    for index, server in enumerate(SERVERS, 1):
        try:
            result = run_account(index, len(SERVERS), server)
            results.append(result)
        except Exception as exc:
            print(f"❌ [主程序] {server} 执行异常: {exc}")
            results.append({
                "server": server,
                "success": False,
                "proxyStatus": "-",
                "proxyIp": "-",
                "token": "-",
                "mobile": "-",
                "signMsg": "-",
                "points": "-",
                "expiredMsg": "-",
                "error": traceback.format_exc().strip(),
            })

        if index < len(SERVERS):
            print("⏳ [间隔] 等待 2s 后处理下一个账号")
            sleep(2)

    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🏁 馬伍旺饮料厂任务执行完成                    ║")
    print(f"║ ✅ 成功: {success_count:<39}║")
    print(f"║ ❌ 失败: {fail_count:<39}║")
    print(f"║ 🕒 结束时间: {now_text():<32}║")
    print("╚" + "═" * 50 + "╝")

    send_pushplus("🥤 馬伍旺饮料厂任务完成", build_notify(results))


# --- YYB compatibility layer (managed) ---
import os as _yyb_os
import json as _yyb_json

def _yyb_accounts():
    result = []
    for line in _yyb_os.getenv("YYB_SERVER", "").splitlines():
        line = line.strip()
        if not line or "@" not in line or line == "[object Object]":
            continue
        endpoint, ref = (part.strip() for part in line.split("@", 1))
        if endpoint and ref:
            if not endpoint.startswith(("http://", "https://")):
                endpoint = "http://" + endpoint
            result.append(endpoint.rstrip("/") + "@" + ref)
    return result


def _yyb_parts(server):
    value = str(server).strip()
    if "@" not in value:
        return value.rstrip("/"), ""
    return value.rsplit("@", 1)[0].rstrip("/"), value.rsplit("@", 1)[1]


def _yyb_appid(args, kwargs):
    appid = kwargs.get("appid") or kwargs.get("app_id")
    if not appid and args and isinstance(args[0], str):
        appid = args[0]
    if not appid:
        appid = globals().get("APPID") or globals().get("APP_ID") or ""
    if isinstance(appid, (list, tuple)):
        appid = appid[0] if appid else ""
    return str(appid)


def _yyb_json_request(server, path, appid, payload=None):
    import requests
    endpoint, ref = _yyb_parts(server)
    if not endpoint or not ref or not appid:
        raise RuntimeError("YYB 参数不完整：需要 地址@账号ID 和 app_id")
    headers = {}
    api_key = _yyb_os.getenv("YYB_API_KEY", "").strip()
    if api_key:
        headers["Authorization"] = "Bearer " + api_key
    response = requests.post(
        endpoint + path,
        json={"ref": ref, "app_id": str(appid), **(payload or {})},
        headers=headers,
        timeout=30,
    )
    try:
        body = response.json()
    except ValueError as exc:
        raise RuntimeError("YYB 返回非 JSON") from exc
    if response.status_code >= 400:
        raise RuntimeError(str(body.get("message") or body.get("msg") or body))
    return body


def _yyb_find_code(value):
    if isinstance(value, dict):
        if value.get("code") not in (None, "", "null", "invalid") and isinstance(value.get("code"), str):
            return value["code"]
        for child in value.values():
            found = _yyb_find_code(child)
            if found:
                return found
    elif isinstance(value, list):
        for child in value:
            found = _yyb_find_code(child)
            if found:
                return found
    return None


def _yyb_code(server, *args, **kwargs):
    body = _yyb_json_request(server, "/wxapp/getCode", _yyb_appid(args, kwargs))
    code = _yyb_find_code(body)
    if not code:
        raise RuntimeError(str(body.get("msg") or body.get("message") or "YYB 未返回 wx.login code"))
    return str(code)


def _yyb_phone(server, *args, **kwargs):
    body = _yyb_json_request(server, "/wxapp/getPhoneNumber", _yyb_appid(args, kwargs))
    return body.get("result") or body.get("data") or body


if _yyb_accounts():
    SERVERS = _yyb_accounts()


_yyb_original_get_code = get_code


def get_code(server, *args, **kwargs):
    if "@" in str(server):
        phone_code = kwargs.get("phone_code") is True or (args and args[0] is True)
        if phone_code:
            body = _yyb_phone(server)
            code = _yyb_find_code(body)
            if not code:
                raise RuntimeError("YYB 未返回手机号授权 code")
            return str(code)
        return _yyb_code(server, *args, **kwargs)
    return _yyb_original_get_code(server, *args, **kwargs)


if "get_code_for" in globals():
    _yyb_original_get_code_for = get_code_for

    def get_code_for(server, appid):
        if "@" in str(server):
            return _yyb_code(server, appid)
        return _yyb_original_get_code_for(server, appid)


def get_phone_payload(server, *args, **kwargs):
    if "@" in str(server):
        return _yyb_phone(server, *args, **kwargs)
    raise RuntimeError("当前账号不是 YYB_SERVER 格式，无法获取手机号授权包")


# Adapt the two common source-specific phone helpers when present.
if "get_phone_number_payload" in globals():
    get_phone_number_payload = get_phone_payload
if "get_phone_authorize" in globals():
    get_phone_authorize = get_phone_payload
if "get_phone_data" in globals():
    get_phone_data = get_phone_payload
if "get_phone_package" in globals():
    _yyb_original_get_phone_package = get_phone_package

    def get_phone_package(server, *args, **kwargs):
        if "@" not in str(server):
            return _yyb_original_get_phone_package(server, *args, **kwargs)
        body = _yyb_phone(server, *args, **kwargs)
        # YYB keeps the upstream response shape. Do not invent encryptedData/iv.
        if isinstance(body, dict):
            result = body.get("result") if isinstance(body.get("result"), dict) else body
            data = result.get("data") if isinstance(result, dict) and isinstance(result.get("data"), dict) else result
            raw = data.get("raw") if isinstance(data, dict) and isinstance(data.get("raw"), dict) else data
            if isinstance(raw, dict):
                return {
                    "authCode": str(raw.get("code") or data.get("code") or ""),
                    "encryptPhoneNumber": str(raw.get("encryptedData") or ""),
                    "initVector": str(raw.get("iv") or ""),
                }
        return {"authCode": "", "encryptPhoneNumber": "", "initVector": ""}
if "get_userinfo_blob" in globals():
    _yyb_original_get_userinfo_blob = get_userinfo_blob

    def get_userinfo_blob(server):
        if "@" not in str(server):
            return _yyb_original_get_userinfo_blob(server)
        body = _yyb_json_request(server, "/wx/getuserinfo", _yyb_appid((), {}))
        info = body.get("user_info")
        # /wx/getuserinfo is a profile endpoint; it is not a source of
        # encryptedData/iv/signature. Never fabricate those fields.
        if not isinstance(info, dict):
            return None
        return {"userInfo": info, "rawData": _yyb_json.dumps(info, ensure_ascii=False), "errMsg": "getUserInfo:ok"}
# --- end YYB compatibility layer ---

if __name__ == "__main__":
    main()

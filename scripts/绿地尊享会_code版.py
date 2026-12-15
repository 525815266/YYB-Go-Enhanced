#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 绿地尊享会
# cron: 16 9 * * *
# new Env('绿地尊享会');

# ========== 企业微信推送配置（可选） ==========
QYWX_TOKEN = __import__("os").getenv("QYWX_TOKEN", "")  # 企业微信机器人 Webhook key（机器人地址 ?key= 后面的值，留空不推送）

# ==========================================================
# 功能说明：code 换 token（含缓存与自动刷新）
# 机制：本地 code 服务获取微信 code → 换取 token → 缓存到本地 JSON；
#       下次运行先读取缓存 token，并调用用户信息接口验证是否仍有效；
#       有效则直接复用（无需再获取 code）；失效或过期则重新获取 code 自动刷新。
# ==========================================================


"""
绿地尊享会（绿地酒店）动态 code 版

功能：
  1. 本地 code 服务获取微信 code
  2. code 换 openid 后调用 memberLoginOpen.json 登录（memberToken 缓存复用，失效自动刷新）
     ⚠️ 登录接口为推断，未经真机验证，失败请抓包核对
  3. 获取签到活动配置（wechatSignConfig）
  4. 每日签到（wechatSign）
  5. 查询并领取连续签到奖励（wechatSignRecord / getWechatSignAward）
  6. 查询积分余额
  7. PushPlus 推送
  8. 品赞代理，业务请求优先代理，失败直连兜底

环境变量：
  PLUSPLUS_TOKEN    PushPlus token，可选
  QYWX_TOKEN        企业微信机器人 Webhook key，可选（机器人地址 ?key= 后面的值）
  PROXY_API         品赞代理提取 API，可选
  PROXY_TYPE        http / socks5，默认 http

依赖：
  pip install requests
  socks5 代理需：
  pip install requests[socks]
"""

import json
import os
import random
import time
import traceback
from datetime import datetime
from typing import Any, Dict, List, Tuple
from urllib.parse import quote

import requests


APP_NAME = "绿地尊享会酒店"
# 多 appid：[0] 小程序 appid（code 服务使用/登录），[1] 商户 appid（签到配置与签到接口），[2] 第三方平台 componentAppid
APPID = ("wx17d27ce1cca04bd7", "wx4a359c7b9ddf878b", "wxe715bd146a4e468b")

SERVERS = [
    "127.0.0.1:8088",
]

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

BASE_URL = "https://wx4a359c7b9ddf878b.wx.gcihotel.net"

SIGN_CONFIG_URL = f"{BASE_URL}/guardian/api/wechat/platform/sign/wechatSignConfig.json"
OPENID_URL = f"{BASE_URL}/guardian/api/wechat/getOpenId.json"
LOGIN_URL = f"{BASE_URL}/guardian/api/member/memberLoginOpen.json"
SIGN_URL = f"{BASE_URL}/guardian/api/wechat/platform/sign/wechatSign.json"
SIGN_RECORD_URL = f"{BASE_URL}/guardian/api/wechat/platform/sign/wechatSignRecord.json"
SIGN_AWARD_URL = f"{BASE_URL}/guardian/api/wechat/platform/sign/getWechatSignAward.json"

HOTEL_GROUP_CODE = "GIHG"

COOKIE_FILE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "lvdicookie.json")

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/132.0.0.0 Safari/537.36 "
    "MicroMessenger/7.0.20.1781(0x6700143B) NetType/WIFI "
    "MiniProgramEnv/Windows WindowsWechat/WMPF WindowsWechat(0x63090a13) "
    "UnifiedPCWindowsWechat(0xf2541022) XWEB/16467"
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


def mask_mobile(mobile: str) -> str:
    mobile = str(mobile or "")
    if len(mobile) <= 7:
        return mobile
    return f"{mobile[:3]}****{mobile[-4:]}"


def log_title() -> None:
    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🏨 绿地尊享会动态 code 版                     ║")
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
            params={"appId": APPID[0]},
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


def common_headers(token: str | None = None) -> Dict[str, str]:
    headers = {
        "User-Agent": USER_AGENT,
        "Content-Type": "application/json",
        "Accept": "*/*",
        "Referer": f"https://wx4a359c7b9ddf878b.wx.gcihotel.net/wechat/?/",
        "Accept-Language": "zh-CN,zh;q=0.9",
    }
    if token:
        headers["memberToken"] = token
    return headers


def extract_openid(data: Any) -> str | None:
    if not isinstance(data, dict):
        return None

    ret_val = data.get("retVal") or {}
    inner = data.get("data") or {}
    candidates = [
        ret_val.get("openid"),
        ret_val.get("openId"),
        data.get("openid"),
        data.get("openId"),
        inner.get("openid"),
        inner.get("openId"),
    ]

    for item in candidates:
        if item and item != "null":
            return str(item)

    return None


def login_by_code(server: str, code: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    """code 换 openid（推断接口）后调用 memberLoginOpen.json 登录，memberToken 放请求头"""
    try:
        print("🔐 [登录] 使用 code 换 openid")
        openid_resp = api_get(
            server,
            f"{OPENID_URL}?code={quote(code)}&appid={APPID[1]}&componentAppid={APPID[2]}",
            "",
            proxies,
        )
        openid = extract_openid(openid_resp)
        if not openid:
            print(f"❌ [登录] code 换 openid 失败: {json_preview(openid_resp)}")
            return None, openid_resp

        print("🔐 [登录] 使用 openid 登录")
        login_resp = api_get(
            server,
            (
                f"{LOGIN_URL}?hotelCode=0&hotelGroupCode={HOTEL_GROUP_CODE}&hotelGroupId=1"
                f"&openid={quote(openid)}&appid={APPID[0]}&componentAppid={APPID[2]}"
            ),
            "",
            proxies,
        )
        if login_resp.get("result") != 1:
            print(f"❌ [登录] 登录失败: {login_resp.get('msg') or '未知原因'}")
            return None, login_resp

        ret = login_resp.get("retVal") or {}
        member_token = ret.get("memberToken")
        if member_token:
            print(f"✅ [登录] memberToken 获取成功: {mask(member_token)}")
            return str(member_token), {
                "openid": openid,
                "memberId": str(ret.get("memberId") or ""),
                "memberName": str(ret.get("name") or ""),
                "raw": login_resp,
            }

        print(f"❌ [登录] 未识别 memberToken 字段: {json_preview(login_resp)}")
        return None, login_resp
    except Exception as exc:
        print(f"❌ [登录] 请求异常: {exc}")
        return None, None


def api_get(server: str, url: str, token: str, proxies: Dict[str, str] | None) -> Dict[str, Any]:
    response = request_with_proxy(
        "GET",
        url,
        headers=common_headers(token),
        proxies=proxies,
        server=server,
    )
    try:
        return response.json()
    except Exception:
        return {
            "result": -1,
            "msg": f"JSON解析失败: {response.text[:300]}",
        }


def api_post(server: str, url: str, token: str, proxies: Dict[str, str] | None, payload: Dict[str, Any]) -> Dict[str, Any]:
    response = request_with_proxy(
        "POST",
        url,
        headers=common_headers(token),
        json=payload,
        proxies=proxies,
        server=server,
    )
    try:
        return response.json()
    except Exception:
        return {
            "result": -1,
            "msg": f"JSON解析失败: {response.text[:300]}",
        }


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


def set_cached_token(server: str, token: str, expire_time: str, extras: Dict[str, Any] | None = None) -> None:
    cache = load_token_cache()
    entry = {
        "token": token,
        "expireTime": expire_time,
        "updateTime": datetime.now().isoformat(),
    }
    if extras:
        entry.update(extras)
    cache[server] = entry
    save_token_cache(cache)


def query_points(server: str, token: str, member_id: str, openid: str, proxies: Dict[str, str] | None) -> Dict[str, Any]:
    """带 memberToken/memberId 重新拉取会员信息（含积分余额），同时用于缓存 token 有效性验证"""
    return api_get(
        server,
        (
            f"{LOGIN_URL}?hotelCode=0&hotelGroupCode={HOTEL_GROUP_CODE}&hotelGroupId=1"
            f"&memberId={quote(member_id)}&openid={quote(openid)}"
            f"&appid={APPID[0]}&componentAppid={APPID[2]}&memberToken={quote(token)}"
        ),
        token,
        proxies,
    )


def login_with_cache(server: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    """优先使用缓存 memberToken（会员信息接口验证），失效自动 code 刷新"""
    cache_token = get_cached_token(server)
    if cache_token:
        entry = load_token_cache().get(server) or {}
        cached_openid = str(entry.get("openid") or "")
        cached_member_id = str(entry.get("memberId") or "")
        if cached_openid and cached_member_id:
            print("🔍 [缓存] 验证 token")
            try:
                points_resp = query_points(server, cache_token, cached_member_id, cached_openid, proxies)
                if points_resp.get("result") == 1:
                    print("✅ [缓存] token 有效")
                    return cache_token, {
                        "openid": cached_openid,
                        "memberId": cached_member_id,
                        "memberName": str(entry.get("memberName") or ""),
                    }
            except Exception as exc:
                print(f"⚠️ [缓存] 验证异常: {exc}")
            print("⚠️ [缓存] token 已失效，重新登录")

    code = get_code(server)
    if not code:
        return None, None

    token, raw_login = login_by_code(server, code, proxies)
    if not token:
        return None, raw_login

    extras = {
        "openid": str((raw_login or {}).get("openid") or ""),
        "memberId": str((raw_login or {}).get("memberId") or ""),
        "memberName": str((raw_login or {}).get("memberName") or ""),
    }
    expire_time = None
    raw = (raw_login or {}).get("raw")
    if isinstance(raw, dict):
        ret = raw.get("retVal")
        if isinstance(ret, dict):
            expire_time = ret.get("expireTime") or ret.get("expire_time")
            expires_in = ret.get("expiresIn")
            if not expire_time and isinstance(expires_in, (int, float)) and expires_in > 0:
                expire_time = datetime.fromtimestamp(time.time() + expires_in).isoformat()
    if not expire_time:
        expire_time = datetime.fromtimestamp(time.time() + 24 * 3600).isoformat()
    elif not isinstance(expire_time, str):
        expire_time = datetime.fromtimestamp(expire_time / 1000).isoformat()
    set_cached_token(server, token, expire_time, extras)
    return token, extras


def get_sign_code(server: str, proxies: Dict[str, str] | None) -> str | None:
    config_resp = api_get(
        server,
        f"{SIGN_CONFIG_URL}?appid={APPID[1]}&componentAppid={APPID[2]}",
        "",
        proxies,
    )
    if config_resp.get("result") == 1 and (config_resp.get("retVal") or {}).get("code"):
        sign_code = config_resp["retVal"]["code"]
        print(f"🗓️ [签到] 签到活动ID：{sign_code}")
        return str(sign_code)

    print(f"❌ [签到] 获取签到活动配置失败: {config_resp.get('msg') or json_preview(config_resp, 300)}")
    return None


def claim_continuous_award(server: str, token: str, sign_code: str, openid: str, member_id: str, proxies: Dict[str, str] | None) -> str:
    record_resp = api_get(
        server,
        (
            f"{SIGN_RECORD_URL}?signCode={quote(sign_code)}&appid={APPID[1]}&componentAppid={APPID[2]}"
            f"&memberId={quote(member_id)}&openid={quote(openid)}&memberToken={quote(token)}"
        ),
        token,
        proxies,
    )
    if record_resp.get("result") != 1:
        print(f"⚠️ [连续奖励] 查询连续签到奖励失败: {record_resp.get('msg') or '未知原因'}")
        return "-"

    ret = record_resp.get("retVal") or {}
    if ret.get("hasUnReceivedAward") != "F":
        return "无可领连续奖励"

    print("🎁 [连续奖励] 检测到可领取连续签到奖励，准备领取...")
    award_uuid = None
    sign_days_list = ret.get("signDaysList")
    if isinstance(sign_days_list, dict):
        for day_arr in sign_days_list.values():
            if not isinstance(day_arr, list):
                continue
            for item in day_arr:
                is_receive = item.get("isReceive")
                is_award = item.get("isAward")
                points = item.get("points")
                if (is_receive in ("F", False)) and (is_award == "T" or (isinstance(points, (int, float)) and points > 0)):
                    award_uuid = item.get("uuid") or item.get("signRecordUuid")
                    break
            if award_uuid:
                break

    if not award_uuid:
        award_uuid = (
            ret.get("awardRecordUuid")
            or (ret.get("awardRecord") or {}).get("uuid")
            or ((ret.get("awardRecordList") or [{}])[0]).get("awardRecordUuid")
            or ((ret.get("awardRecordList") or [{}])[0]).get("uuid")
            or ((ret.get("list") or [{}])[0]).get("awardRecordUuid")
            or ((ret.get("list") or [{}])[0]).get("uuid")
        )

    if not award_uuid:
        print("⚠️ [连续奖励] 未找到可用的 awardRecordUuid，跳过领取")
        return "未找到可领奖励记录"

    claim_resp = api_get(
        server,
        (
            f"{SIGN_AWARD_URL}?signCode={quote(sign_code)}&openid={quote(openid)}"
            f"&awardRecordUuid={quote(str(award_uuid))}&memberId={quote(member_id)}"
            f"&appid={APPID[1]}&componentAppid={APPID[2]}&hotelGroupCode={HOTEL_GROUP_CODE}&memberToken={quote(token)}"
        ),
        token,
        proxies,
    )
    if claim_resp.get("result") == 1:
        msg = f"领取成功 {claim_resp.get('msg') or ''}".strip()
        print(f"✅ [连续奖励] {msg}")
        return msg

    msg = claim_resp.get("msg") or "未知原因"
    print(f"❌ [连续奖励] 领取失败: {msg}")
    return f"领取失败: {msg}"


def run_account(index: int, total: int, server: str) -> Dict[str, Any]:
    result = {
        "server": server,
        "success": False,
        "proxyStatus": "未使用代理",
        "proxyIp": "-",
        "token": "-",
        "memberMsg": "-",
        "signMsg": "-",
        "awardMsg": "-",
        "pointsMsg": "-",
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
        openid = str((raw_login or {}).get("openid") or "")
        member_id = str((raw_login or {}).get("memberId") or "")
        member_name = str((raw_login or {}).get("memberName") or "")

        if member_name:
            result["memberMsg"] = member_name
            print(f"👤 [会员] {member_name}")

        sign_code = get_sign_code(server, proxies)
        if not sign_code:
            result["error"] = "获取签到活动配置失败"
            return result

        sign_resp = api_post(
            server,
            SIGN_URL,
            token,
            proxies,
            {
                "signCode": sign_code,
                "openid": openid,
                "memberId": member_id,
                "memberName": member_name,
                "appid": APPID[1],
                "componentAppid": APPID[2],
                "hotelGroupCode": HOTEL_GROUP_CODE,
                "memberToken": token,
            },
        )
        if sign_resp.get("result") == 1:
            points = (sign_resp.get("retVal") or {}).get("points") or 0
            result["signMsg"] = f"签到成功，获得 {points} 积分"
            print(f"✅ [签到] {result['signMsg']}")
        else:
            result["signMsg"] = f"签到失败: {sign_resp.get('msg') or '未知原因'}"
            print(f"❌ [签到] {result['signMsg']}")

        try:
            result["awardMsg"] = claim_continuous_award(server, token, sign_code, openid, member_id, proxies)
        except Exception as exc:
            result["awardMsg"] = "-"
            print(f"⚠️ [连续奖励] 查询/领取连续签到奖励异常: {exc}")

        points_resp = query_points(server, token, member_id, openid, proxies)
        if points_resp.get("result") == 1:
            balance = (points_resp.get("retVal") or {}).get("pointBalance", 0)
            result["pointsMsg"] = f"{balance} 积分"
            print(f"🧧 [积分] 当前账号共有 {balance} 积分")
        else:
            print(f"⚠️ [积分] 获取积分信息失败: {points_resp.get('msg') or '未知原因'}")

        result["success"] = True
        return result

    except Exception as exc:
        result["error"] = traceback.format_exc().strip()
        print(f"❌ [账号] 执行失败: {exc}")
        return result


def build_notify(results: List[Dict[str, Any]]) -> str:
    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    content = f"""🏨 绿地尊享会任务结果

━━━━━━━━━━━━━━━━━━━━
🏁 总结：{success_count} 成功 / {fail_count} 失败
🕒 时间：{now_text()}
━━━━━━━━━━━━━━━━━━━━
"""

    for idx, res in enumerate(results, 1):
        icon = "✅" if res["success"] else "❌"

        content += f"""
🧩 账号 {idx}
👤 会员：{res["memberMsg"]}
📝 签到：{res["signMsg"]}
🎁 连续奖励：{res["awardMsg"]}
🧧 积分：{res["pointsMsg"]}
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
                "memberMsg": "-",
                "signMsg": "-",
                "awardMsg": "-",
                "pointsMsg": "-",
                "error": traceback.format_exc().strip(),
            })

        if index < len(SERVERS):
            print("⏳ [间隔] 等待 2s 后处理下一个账号")
            sleep(2)

    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🏁 绿地尊享会任务执行完成                      ║")
    print(f"║ ✅ 成功: {success_count:<39}║")
    print(f"║ ❌ 失败: {fail_count:<39}║")
    print(f"║ 🕒 结束时间: {now_text():<32}║")
    print("╚" + "═" * 50 + "╝")

    send_pushplus("🏨 绿地尊享会任务完成", build_notify(results))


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

#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 丸雅臻选
# cron: 33 18 * * *
# new Env('丸雅臻选');

# ========== 企业微信推送配置（可选） ==========
QYWX_TOKEN = __import__("os").getenv("QYWX_TOKEN", "")  # 企业微信机器人 Webhook key（机器人地址 ?key= 后面的值，留空不推送）

# ==========================================================
# 功能说明：code 换 token（含缓存与自动刷新）
# 机制：本地 code 服务获取微信 code → 换取 token → 缓存到本地 JSON；
#       下次运行先读取缓存 token，并调用用户信息接口验证是否仍有效；
#       有效则直接复用（无需再获取 code）；失效或过期则重新获取 code 自动刷新。
# ==========================================================


"""
丸雅臻选微信小程序动态 code 版（有赞微商城每日签到得积分）

功能：
  1. 本地 code 服务获取微信 code
  2. /wscshop/weapp/authorize.json 使用 code 静默登录换 accessToken
  3. 查询积分（wscump/integral/user_points）
  4. 签到活动信息与每日签到（show_checkin_page_v2 / checkinV2）
  5. PushPlus 推送
  6. 品赞代理，业务请求优先代理，失败直连兜底

环境变量：
  code 服务列表：127.0.0.1:8088（CODE_SERVER 可覆盖为单个地址）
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
import re
import time
import traceback
from datetime import datetime
from typing import Any, Dict, List, Tuple
from urllib.parse import quote, urlencode

import requests


APP_NAME = "丸雅臻选微信小程序"
APPID = "wx35322299c6492f6e"

SERVERS = [
    "127.0.0.1:8088",
]

if os.getenv("CODE_SERVER"):
    SERVERS = [os.getenv("CODE_SERVER")]

KDT_ID = "100939936"
USER_VERSION = "2.219.11.101"
CLIENT_BIZ = "weapp_wsc"
PAGE_VERSION = "0"  # Referer 里的版本号，仅用于伪装来源，不参与校验

PLUSPLUS_TOKEN = os.getenv("PLUSPLUS_TOKEN", "")
PROXY_API = os.getenv("PROXY_API", "")
PROXY_TYPE = os.getenv("PROXY_TYPE", "http").lower()

PROXY_RETRY_TIMES = 3
PROXY_VALIDATE_URL = "http://httpbin.org/ip"
PROXY_FETCH_INTERVAL = 3
ENABLE_DIRECT_FALLBACK = True
REQUEST_TIMEOUT = 30

API_BASE = "https://h5.youzan.com"
LOGIN_URL = f"{API_BASE}/wscshop/weapp/authorize.json"
POINTS_PATH = "wscump/integral/user_points.json"
CHECKIN_PAGE_PATH = "wscump/checkin/show_checkin_page_v2.json"
CHECKIN_PATH = "wscump/checkin/checkinV2.json"

COOKIE_FILE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "wyzxcookie.json")

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) MicroMessenger/3.9.12 MiniProgramEnv/Windows "
    "WindowsWechat/WMPF"
)

# 响应 Set-Cookie 按账号（code 服务地址）暂存，登录/业务请求间透传
COOKIE_BY_SERVER: Dict[str, str] = {}


def now_text() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def sleep(seconds: float) -> None:
    time.sleep(seconds)


def mask(value: Any) -> str:
    value = str(value or "")
    if len(value) <= 12:
        return value
    return f"{value[:6]}...{value[-6:]}"


def mask_phone(phone: Any) -> str:
    return re.sub(r"^(\d{3})\d{4}(\d{4})$", r"\1****\2", str(phone or ""))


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
    print("║ 🧴 丸雅臻选小程序动态 code 版                  ║")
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


def build_extra_data(session_id: str = "") -> str:
    return json.dumps(
        {
            "sid": session_id,
            "version": USER_VERSION,
            "clientType": "weapp-miniprogram",
            "client": "weapp",
            "bizEnv": "wsc",
        },
        separators=(",", ":"),
    )


def build_url(api_path: str, access_token: str = "", query: Dict[str, Any] | None = None) -> str:
    pathname = api_path.lstrip("/")
    params: Dict[str, Any] = {
        "app_id": APPID,
        "kdt_id": KDT_ID,
        "access_token": access_token or "",
    }
    params.update(query or {})
    return f"{API_BASE}/{pathname}?{urlencode(params)}"


def common_headers(session_id: str = "", with_json: bool = False) -> Dict[str, str]:
    headers = {
        "User-Agent": USER_AGENT,
        "Referer": f"https://servicewechat.com/{APPID}/{PAGE_VERSION}/page-frame.html",
        "Accept": "*/*",
        "Extra-Data": build_extra_data(session_id),
    }
    if with_json:
        headers["Content-Type"] = "application/json"
    cookie = COOKIE_BY_SERVER.get("_current", "")
    if cookie:
        headers["Cookie"] = cookie
    return headers


def extract_token(data: Any) -> str | None:
    if not isinstance(data, dict):
        return None

    candidates = [
        data.get("accessToken"),
        data.get("access_token"),
    ]

    inner = data.get("data")
    if isinstance(inner, dict):
        candidates.extend([
            inner.get("accessToken"),
            inner.get("access_token"),
        ])

    for item in candidates:
        if item and item != "null":
            return str(item)

    return None


def update_cookie(response: requests.Response) -> None:
    try:
        set_cookie = response.headers.get("set-cookie") or ""
        if set_cookie:
            items = [item.split(";")[0] for item in set_cookie.split(", ") if item]
            COOKIE_BY_SERVER["_current"] = "; ".join(items)
    except Exception:
        pass


def login_by_code(
    server: str,
    code: str,
    proxies: Dict[str, str] | None,
) -> Tuple[Dict[str, str] | None, Dict[str, Any] | None]:
    try:
        print("🔐 [登录] 使用 code 换 token")
        resp = api_post(
            server,
            LOGIN_URL,
            {},
            proxies,
            payload={
                "appId": APPID,
                "clientBiz": CLIENT_BIZ,
                "code": code,
            },
            skip_token=True,
        )

        if resp.get("code") != 0:
            print(f"❌ [登录] 登录失败: {resp.get('msg') or resp.get('message') or json_preview(resp)}")
            return None, resp

        data = safe_data(resp)
        access_token = str(data.get("accessToken") or data.get("access_token") or "")
        session_id = str(data.get("sessionId") or data.get("session_id") or "")
        if not access_token:
            print(f"❌ [登录] 未识别 token 字段: {json_preview(resp)}")
            return None, resp

        print(f"✅ [登录] token 获取成功: {mask(access_token)}")
        nickname = data.get("nick_name") or data.get("nickName") or ""
        mobile = data.get("mobile") or ""
        if nickname or mobile:
            print(f"👤 [登录] {nickname} {mask_phone(mobile)}")

        return {"accessToken": access_token, "sessionId": session_id}, resp
    except Exception as exc:
        print(f"❌ [登录] 请求异常: {exc}")
        return None, None


def api_get(
    server: str,
    url: str,
    token_info: Dict[str, str],
    proxies: Dict[str, str] | None,
) -> Dict[str, Any]:
    response = request_with_proxy(
        "GET",
        url,
        headers=common_headers(token_info.get("sessionId", "") if token_info else ""),
        proxies=proxies,
        server=server,
    )
    update_cookie(response)
    try:
        return response.json()
    except Exception:
        return {
            "code": -1,
            "msg": f"JSON解析失败: {response.text[:300]}",
        }


def api_post(
    server: str,
    url: str,
    token_info: Dict[str, str],
    proxies: Dict[str, str] | None,
    payload: Dict[str, Any] | None = None,
    skip_token: bool = False,
) -> Dict[str, Any]:
    if not skip_token:
        url = build_url(url, (token_info or {}).get("accessToken", ""))
    response = request_with_proxy(
        "POST",
        url,
        headers=common_headers((token_info or {}).get("sessionId", ""), with_json=True),
        json=payload or {},
        proxies=proxies,
        server=server,
    )
    update_cookie(response)
    try:
        return response.json()
    except Exception:
        return {
            "code": -1,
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


def set_cached_token(
    server: str,
    token: str,
    expire_time: str,
    extra: Dict[str, Any] | None = None,
) -> None:
    cache = load_token_cache()
    entry: Dict[str, Any] = {
        "token": token,
        "expireTime": expire_time,
        "updateTime": datetime.now().isoformat(),
    }
    if extra:
        entry.update(extra)
    cache[server] = entry
    save_token_cache(cache)


def remove_cached_token(server: str) -> None:
    cache = load_token_cache()
    if server in cache:
        del cache[server]
        try:
            with open(COOKIE_FILE, "w", encoding="utf-8") as f:
                json.dump(cache, f, ensure_ascii=False, indent=2)
            print("🗑️ [缓存] 已移除失效 token")
        except Exception as exc:
            print(f"❌ [缓存] 移除失败: {exc}")


def resolve_expire_time(raw: Any) -> str:
    expire_time = None
    if raw and isinstance(raw, dict):
        inner = raw.get("data")
        if isinstance(inner, dict):
            expire_time = inner.get("expireTime") or inner.get("expire_time")
            expires_in = inner.get("expiresIn") or inner.get("expires_in")
            if not expire_time and isinstance(expires_in, (int, float)) and expires_in > 0:
                expire_time = datetime.fromtimestamp(time.time() + expires_in).isoformat()
    if not expire_time:
        expire_time = datetime.fromtimestamp(time.time() + 24 * 3600).isoformat()
    elif not isinstance(expire_time, str):
        expire_time = datetime.fromtimestamp(expire_time / 1000).isoformat()
    return expire_time


def is_token_error(message: Any) -> bool:
    return bool(re.search(r"access_token|token|登录|invalid session|session", str(message or ""), re.I))


def is_repeat_checkin(message: Any) -> bool:
    return bool(re.search(r"已达最大参与次数|已签到|重复签到|今日已参与|已经签到", str(message or "")))


def get_points(
    server: str,
    token_info: Dict[str, str],
    proxies: Dict[str, str] | None,
    label: str = "积分",
) -> Any:
    resp = api_get(server, build_url(POINTS_PATH, token_info.get("accessToken", "")), token_info, proxies)
    if resp.get("code") != 0:
        raise RuntimeError(resp.get("msg") or resp.get("message") or json_preview(resp, 300))
    data = safe_data(resp)
    points = data.get("current_points")
    if points is None:
        points = data.get("real_points")
    if points is None:
        points = "未知"
    print(f"💰 [积分] {label}: {points}")
    return points


def get_checkin_info(
    server: str,
    token_info: Dict[str, str],
    proxies: Dict[str, str] | None,
) -> Tuple[str, bool]:
    resp = api_get(server, build_url(CHECKIN_PAGE_PATH, token_info.get("accessToken", "")), token_info, proxies)
    if resp.get("code") != 0:
        raise RuntimeError(resp.get("msg") or resp.get("message") or json_preview(resp, 300))
    data = safe_data(resp)
    checkin_id = str(data.get("checkinId") or "")
    is_show = bool(data.get("isShow"))
    # 幂等预检：仅当服务端明确给出「今日已签」标记时才跳过提交
    signed_before = data.get("todayCheckin") is True or data.get("isCheckin") is True or data.get("hasCheckinToday") is True
    print(
        f"📋 [签到] 签到活动: checkinId={checkin_id or '未获取'} isShow={is_show}"
        + (" 今日已签" if signed_before else "")
    )
    return checkin_id, signed_before


def do_checkin(
    server: str,
    token_info: Dict[str, str],
    proxies: Dict[str, str] | None,
    checkin_id: str,
    signed_before: bool,
) -> str:
    if not checkin_id:
        print("⚠️ [签到] 未获取到 checkinId，跳过签到")
        return "未获取到 checkinId，跳过签到"
    if signed_before:
        print("✅ [签到] 今日已签到，跳过提交")
        return "今日已签到"

    resp = api_get(server, build_url(CHECKIN_PATH, token_info.get("accessToken", ""), {"checkinId": checkin_id}), token_info, proxies)
    if resp.get("code") == 0:
        data = safe_data(resp)
        awards = ", ".join(
            award
            for award in [
                str((item.get("infos") or {}).get("title") or "")
                for item in (data.get("list") or [])
                if isinstance(item, dict)
            ]
            if award
        )
        desc = str(data.get("desc") or "")
        text = f"{desc} {awards}".strip()
        print(f"✅ [签到] 签到成功: {text or '成功'}")
        return f"签到成功: {text or '成功'}"

    message = str(resp.get("msg") or resp.get("message") or json_preview(resp, 300))
    if is_repeat_checkin(message):
        print("✅ [签到] 今日已签到")
        return "今日已签到"
    print(f"❌ [签到] 签到失败: {message}")
    if is_token_error(message):
        remove_cached_token(server)
    return f"签到失败: {message}"


def login_with_cache(
    server: str,
    proxies: Dict[str, str] | None,
) -> Tuple[Dict[str, str] | None, Dict[str, Any] | None]:
    """优先使用缓存 token（积分接口验证），失效自动 code 刷新"""
    cache_token = get_cached_token(server)
    if cache_token:
        cached = load_token_cache().get(server) or {}
        token_info = {
            "accessToken": cache_token,
            "sessionId": str(cached.get("sessionId", "") or ""),
        }
        cookie = str(cached.get("cookie", "") or "")
        if cookie:
            COOKIE_BY_SERVER["_current"] = cookie
        print("🔍 [缓存] 验证 token")
        try:
            get_points(server, token_info, proxies, "缓存校验")
            print("✅ [缓存] token 有效")
            return token_info, None
        except Exception as exc:
            print(f"⚠️ [缓存] token 已失效，重新登录: {exc}")
        remove_cached_token(server)
        COOKIE_BY_SERVER["_current"] = ""

    code = get_code(server)
    if not code:
        return None, None

    token_info, raw_login = login_by_code(server, code, proxies)
    if not token_info:
        return None, raw_login

    nickname = ""
    mobile = ""
    if raw_login and isinstance(raw_login, dict):
        data = safe_data(raw_login)
        nickname = str(data.get("nick_name") or data.get("nickName") or "")
        mobile = str(data.get("mobile") or "")
    set_cached_token(server, token_info["accessToken"], resolve_expire_time(raw_login), {
        "sessionId": token_info["sessionId"],
        "cookie": COOKIE_BY_SERVER.get("_current", ""),
        "nickname": nickname,
        "mobile": mobile,
    })
    return token_info, raw_login


def run_account(index: int, total: int, server: str) -> Dict[str, Any]:
    result = {
        "server": server,
        "success": False,
        "proxyStatus": "未使用代理",
        "proxyIp": "-",
        "token": "-",
        "user": "-",
        "signMsg": "-",
        "points": "-",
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

    token_info, raw_login = login_with_cache(server, proxies)
    if not token_info:
        result["error"] = f"登录失败: {json_preview(raw_login)}"
        return result

    result["token"] = mask(token_info["accessToken"])

    try:
        try:
            checkin_id, signed_before = get_checkin_info(server, token_info, proxies)
        except Exception as exc:
            checkin_id, signed_before = "", False
            print(f"⚠️ [签到] 获取签到活动失败: {exc}")

        result["signMsg"] = do_checkin(server, token_info, proxies, checkin_id, signed_before)

        try:
            points = get_points(server, token_info, proxies, "当前")
            result["points"] = str(points)
        except Exception as exc:
            print(f"⚠️ [积分] 查询积分失败: {exc}")

        if raw_login and isinstance(raw_login, dict):
            data = safe_data(raw_login)
            nickname = data.get("nick_name") or data.get("nickName") or ""
            mobile = data.get("mobile") or ""
            result["user"] = f"{nickname} {mask_phone(mobile)}".strip() or "-"

        result["success"] = True
        return result

    except Exception as exc:
        result["error"] = traceback.format_exc().strip()
        print(f"❌ [账号] 执行失败: {exc}")
        return result


def build_notify(results: List[Dict[str, Any]]) -> str:
    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    content = f"""🧴 丸雅臻选小程序任务结果

━━━━━━━━━━━━━━━━━━━━
🏁 总结：{success_count} 成功 / {fail_count} 失败
🕒 时间：{now_text()}
━━━━━━━━━━━━━━━━━━━━
"""

    for idx, res in enumerate(results, 1):
        icon = "✅" if res["success"] else "❌"

        content += f"""
🧩 账号 {idx}
👤 用户：{res["user"]}
📝 签到：{res["signMsg"]}
💰 积分：{res["points"]}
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
                "user": "-",
                "signMsg": "-",
                "points": "-",
                "error": traceback.format_exc().strip(),
            })

        if index < len(SERVERS):
            print("⏳ [间隔] 等待 2s 后处理下一个账号")
            sleep(2)

    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🏁 丸雅臻选任务执行完成                      ║")
    print(f"║ ✅ 成功: {success_count:<39}║")
    print(f"║ ❌ 失败: {fail_count:<39}║")
    print(f"║ 🕒 结束时间: {now_text():<32}║")
    print("╚" + "═" * 50 + "╝")

    send_pushplus("🧴 丸雅臻选任务完成", build_notify(results))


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

#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 零食有鸣
# cron: 49 9 * * *
# new Env('零食有鸣');

# ========== 企业微信推送配置（可选） ==========
QYWX_TOKEN = __import__("os").getenv("QYWX_TOKEN", "")  # 企业微信机器人 Webhook key（机器人地址 ?key= 后面的值，留空不推送）

# ==========================================================
# 功能说明：code 换 token（含缓存与自动刷新）
# 机制：本地 code 服务获取微信 code → 换取 token → 缓存到本地 JSON；
#       下次运行先读取缓存 token，并调用用户信息接口验证是否仍有效；
#       有效则直接复用（无需再获取 code）；失效或过期则重新获取 code 自动刷新。
# ==========================================================


"""
零食有鸣小程序动态 code 版

功能：
  1. 本地 code 服务获取微信 code
  2. /scrm/member-identity/front/miniapp/silentLogin 使用 code 换 token（缓存复用，失效自动刷新）
  3. 每日浏览任务（任务列表 → 领取 → 浏览 → 领奖）
  4. 抽奖活动（浏览指定页面 / 分享任务换抽奖次数后抽奖）
  5. 查询会员积分与未使用优惠券
  6. PushPlus 推送
  7. 品赞代理，业务请求优先代理，失败直连兜底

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


APP_NAME = "零食有鸣小程序"
APPID = "wx295a967684523cdd"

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

BASE_URL = "https://api-pub.lsym.cn"

LOGIN_URL = f"{BASE_URL}/scrm/member-identity/front/miniapp/silentLogin"
TASK_LIST_URL = f"{BASE_URL}/scrm/marketing/front/task/batchGetTaskList"
REGISTER_JOIN_URL = f"{BASE_URL}/scrm/marketing/front/task/registerJoin"
VISIT_PAGE_URL = f"{BASE_URL}/scrm/marketing/front/task/visitPage"
RECEIVE_PRIZE_URL = f"{BASE_URL}/scrm/marketing/front/task/receivePrize"
REDIRECT_ALL_URL = f"{BASE_URL}/scrm/cms/front/page/redirect/all"
QUOTA_RULES_URL = f"{BASE_URL}/scrm/marketing/front/activity/lottery-wheel/get-user-exchange-quota-rule-list"
BROWSE_RECORD_URL = f"{BASE_URL}/scrm/marketing/front/activity/lottery-wheel/add-browse-record"
SHARE_TASK_URL = f"{BASE_URL}/scrm/marketing/front/activity/lottery-wheel/user-exchange-quota-operate"
LOTTERY_QUOTA_URL = f"{BASE_URL}/scrm/marketing/front/activity/lottery-wheel/get-user-lottery-quota"
PRIZE_DRAW_URL = f"{BASE_URL}/scrm/marketing/front/activity/lottery-wheel/prize-draw"
MEMBER_INFO_URL = f"{BASE_URL}/scrm/member/front/getCurrentMember"
COUPON_PAGE_URL = f"{BASE_URL}/scrm/marketing/front/memberCoupon/page"

TENANT_ID = "1001"
APP_VERSION = "3.1.0"
LOTTERY_VERSION_ID = "7"

COOKIE_FILE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "lsymcookie.json")

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/132.0.0.0 Safari/537.36 "
    "MicroMessenger/7.0.20.1781(0x6700143B) NetType/WIFI "
    "MiniProgramEnv/Windows WindowsWechat/WMPF WindowsWechat(0x63090a13) "
    "UnifiedPCWindowsWechat(0xf254101e) XWEB/16389"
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
    print("║ 🍬 零食有鸣动态 code 版                       ║")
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


def common_headers(token: str | None = None) -> Dict[str, str]:
    headers = {
        "User-Agent": USER_AGENT,
        "Content-Type": "application/json",
        "Accept": "*/*",
        "appid": APPID,
        "tenantid": TENANT_ID,
        "version": APP_VERSION,
        "devicelanguage": "zh-cn",
        "devicemodel": "android",
        "xweb_xhr": "1",
        "sec-fetch-site": "cross-site",
        "sec-fetch-mode": "cors",
        "sec-fetch-dest": "empty",
        "Referer": f"https://servicewechat.com/{APPID}/73/page-frame.html",
        "Accept-Language": "zh-CN,zh;q=0.9",
        "priority": "u=1, i",
    }
    if token:
        headers["authorization"] = token
    return headers


def extract_token(data: Any) -> str | None:
    if not isinstance(data, dict):
        return None

    inner = safe_data(data)
    candidates = [
        inner.get("accessToken"),
        inner.get("access_token"),
        inner.get("token"),
        data.get("accessToken"),
        data.get("access_token"),
        data.get("token"),
    ]

    for item in candidates:
        if item and item != "null":
            return str(item)

    return None


def extract_member_id(data: Any) -> str | None:
    if not isinstance(data, dict):
        return None

    inner = safe_data(data)
    for item in (inner.get("memberId"), data.get("memberId")):
        if item:
            return str(item)

    return None


def login_by_code(server: str, code: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    try:
        print("🔐 [登录] 使用 code 换 token")
        response = request_with_proxy(
            "POST",
            LOGIN_URL,
            headers=common_headers(),
            json={"loginType": 0, "code": code},
            proxies=proxies,
            server=server,
        )

        try:
            data = response.json()
        except Exception:
            data = {"raw": response.text[:800]}

        if data.get("code") != 200:
            print(f"❌ [登录] 接口返回异常: {json_preview(data)}")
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


def api_get(server: str, url: str, token: str, proxies: Dict[str, str] | None, extra_headers: Dict[str, str] | None = None) -> Dict[str, Any]:
    headers = common_headers(token)
    if extra_headers:
        headers.update(extra_headers)
    response = request_with_proxy(
        "GET",
        url,
        headers=headers,
        proxies=proxies,
        server=server,
    )
    try:
        return response.json()
    except Exception:
        return {
            "code": -1,
            "msg": f"JSON解析失败: {response.text[:300]}",
        }


def api_post(server: str, url: str, token: str, proxies: Dict[str, str] | None, payload: Dict[str, Any], extra_headers: Dict[str, str] | None = None) -> Dict[str, Any]:
    headers = common_headers(token)
    if extra_headers:
        headers.update(extra_headers)
    response = request_with_proxy(
        "POST",
        url,
        headers=headers,
        json=payload,
        proxies=proxies,
        server=server,
    )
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


def set_cached_token(server: str, token: str, expire_time: str, member_id: str = "") -> None:
    cache = load_token_cache()
    cache[server] = {
        "token": token,
        "memberId": member_id,
        "expireTime": expire_time,
        "updateTime": datetime.now().isoformat(),
    }
    save_token_cache(cache)


def login_with_cache(server: str, proxies: Dict[str, str] | None) -> Tuple[str | None, Dict[str, Any] | None]:
    """优先使用缓存 token（会员信息接口验证），失效自动 code 刷新"""
    cache_token = get_cached_token(server)
    if cache_token:
        cached_member_id = str((load_token_cache().get(server) or {}).get("memberId") or "")
        print("🔍 [缓存] 验证 token")
        try:
            member_resp = api_get(server, MEMBER_INFO_URL, cache_token, proxies)
            if member_resp.get("code") == 200:
                print("✅ [缓存] token 有效")
                return cache_token, {"memberId": cached_member_id}
        except Exception as exc:
            print(f"⚠️ [缓存] 验证异常: {exc}")
        print("⚠️ [缓存] token 已失效，重新登录")

    code = get_code(server)
    if not code:
        return None, None

    token, raw_login = login_by_code(server, code, proxies)
    if not token:
        return None, raw_login

    member_id = extract_member_id(raw_login) or ""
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
    set_cached_token(server, token, expire_time, member_id)
    return token, raw_login


def process_tasks(server: str, token: str, proxies: Dict[str, str] | None) -> List[str]:
    """浏览任务：任务列表 → 领取 → 浏览 → 领奖，返回处理结果描述"""
    task_resp = api_get(server, TASK_LIST_URL, token, proxies)
    if task_resp.get("code") != 200:
        print(f"⚠️ [任务] 获取任务列表失败: {task_resp.get('msg') or json_preview(task_resp, 300)}")
        return []

    tasks = task_resp.get("data") or []
    filtered = [
        task for task in tasks
        if isinstance(task, dict)
        and task.get("taskType") == 8
        and (safe_data(task).get("taskState")) in (1, 2)
    ]
    if not filtered:
        print("✅ [任务] 暂无可做的浏览任务")
        return []

    task_msgs: List[str] = []
    for task in filtered:
        activity_id = task.get("activityId")
        activity_name = task.get("activityName") or "未命名任务"
        task_state = safe_data(task).get("taskState")
        if not activity_id:
            continue

        wait_time = random.randint(2, 5)
        print(f"⏳ [任务] 处理【{activity_name}】前等待 {wait_time}s")
        sleep(wait_time)

        if task_state == 1:
            register_resp = api_get(
                server, f"{REGISTER_JOIN_URL}?activityId={quote(str(activity_id))}", token, proxies
            )
            if register_resp.get("code") != 200:
                msg = register_resp.get("msg") or "领取任务失败"
                print(f"❌ [任务] 领取【{activity_name}】失败: {msg}")
                task_msgs.append(f"{activity_name}: {msg}")
                continue
            print(f"✅ [任务] 【{activity_name}】领取成功")

        visit_resp = api_post(server, VISIT_PAGE_URL, token, proxies, {"activityId": activity_id, "taskType": 8})
        if visit_resp.get("code") != 200:
            msg = visit_resp.get("msg") or "浏览任务失败"
            print(f"❌ [任务] 浏览【{activity_name}】失败: {msg}")
            task_msgs.append(f"{activity_name}: {msg}")
            continue
        print(f"✅ [任务] 【{activity_name}】浏览成功")

        prize_resp = api_get(server, f"{RECEIVE_PRIZE_URL}?activityId={quote(str(activity_id))}", token, proxies)
        if prize_resp.get("code") == 200:
            print(f"✅ [任务] 【{activity_name}】奖励领取成功")
            task_msgs.append(f"{activity_name}: 完成")
        else:
            msg = prize_resp.get("msg") or "领取奖励失败"
            print(f"❌ [任务] 【{activity_name}】奖励领取失败: {msg}")
            task_msgs.append(f"{activity_name}: {msg}")

    return task_msgs


def get_lottery_activity_id(server: str, token: str, proxies: Dict[str, str] | None) -> str | None:
    redirect_resp = api_post(server, REDIRECT_ALL_URL, token, proxies, {})
    if redirect_resp.get("code") != 200:
        print(f"⚠️ [抽奖] 获取活动列表失败: {redirect_resp.get('msg') or json_preview(redirect_resp, 300)}")
        return None

    for activity in redirect_resp.get("data") or []:
        if not isinstance(activity, dict):
            continue
        title = activity.get("originalTitle") or ""
        if "抽" in title and "停用" not in title:
            try:
                redirect_data = json.loads(activity.get("redirectUrl") or "{}")
                activity_id = (redirect_data.get("params") or {}).get("id")
                if activity_id:
                    return activity_id
            except json.JSONDecodeError:
                continue

    print("⚠️ [抽奖] 未找到有效的抽奖活动")
    return None


# 抽奖接口需要 storeid 请求头，由 ensure_store_id 填充
draw_store_id = {"value": ""}


def process_lottery(server: str, token: str, proxies: Dict[str, str] | None, member_id: str) -> str:
    """抽奖流程：任务规则 → 浏览/分享任务 → 抽奖，返回结果描述"""
    activity_id = get_lottery_activity_id(server, token, proxies)
    if not activity_id:
        return "未找到抽奖活动"

    rules_resp = api_get(server, f"{QUOTA_RULES_URL}?activityId={quote(str(activity_id))}", token, proxies)
    if rules_resp.get("code") != 200:
        print(f"⚠️ [抽奖] 获取任务规则失败: {rules_resp.get('msg') or json_preview(rules_resp, 300)}")
        return "获取任务规则失败"
    quota_rules = safe_data(rules_resp)

    # 浏览指定页面任务
    browse_task = quota_rules.get("browseDesignatedPage") or {}
    if browse_task.get("valid") and browse_task.get("state") == 1:
        for threshold in browse_task.get("thresholds") or []:
            if not threshold.get("valid"):
                continue
            link_url = threshold.get("linkUrl") or ""
            second = threshold.get("second", 10)
            try:
                link_data = json.loads(link_url)
            except json.JSONDecodeError:
                continue
            title = link_data.get("title") or "页面"
            path = link_data.get("path") or ""
            print(f"🔍 [抽奖] 可做任务：浏览【{title}】{second}秒")
            browse_resp = api_post(
                server,
                BROWSE_RECORD_URL,
                token,
                proxies,
                {"activityId": activity_id, "memberId": member_id, "linkPath": path, "second": second},
            )
            if browse_resp.get("code") == 200:
                print(f"✅ [抽奖] 浏览【{title}】{second}秒任务完成")
            else:
                print(f"❌ [抽奖] 浏览【{title}】任务失败: {browse_resp.get('msg') or json_preview(browse_resp, 200)}")

    # 分享任务
    share_task = quota_rules.get("share") or {}
    if share_task.get("valid") and share_task.get("state") == 1:
        share_resp = api_post(
            server,
            SHARE_TASK_URL,
            token,
            proxies,
            {"activityId": activity_id, "type": 2, "versionId": LOTTERY_VERSION_ID},
        )
        if share_resp.get("code") == 200:
            print("✅ [抽奖] 分享任务完成")
        else:
            print(f"❌ [抽奖] 分享任务失败: {share_resp.get('msg') or json_preview(share_resp, 200)}")

    # 查询抽奖次数并抽奖
    sleep(2)
    quota_resp = api_get(server, f"{LOTTERY_QUOTA_URL}?activityId={quote(str(activity_id))}", token, proxies)
    if quota_resp.get("code") != 200:
        print(f"⚠️ [抽奖] 查询抽奖次数失败: {quota_resp.get('msg') or json_preview(quota_resp, 300)}")
        return "查询抽奖次数失败"
    quota = quota_resp.get("data") or 0
    print(f"🎰 [抽奖] 可用抽奖次数 {quota} 次")

    prize_list: List[str] = []
    for draw_index in range(1, int(quota or 0) + 1):
        wait_time = random.randint(2, 5)
        print(f"⏳ [抽奖] 第 {draw_index} 次抽奖前等待 {wait_time}s")
        sleep(wait_time)

        draw_resp = api_post(
            server,
            PRIZE_DRAW_URL,
            token,
            proxies,
            {"activityId": activity_id, "versionId": LOTTERY_VERSION_ID},
            extra_headers={"storeid": draw_store_id.get("value", "")},
        )
        if draw_resp.get("code") != 200:
            msg = draw_resp.get("msg") or "抽奖失败"
            prize_list.append(f"第{draw_index}次失败: {msg}")
            print(f"❌ [抽奖] {msg}")
            continue

        draw_data = safe_data(draw_resp)
        if draw_data.get("state", 1) == 0:
            prize = draw_data.get("prize") or {}
            prize_name = prize.get("prizeName") or "未知奖品"
            coupons = ((prize.get("prizeObject") or {}).get("coupons") or [])
            if coupons:
                count = coupons[0].get("count", 1)
                prize_list.append(f"{prize_name}x{count}")
                print(f"✅ [抽奖] 第 {draw_index} 次抽中 {prize_name}x{count}")
            else:
                prize_list.append(prize_name)
                print(f"✅ [抽奖] 第 {draw_index} 次抽中 {prize_name}")
        else:
            prize_list.append("未中奖")
            print(f"⚠️ [抽奖] 第 {draw_index} 次未中奖")

        if draw_index < int(quota or 0):
            sleep(1)

    return "、".join(prize_list) if prize_list else "无抽奖次数"


def ensure_store_id(server: str, token: str, proxies: Dict[str, str] | None) -> bool:
    if draw_store_id["value"]:
        return True

    member_info = safe_data(api_get(server, MEMBER_INFO_URL, token, proxies))
    register_store_id = member_info.get("registerStoreId")
    if not register_store_id:
        print("⚠️ [抽奖] 会员信息中未找到注册门店ID，无法抽奖")
        return False

    draw_store_id["value"] = str(register_store_id)
    print(f"🏪 [抽奖] 获取到注册门店：{member_info.get('registerStoreName', '')}({register_store_id})")
    return True


def run_account(index: int, total: int, server: str) -> Dict[str, Any]:
    result = {
        "server": server,
        "success": False,
        "proxyStatus": "未使用代理",
        "proxyIp": "-",
        "token": "-",
        "taskMsg": "-",
        "lotteryMsg": "-",
        "pointsMsg": "-",
        "couponMsg": "-",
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
        member_id = str((raw_login or {}).get("memberId") or "")

        task_msgs = process_tasks(server, token, proxies)
        result["taskMsg"] = "；".join(task_msgs) if task_msgs else "无任务或已完成"

        if ensure_store_id(server, token, proxies):
            result["lotteryMsg"] = process_lottery(server, token, proxies, member_id)
        else:
            result["lotteryMsg"] = "门店ID获取失败，跳过抽奖"

        member_resp = api_get(server, MEMBER_INFO_URL, token, proxies)
        if member_resp.get("code") == 200:
            member_info = safe_data(member_resp)
            mobile = str(member_info.get("mobile") or "")
            balance = member_info.get("balance", "0")
            if len(mobile) >= 7:
                mobile = mobile[:3] + "****" + mobile[7:]
            result["pointsMsg"] = f"{mobile} 当前 {balance} 积分"
            print(f"🧧 [积分] {result['pointsMsg']}")
        else:
            print(f"⚠️ [积分] 获取会员信息失败: {member_resp.get('msg') or json_preview(member_resp, 300)}")

        coupon_resp = api_get(
            server,
            f"{COUPON_PAGE_URL}?currPage=1&pageSize=20&couponState=2",
            token,
            proxies,
        )
        if coupon_resp.get("code") == 200:
            records = safe_data(coupon_resp).get("records") or []
            if records:
                coupon_names = [
                    f"{c.get('couponName', '')}({c.get('effectiveTimeEnd', '')}过期)"
                    for c in records
                    if isinstance(c, dict)
                ]
                result["couponMsg"] = "、".join(coupon_names)
                print(f"🎟️ [优惠券] {result['couponMsg']}")
            else:
                result["couponMsg"] = "暂无未使用优惠券"
                print("🎟️ [优惠券] 暂无未使用优惠券")
        else:
            print(f"⚠️ [优惠券] 获取优惠券失败: {coupon_resp.get('msg') or json_preview(coupon_resp, 300)}")

        result["success"] = True
        return result

    except Exception as exc:
        result["error"] = traceback.format_exc().strip()
        print(f"❌ [账号] 执行失败: {exc}")
        return result


def build_notify(results: List[Dict[str, Any]]) -> str:
    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    content = f"""🍬 零食有鸣任务结果

━━━━━━━━━━━━━━━━━━━━
🏁 总结：{success_count} 成功 / {fail_count} 失败
🕒 时间：{now_text()}
━━━━━━━━━━━━━━━━━━━━
"""

    for idx, res in enumerate(results, 1):
        icon = "✅" if res["success"] else "❌"

        content += f"""
🧩 账号 {idx}
📝 任务：{res["taskMsg"]}
🎰 抽奖：{res["lotteryMsg"]}
🧧 积分：{res["pointsMsg"]}
🎟️ 优惠券：{res["couponMsg"]}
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
                "taskMsg": "-",
                "lotteryMsg": "-",
                "pointsMsg": "-",
                "couponMsg": "-",
                "error": traceback.format_exc().strip(),
            })

        if index < len(SERVERS):
            print("⏳ [间隔] 等待 2s 后处理下一个账号")
            sleep(2)

    success_count = sum(1 for item in results if item["success"])
    fail_count = len(results) - success_count

    print()
    print("╔" + "═" * 50 + "╗")
    print("║ 🏁 零食有鸣任务执行完成                        ║")
    print(f"║ ✅ 成功: {success_count:<39}║")
    print(f"║ ❌ 失败: {fail_count:<39}║")
    print(f"║ 🕒 结束时间: {now_text():<32}║")
    print("╚" + "═" * 50 + "╝")

    send_pushplus("🍬 零食有鸣任务完成", build_notify(results))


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

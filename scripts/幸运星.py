#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 饿了么幸运星
# cron: 30 8 * * *
"""
饿了么「幸运星」会员权益中心自动化 · 青龙面板 / 多账号 / Python3
================================================================
【通用版 v1.6.2 · 2026-12-24】
  · 账号（二选一）：
      A. Cookie 模式：环境变量 ELM_COOKIE（多号换行分隔，写法「备注#cookie」），
         或同目录 elm_cookie.txt（每行一个号）；都兼容 cookie#备注 与裸 cookie
      B. YYB 自动取码模式：环境变量 YYB_SERVER（每行一个「地址@账号ID或OpenID」，
         可另设 YYB_API_KEY），每号现取 wx code → ipassport login.do 换饿了么 Cookie
  · 结果：运行完打印「饿了么幸运星完成 x/y」与逐号汇总（余额 / 今日收益 / 签到 / 任务 / 星饱饱 等）
  · 单号调试（YYB 模式）：环境变量 ELM_ONLY_REFS=1,3（只跑指定 ref，逗号分隔）

逆向目标：https://tb.ele.me/app/TBTakeout/engage-hub/home
项目形态：TBTakeout/engage-hub（阿里 ICE + mtop 协议），签到奖励币种 prizeType = STAR（幸运星）

流程
----
  首页聚合（顺带取幸运星余额并播报）→ 签到 → 夺宝/抽奖 → 下单免单抽奖 → 答题
  → 查询任务 → 浏览/点击埋点 → 重新查询 → 领取任务奖励
  → 刷新余额 + 收益明细 → 兑换商城 → 打印汇总（每个号都带「现有多少星」）

实机验证要点（2026-09-24 实测，勿删）
------------------------------------
  1. 小程序 wx.login code 换来的 Cookie 可以直接驱动本脚本；只是不含 _m_h5_tk，
     脚本会自动向 mtop 申领（首个请求由 Set-Cookie 下发）。
  2. ★★ 405::行为受限 的**唯一开关是 UA**：必须是移动端微信小程序 UA
     （Android 形如 `Linux; Android 13; <机型> ... XWEB/1160 MMWEBSDK/20230805
     MicroMessenger/8.0.58 ... MiniProgramEnv/android`；
      iOS 形如 `iPhone ... MicroMessenger/8.0.58 miniProgram/<appid>`）。
     三轮对照实测：
        · 小程序 UA + Referer=tb.ele.me        → SUCCESS
        · 桌面 Chrome UA + 正确 servicewechat Referer → 405::行为受限
        · 小程序 UA + servicewechat Referer    → SUCCESS
     结论：Referer 只是辅助一致性，**UA 不对就一定被拦**。
  3. ★ 签到接口用 recordsignin（策略 RECEIVE_AND_SIGNIN 时），
     且必须带今日奖励参数 actCode / sceneCode / prizeMark / signInDay + copyId，
     缺任一项会 FAIL_BIZ_REWARD_MODE_NOT_SIGNIN_AND_RECEIVE（实测入参补全即 SUCCESS）。
  4. 任务列表在首页聚合返回的 missionCollectionId 下（本账号为 3112）；
     THIRD 任务（inter_change / commercial_click）用 trigger 推进，
     浏览任务（PAGEVIEW）用 pageview 上报；两者都依赖第 2 条的环境头。
  5. 类型 ORDER / P2P 的任务无法自动完成（需真实下单 / 拉好友），自动跳过。
  6. ★ 幸运星余额在**首页聚合**里：data.data.property.data.STAR.amount
     （兑换商城 exchangeV2.data.propertyInfo.remainAmount 是同一个值，作兜底）。
     querypropertydetail 只返回明细 list（没有余额字段，只有 totalRecords），
     所以余额一律从 homepage 取：开跑前报一次、收尾再刷一次，日志形如
     「💰 幸运星 5600 → 5680（本轮 +80）」。
  7. ★★ mtop 是**分网关**的（2026-12-12 实测，v1.5.1 的两处致命修复）：
     a) 领 _m_h5_tk 只能用「免登录但需签名」的业务接口。原实现用 querytask，
        空 token 直接 FAIL_SYS_USER_VALIDATE + Set-Cookie: x5secdata（人机校验），
        永远不下发 token —— 日志表现就是「3 次请求都正常返回、无异常、却没有 token」。
        改用 homepage：回 FAIL_SYS_TOKEN_EMPTY 并下发 _m_h5_tk / _m_h5_tk_enc。
        （mtop.common.getTimestamp 是免签白名单，返回 SUCCESS 且不下发任何 Cookie，别拿它申领。）
     b) 任务族 mtop.ele.biz.growth.task.*（querytask/pageview/trigger/receiveprize）
        打到 waimai-guide.ele.me → 恒定 FAIL_SYS_USER_VALIDATE，换入参、加 asac、
        换 jsv/子版本全部无效；**同一个 token、同一张 Cookie** 打到通用网关
        acs.m.taobao.com → SUCCESS，querytask 直接返回完整 mlist（实测 25 条）。
        反过来 homepage / signin / lottery / mall 在 acs 上是 FAIL_SYS_API_NOT_FOUNDED，
        必须留在 waimai-guide.ele.me。所以按 API 前缀分流，别把任务族塞回主网关。
  8. ★ 写接口的两条硬边界（2026-12-12 实测，v1.5.1 一起修了）：
     a) pageview 只能对**未完成**任务发。对 status=FINISH（或 count 已达 finalStageCount）
        的任务重复上报，服务端直接回 405::行为受限，连续两次就被当成刷量。
        所以发之前先过 _need_more()。另外 viewTime：前端是把 actionValue.pageStageTime
        原样塞进去，而线上任务基本没有这个字段 → JSON 里根本没有 viewTime；
        原实现无条件 random(8,16) 等于凭空多一个服务端没见过的参数。
     b) mtop.ele.biz.growth.task.event.trigger 是**死路**：engage-hub 1.5.14 前端包里
        根本没有对它的调用（只有 querytask / pageview / receiveprize / receivetask），
        服务端回 417::三方打点mtop入口过滤bizScene，防止作弊。
        inter_change / commercial_click 这类 THIRD 任务只能真的跳到手淘/飞猪/滴滴等
        三方 App 才会计数，脚本无法代劳。识别到 417 就整轮停手，别逐个任务去撞。

环境变量（账号）
----------------
  ELM_COOKIE        饿了么 Cookie（含不含 _m_h5_tk 都行，不含会自动申领），多账号换行分隔
  ELM_COOKIE2/3     第二、第三个账号（可选）
  YYB_SERVER        未配置 ELM_COOKIE 时使用：每行一个「地址@账号ID或OpenID」，走 YYB 取码
  YYB_API_KEY       YYB 开启协议鉴权（YYB_PROTOCOL_TOKEN）时填写，Bearer 方式带上
  ELM_ONLY_REFS     仅 YYB 模式：只跑指定 ref（逗号分隔）
  LUCKYSTAR         兼容入口，等价于 ELM_COOKIE
  XX_ACCOUNTS / LS_ACCOUNTS / LUCKYSTAR_ACCOUNTS  同义兼容
  每行写法（两种都认）：
      备注#cookie        ← 推荐（与原 JS 插件一致，形如 小号A#cookie2=xxx; _m_h5_tk=yyy; ...）
      cookie             ← 裸 Cookie，脚本自动从 userId / munb 里取备注

环境变量（参数）
----------------
  ELM_LAT / ELM_LNG            经纬度，默认上海 31.2304 / 121.4737
  ELM_APPKEY                   mtop appKey，默认 12574478（web 端）
  ELM_GATEWAY                  mtop 网关，默认 https://waimai-guide.ele.me/h5/
  ELM_GATEWAY_TASK             任务族网关，默认 https://acs.m.taobao.com/h5/
                               （mtop 是分片的：querytask/pageview/trigger/receiveprize
                                只认通用网关，发到 ele 网关必被人机校验；见要点 7）
  ELM_APP_VERSION              aladdin prodVersion，默认 12.8.8
  ELM_TASK_TIMES               每个 THIRD 任务的最大补跑次数，默认 3
  ELM_TASK_ENVS                任务端：默认 eleme/taobao/alipay 三端合并；设 eleme 只跑单端
  ELM_CULTIVATION=0            关闭星饱饱养成
  ELM_OFFSET_MAX               随机错峰启动上限秒数，默认 900；设 0 关闭
  ELM_FORCE=1                  忽略每日一次锁，强制重跑
  ELM_ONCE_PER_DAY=0           关闭每日一次锁
  ELM_SKIP_SIGNIN=1            跳过签到
  ELM_SKIP_TASKS=1             只签到，不跑任务
  ELM_SKIP_DRAW=1              跳过夺宝/抽奖
  ELM_EXCHANGE=1               允许自动兑换商城（**会消耗幸运星、兑换后不可撤销不返还**，
                               默认关闭只报告）。只会兑 exchangeStatus=AVAILABLE 且余额够的商品
  ELM_EXCHANGE_MAX             每次最多兑几件，默认 1（按商城返回顺序取，先兑列表前面的）
  ELM_EXCHANGE_PICK            兑哪些：cheapest=最省星星的优先；或关键词如 抽纸|挂件
                               （留空=按商城列表原顺序）
  ELM_SKIP_ORDERFREE=1         跳过下单免单抽奖
  ELM_QUIZ_ACTID               趣味话题答题的 actId（在答题页 URL 上，不传则不跑）
  ELM_DRAW_TIMES               每个夺宝组件最多抽几次，默认 1
  ELM_DEBUG=1                  打印每个任务原始数据
  ELM_PROXY                    代理，逗号/换行分隔。三种格式：
                                ① IP|端口|用户|密码|到期日  如 1.2.3.4|1234|user|pass|2026-12-31
                                  （到期自动停用并警告，过期条目不会用）
                                ② http://user:pass@ip:port
                                ③ ip:port
                                多条时按账号稳定分配（同账号永远同出口 IP）
  ELM_DEVICE_OS                指纹机型：android（默认）| ios
  ELM_RESET_DEVICE=1           重置本账号设备指纹
  ELM_DEVICE_API               可选：远程指纹服务地址，如 http://127.0.0.1:18911
                             填了就走服务领指纹（同账号稳定、跨账号/跨项目绝不重复）；
                             留空则本地生成
  ELM_DEVICE_API_KEY           指纹服务的 X-API-Key（服务端设了 FP_KEY 时必填）
  ELM_DEVICE_SCENE             场景名，默认 eleme（一个服务可给多项目分池统计）
  LUCKYSTAR_DRYRUN=1           只打印将要发送的请求与签名，不实际发出（排查用）

结果输出
--------
  不内置推送：收尾打印「饿了么幸运星完成 x/y」+ 逐号汇总日志，可由平台采集或自行转发

风控须知（ELM_HUMAN / ELM_STEALTH / ELM_ONCE_PER_DAY 控制）
--------------------------------------------------------
  已内置的规避手段：
    · ★ 决定项 —— UA 必须是移动端微信小程序 UA（见文件顶部第 2 条实测对照），
      Referer=servicewechat.com/<appid>/…/page-frame.html 作辅助一致性
    · 设备/链路头：x-utdid / x-ele-ua / x-uid / x-eleme-requestid（链路 id 每请求都换）
    · 设备指纹：与自建指纹服务同池同规则（机型/版本/渠道随机 + androidId 逐字符 +2
      混淆 + 每账号独占不复用）；可本地生成，也可由 fingerd 统一发放
      （ELM_DEVICE_API），ELM_RESET_DEVICE=1 换设备
    · 拟人节奏：对数正态停顿、任务顺序打乱、viewTime 随机、经纬度 1km 抖动
    · 熔断：连续 2 次 405::行为受限 立即停手，不反复撞
    · 每日一次锁：同一天不重复执行（ELM_FORCE=1 强制）
    · 随机错峰启动 0~15 分钟（ELM_OFFSET_MAX=0 关闭）
    · 账号串行执行 + 8~25s 间隔
  刻意不做的事：
    · 不碰提现 / 邀请助力 / 下单类任务 —— 这几个接口风控最严、性价比最低
    · 不并发、不批量换 IP（IP 与账号属地不一致反而更像机器）
    · 不用来路不明的代理池；要用就选与账号同城、住宅 IP
    · 单账号每天跑 1 次就够，别为多薅反复触发

定时任务
--------
  cron: 30 8 * * *
  task 幸运星.py

用法
----
  python 幸运星.py                 # 正常运行（多账号串行）
  python 幸运星.py --dryrun        # 打印首个账号的请求构造结果，不发请求
  python 幸运星.py --selftest      # 只跑首页聚合，打印原始响应，验证 Cookie 与签名
  python 幸运星.py --dump-account  # 打印解析到的账号（脱敏）
  python 幸运星.py --prime         # 只验一张 Cookie 能否从 mtop 领到 _m_h5_tk（排查首选）
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import math
import os
import random
import re
import string
import sys
import time
import uuid
from datetime import datetime
from pathlib import Path
from urllib.parse import quote, urlencode

import requests
import urllib3

urllib3.disable_warnings(urllib3.exceptions.InsecureRequestWarning)

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

try:
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")
except Exception:
    pass

SCRIPT_VERSION = "1.6.2"
#: 1.6.2（2026-12-23）今日收益(资产)改为翻页统计全天 GRANT（原来只取第一页 20 条，严重少算，
#:   例：某号首页 20 条仅 +1370、实际全天 +3138）；汇总新增「星饱饱」一行。
#: 1.6.1（2026-12-23）分段浏览任务补齐：
#:   · PAGEVIEW 任务 finalStageCount>1（如 48532001「浏览页面得奖励」3 段、共 240 星）
#:     以前只上报 1 次（少拿 2 段）；现在按 (finalStageCount - stage.count) 逐次补，
#:     受 dayLimitCount / ELM_TASK_TIMES 限制。
#: 1.5.2（2026-12-12）405/417 判定修正（实测对照得出）：
#:   · 405::行为受限 是**账号级**的：同 IP、同任务、同参数，健康号 SUCCESS、被限号 405
#:     → 熔断后仍尝试领奖一次（已完成的奖励别白扔），撞到 405 立刻停
#:   · 417 是**按任务**过滤 bizScene 的，不是整个入口死掉：你日志里前 4 个 THIRD
#:     是成功的、第 5 个才 417 → 改成单任务跳过，连续 6 个才判定这批任务只能真人点
#: 1.5.1（2026-12-12）修 _m_h5_tk 申领失败：
#:   · 申领接口从 querytask 换成 homepage —— querytask 空 token 直接 FAIL_SYS_USER_VALIDATE
#:     （x5secdata 人机校验），永远不下发 token，这就是「3 次都正常返回却拿不到 token」的原因
#:   · ★ 任务族（mtop.ele.biz.growth.task.*）改走通用网关 acs.m.taobao.com：
#:     同一个 token 在 ele 网关被人机校验，在 acs 上直接 SUCCESS 并返回完整 mlist
#:   · 各网关的 _m_h5_tk 分开保存，切网关时 token 不再互相覆盖
#:   · Set-Cookie 除了响应头，也读 requests 自己的 cookie jar（_m_h5_tk_enc 常只落在那里）
#:   · 申领失败时打印真实 ret，不再吞掉原因；新增 --prime 单独验 Cookie
#:   · 命中 USER_VALIDATE 立即停手（仅在发错网关时回落主网关一次）
#:   · 兑换商城三处修正：exchangeStatus 真实值是 AVAILABLE（原代码写的是臆造的
#:     EXCHANGE_ABLE/CAN_EXCHANGE/ONLINE，导致开着 ELM_EXCHANGE=1 也永远兑不到）；
#:     兑换接口补必传 source（缺了报 FAIL_BIZ_ILLEGAL_ARGUMENT::业务来源不能为空）；
#:     新增 ELM_EXCHANGE_PICK（cheapest / 关键词）和余额校验，兑换前先报「会花多少星」
START_TS = time.time()


# =========================================================================== #
#  常量（逆向自 engage-hub v1.3.5）
# =========================================================================== #

API = {
    "homepage":     "mtop.alsc.interact.et.interact.center.homepage",
    "querytask":    "mtop.ele.biz.growth.task.core.querytask",
    "receivetask":  "mtop.ele.biz.growth.task.core.receivetask",
    "receiveprize": "mtop.ele.biz.growth.task.core.receiveprize",
    "pageview":     "mtop.ele.biz.growth.task.event.pageview",
    "trigger":      "mtop.ele.biz.growth.task.event.trigger",
    # 签到并领奖 / 独立签到
    "signin":       "mtop.alsc.interact.playapp.signin.component.signinandreceive",
    "recordsignin": "mtop.alsc.interact.playapp.signin.component.recordsignin",
    # 夺宝/抽奖（1.4.2 前端包逆向）
    "lottery_draw": "mtop.alsc.interact.playapp.reward.lottery.draw",
    # 幸运星资产/明细、兑换商城
    "property_detail": "mtop.koubei.interaction.center.common.querypropertydetail",
    "mall_list":      "mtop.alsc.interact.playapp.reward.right.mallrecall",
    "mall_exchange":  "mtop.alsc.interact.playapp.reward.right.exchange",
    # 下单免单抽奖
    "orderfree_draw": "mtop.alsc.interact.et.orderfree.draw",
    # 趣味话题答题
    "quiz_query":  "mtop.alsc.interact.playapp.quiz.query",
    "quiz_submit": "mtop.alsc.interact.playapp.quiz.submit",
    "quiz_award":  "mtop.alsc.interact.playapp.quiz.award",
    # 星饱饱养成（2026-12-23 从 engage-hub 2.0.0 包逆向 + 实测）
    "cultivation_feed":  "mtop.alsc.interact.et.cultivation.prop.use",   # 喂食（asac 必带）
    "cultivation_claim": "mtop.alsc.interact.et.cultivation.star.claim", # 领已攒星星
    "cultivation_burst": "mtop.alsc.interact.et.cultivate.burst",        # 开启能量加成
}

#: 风控 asac token（逆向自 engage-hub 1.4.2 前端包常量表）
ASAC = {
    "SIGNIN":          "alsc3Lhy681SA5TT4iHgL3",
    "PRIZE":           "alscadOjfleDPawx9zVoT0",
    "PAGEVIEW":        "alscFS8BNTO6jivYS7XOAM",
    "TRIGGER":         "2A21607NIIT1ND5C4YXJ6C",
    "LOTTERY_DRAW":    "alscdZLQXT9DEAlXvQQOLO",   # 夺宝/抽奖
    "MIANDAN_DRAW":    "alsc6AD8Rni21gsqJ5rceg",   # 免单抽奖
    "ORDER_FREE_DRAW": "alscrX2P4rmvl0NhmQgr9x",   # 下单免单
    "MALL_EXCHANGE":   "alsc5KvbdX5mHl3sdv4guV",   # 幸运星兑换商城
    "SNS_TRIGGER":     "alsc8tok9QFxdUiCPfmpbK",   # 分享触发
    "QUIZ_AWARD":      "alsc0Ue9L6Q0YtTZjC3Ovx",   # 答题领奖
    "CULTIVATION_FEED": "alscx3oToFxzjRXz3DjV05",  # 星饱饱喂食（prop.use 必带，缺了被拒）
}

BIZ_SCENE = "interact_center"
ACCOUNT_PLAN = "HAVANA_COMMON"
PAGE_VERSION = "2.0.0"          # 2026-12-23 前端包已升 2.0.0；1.4.2 拿不到 cultivateBase
CULTIVATE_BIZ = "star_cultivate_game"   # 星饱饱三个接口的 bizScene（不是 interact_center）

#: 多端任务池：同一账号在不同「端」看到的 querytask 列表不同（ttid/product 决定投放）
#: 2026-12-23 实测（C 号，任务集合 3112）：eleme 24 条 / taobao 36 条 / alipay 26 条，
#: 按 missionDefId 去重后并集 44 条（奖励合计约 4080 星，含 ORDER/P2P 不可做项）。
#: ELM_TASK_ENVS=eleme 可只跑单端；默认三端全跑。
TASK_ENVS = [
    ("eleme", None),
    ("taobao", {"platform": "android", "product": "taobao",
                "prodVersion": "10.30.0", "ttid": "android@taobao_android_10.30.0"}),
    ("alipay", {"platform": "android", "product": "alipay",
                "prodVersion": "10.5.0", "ttid": "android@alipay_android_10.5.0"}),
]

CPN_CODES = [
    "PLAY_NOTICE_CPN",
    "INTERACT_RESOURCE_CPN",
    "MORE_MENU_CPN",
    "STAR_MSG_CONTENT_CPN",
    "PLAY_RESOURCE_CPN",
    "INTERACT_CENTER_SKIN_COMPONENT",
    "INTERACT_CENTER_BUBBLE",
    "INTERACT_CENTER_LOTTERY",
    # 2.0.0 前端会带的另外 3 个组件（缺了不影响旧功能，带上能多拿弹窗/配置）
    "INTERACT_CENTER_DRAW_BUBBLE",
    "INTERACT_CENTER_CDP_CONFIG",
    "INTERACT_CENTER_MODAL_TASK",
]

UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36")

DEBUG = os.environ.get("ELM_DEBUG", "") == "1"
DRYRUN = os.environ.get("LUCKYSTAR_DRYRUN", "") == "1"
#: 拟人化行为层（默认开；ELM_HUMAN=0 关闭）
HUMAN = os.environ.get("ELM_HUMAN", "1") != "0"
#: 伪装层（默认开；ELM_STEALTH=0 关闭）
STEALTH = os.environ.get("ELM_STEALTH", "1") != "0"
#: 每日只跑一次（默认开，防止青龙重复触发/手动重跑被判定异常；ELM_FORCE=1 强制）
ONCE_PER_DAY = os.environ.get("ELM_ONCE_PER_DAY", "1") != "0"
STATE_FILE = Path(__file__).resolve().parent / "lucky_state.json"
#: 账号级风控标记（命中即中止本轮，不再发写请求）
RISK_RE = re.compile(r"FAIL_BIZ_USER_RISK|用户存在风险|USER_RISK", re.I)

# ---- 设备指纹：机型 / 版本 / 渠道池 + 每账号独占不复用 ----
DEVICE_MODELS = ["22081212C", "PHB110", "V2134A", "SM-S9080",
                 "PJZ110", "LIO-AN00", "M2011K2C", "PGT-AN10"]
DEVICE_VERSIONS = ["13", "12", "14", "11"]
DEVICE_CHANNELS = ["channel35", "channel50", "channel60"]
DEVICE_FILE = Path(__file__).resolve().parent / "lucky_devices.json"


def random_hex(nbytes: int) -> str:
    return "".join(random.choice("0123456789abcdef") for _ in range(nbytes))


def obfuscate_id(raw: str) -> str:
    """设备 ID 混淆：逐字符 +2（不可逆）。"""
    return "".join(chr((ord(c) + 2) & 0xFFFF) for c in raw)


def make_device() -> dict:
    """生成一个设备指纹：机型/版本/渠道从池里随机，ID 全随机。"""
    rid = random_hex(16)
    model = random.choice(DEVICE_MODELS)
    ver = random.choice(DEVICE_VERSIONS)
    ch = random.choice(DEVICE_CHANNELS)
    wxv = cfg("ELM_WECHAT_VERSION", "8.0.58")
    return {
        "androidIdRaw": rid,
        "androidIdObfuscated": obfuscate_id(rid),
        "clientType": f"#11.3.0#{ch}#{model}#",
        "androidVersion": ver,
        "model": model,
        "channel": ch,
        "wechatVersion": wxv,
        "os": cfg("ELM_DEVICE_OS", "android"),
        "ua": (f"Mozilla/5.0 (Linux; Android {ver}; {model} Build/TKQ1.220829.002; wv) "
               "AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/107.0.0.0 "
               f"Mobile Safari/537.36 XWEB/1160 MMWEBSDK/20230805 MicroMessenger/{wxv} "
               "WeChat/arm64 Weixin NetType/WIFI Language/zh_CN ABI/arm64 MiniProgramEnv/android"),
    }


def device_key(d: dict) -> str:
    return f"{d.get('clientType', '')}#{d.get('androidIdObfuscated', '')}"


def remote_device(api: str, key: str, reset: bool = False) -> dict | None:
    """
    向远程指纹服务申请设备：同一个 key 会拿回同一台（服务端保证）。
    服务不可用或返回异常时返回 None，调用方自动退回本地生成。
    """
    if not api:
        return None
    url = api if api.rstrip("/").endswith("gen_device") else api.rstrip("/") + "/api/gen_device"
    headers = {}
    ak = cfg("ELM_DEVICE_API_KEY")
    if ak:
        headers["X-API-Key"] = ak
    try:
        r = requests.post(url, timeout=6, headers=headers, json={
            "key": key, "scene": cfg("ELM_DEVICE_SCENE", "eleme"),
            "os": cfg("ELM_DEVICE_OS", "android"), "reset": bool(reset)})
        j = r.json() or {}
        d = j.get("data") or j
        if isinstance(d, dict) and (d.get("androidIdObfuscated") or d.get("clientType")):
            log(f"[指纹] 领取自 {api} → {d.get('model')} / Android {d.get('androidVersion')}"
                f" / {d.get('channel')}")
            return d
        log(f"[指纹] 服务返回异常（{str(j)[:80]}），改用本地生成")
    except Exception as exc:                                # noqa: BLE001
        log(f"[指纹] 服务不可用（{str(exc)[:60]}），改用本地生成")
    return None


def alloc_device(account_key: str, reset: bool = False) -> dict:
    """
    给账号分配**独占且不复用**的设备指纹，并持久化：
      · 同一账号下次运行拿到同一指纹（设备稳定，不会天天换机）
      · 不同账号绝不共用（避开"一机多号"关联）
      · ELM_RESET_DEVICE=1 重置本账号设备指纹
    """
    store: dict = {}
    try:
        if DEVICE_FILE.is_file():
            store = json.loads(DEVICE_FILE.read_text(encoding="utf-8")) or {}
    except Exception:                                       # noqa: BLE001
        store = {}
    accs = store.setdefault("accounts", {})
    used = set(store.get("used") or [])
    dev = None if reset else accs.get(account_key)
    if dev is None:
        api = cfg("ELM_DEVICE_API")
        dev = remote_device(api, account_key, reset) if api else None
        if not dev:
            for _ in range(100):                            # 最多试 100 次找未用过的
                cand = make_device()
                if device_key(cand) not in used:
                    dev = cand
                    break
            else:
                dev = make_device()
        used.add(device_key(dev))
        accs[account_key] = dev
        store["used"] = sorted(used)[-2000:]
        if not dev.get("utdid"):
            dev["utdid"] = ("WX" + hashlib.sha1(
                (dev["androidIdRaw"] + dev["channel"]).encode()).hexdigest()[:30]).upper()
        try:
            DEVICE_FILE.write_text(json.dumps(store, ensure_ascii=False, indent=2),
                                   encoding="utf-8")
        except Exception:                                   # noqa: BLE001
            pass
    return dev


def log(msg: str = "") -> None:
    print(f"{datetime.now():%H:%M:%S} {msg}", flush=True)


def nap(lo: float, hi: float) -> None:
    time.sleep(random.uniform(lo, hi))


def nap_human(mean: float = 2.0, sigma: float = 0.6, cap: float = 4.0) -> None:
    """对数正态停顿：多数短、偶发长，比均匀分布更像真人手速。"""
    if HUMAN:
        time.sleep(min(random.lognormvariate(math.log(max(mean, 0.2)), sigma), mean * cap))


def jitter(lat: float, lng: float, km: float = 1.2) -> tuple[float, float]:
    """在常用坐标附近做小范围抖动，避免每次请求经纬度完全一致。"""
    if not HUMAN or km <= 0:
        return lat, lng
    r = km / 111.0
    return round(lat + random.uniform(-r, r), 6), round(lng + random.uniform(-r, r) / max(0.2, math.cos(math.radians(lat))), 6)


def cfg(key: str, default: str = "") -> str:
    v = os.environ.get(key)
    return v.strip() if v and v.strip() else default


def md5(s: str) -> str:
    return hashlib.md5(s.encode("utf-8")).hexdigest()


# =========================================================================== #
#  YYB 自动取码 → 饿了么 Cookie（可选模式，逻辑来自 ipassport login.do 实测链路）
# =========================================================================== #

ELE_APPID = "wxece3a9a4c82f58c9"          # 饿了么 / 淘宝闪购小程序
ELE_UA = ("Mozilla/5.0 (iPhone; CPU iPhone OS 16_3_1 like Mac OS X) "
          "AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 "
          "MicroMessenger/8.0.70(0x1800463a) NetType/WIFI Language/zh_CN MiniProgramEnv/iOS")
ELE_REFERER = f"https://servicewechat.com/{ELE_APPID}/833/page-frame.html"
ELE_TIMEOUT = 20
ELE_COOKIE_KEYS = [
    "SID", "USERID", "UTUSER", "user_id", "cookie2", "unb", "munb",
    "t", "_tb_token_", "sgcookie", "loginScene", "appEntrance",
    "bindTag", "smartlock",
]
ELE_COOKIE_CACHE = Path(_HERE) / "elm_cookies_cache.json"
AUTH_FAILS: dict[str, str] = {}


def _elm_load_cache() -> dict:
    try:
        data = json.loads(ELE_COOKIE_CACHE.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else {}
    except Exception:                                        # noqa: BLE001
        return {}


def _elm_save_cache(remark: str, cookie: str) -> None:
    cache = _elm_load_cache()
    if not cookie:
        return
    if cache.get(remark) == cookie:
        return
    cache[remark] = cookie
    try:
        tmp = ELE_COOKIE_CACHE.with_suffix(".tmp")
        tmp.write_text(json.dumps(cache, ensure_ascii=False), encoding="utf-8")
        tmp.replace(ELE_COOKIE_CACHE)
    except Exception:                                        # noqa: BLE001
        pass

def _elm_login_headers() -> dict:
    return {
        "User-Agent": ELE_UA,
        "Referer": ELE_REFERER,
        "Origin": "https://servicewechat.com",
        "Accept": "application/json, text/plain, */*",
    }


def _elm_login_by_ipassport(session, wxcode: str) -> dict:
    """小程序真实换票口：POST /mini_program/login.do。"""
    form = {
        "type": "weixin_mini_program",
        "appId": ELE_APPID,
        "appName": "eleme",
        "appEntrance": "weixin",
        "appConstant": "eleme",
        "lang": "zh_CN",
        "isMobile": "true",
        "returnUrl": "",
        "needPassWebViewCookie": "false",
        "authorizationCode": wxcode,
    }
    resp = session.post(
        "https://ipassport.ele.me/mini_program/login.do",
        data=form,
        headers={**_elm_login_headers(),
                 "Content-Type": "application/x-www-form-urlencoded"},
        timeout=ELE_TIMEOUT,
    )
    try:
        payload = resp.json()
    except Exception as exc:                                 # noqa: BLE001
        raise RuntimeError(f"ipassport 返回非 JSON: {resp.text[:200]}") from exc
    if payload.get("ret") and "USER_VALIDATE" in str(payload.get("ret")):
        raise RuntimeError("login.do 触发风控滑块，请稍后重试")
    data = ((payload.get("content") or {}).get("data") or {})
    if data.get("loginResult") == "success" or data.get("SID") or data.get("sid"):
        if data.get("sid"):
            data["cookie2"] = data["sid"]
        return data
    if data.get("redirect"):
        raise RuntimeError("该微信号未绑定饿了么小程序（需先在微信打开饿了么/淘宝闪购完成授权）")
    msg = (data.get("titleMsg") or data.get("errorCode")
           or payload.get("msg") or json.dumps(payload, ensure_ascii=False)[:200])
    raise RuntimeError(f"ipassport 登录失败: {msg}")


def _elm_sync_cookies(session, login_data: dict) -> None:
    params_json = json.dumps(login_data, separators=(",", ":"), ensure_ascii=False)
    params_b64 = base64.b64encode(params_json.encode()).decode()
    bridge_url = (
        "https://ipassport.ele.me/mini_program_webview_end_bridge.htm"
        f"?params={quote(params_b64)}&appName=eleme&miniProgramType=weixin_mini_program"
    )
    session.get(bridge_url, headers=_elm_login_headers(), timeout=ELE_TIMEOUT)
    add_url = (
        "https://ipassport.ele.me/add"
        f"?t={login_data.get('t') or session.cookies.get('t', '')}"
        f"&USERID={login_data.get('USERID') or login_data.get('user_id', '')}"
        f"&UTUSER={login_data.get('UTUSER') or login_data.get('USERID') or login_data.get('user_id', '')}"
        f"&_tb_token_={login_data.get('_tb_token_') or session.cookies.get('_tb_token_', '')}"
        f"&cookie2={login_data.get('cookie2') or login_data.get('sid', '')}"
        f"&SID={quote(str(login_data.get('SID', '')))}"
        f"&tmsc={int(time.time() * 1000)}"
    )
    session.get(add_url, headers=_elm_login_headers(), timeout=ELE_TIMEOUT, allow_redirects=True)


def _elm_enrich_login_data(login_data: dict) -> dict:
    data = dict(login_data)
    data.setdefault("loginScene", "miniProgramLogin")
    data.setdefault("appEntrance", "weixin")
    data.setdefault("bindTag", "create")
    data.setdefault("smartlock", False)
    if data.get("USERID") and not data.get("user_id"):
        data["user_id"] = data["USERID"]
    if data.get("user_id") and not data.get("USERID"):
        data["USERID"] = data["user_id"]
    if data.get("UTUSER") is None and data.get("USERID"):
        data["UTUSER"] = data["USERID"]
    if data.get("munb") is None and data.get("unb") is not None:
        data["munb"] = data["unb"]
    if data.get("sid"):
        data["cookie2"] = str(data["sid"])
    elif data.get("cookie2") and not data.get("sid"):
        data["sid"] = data["cookie2"]
    return data


def _elm_cookies_to_string(cookies: dict) -> str:
    ordered, seen = [], set()
    for key in ELE_COOKIE_KEYS:
        value = cookies.get(key)
        if value is None or value == "":
            continue
        ordered.append(f"{key}={value}")
        seen.add(key)
    for key, value in cookies.items():
        if key in seen or value is None or value == "":
            continue
        ordered.append(f"{key}={value}")
    return "; ".join(ordered)


def _elm_build_cookie_dict(session, login_data: dict) -> dict:
    merged = _elm_enrich_login_data(login_data)
    result: dict = {}
    for key, value in session.cookies.get_dict().items():
        result[key] = str(value)
    skip_keys = {
        "elemeExt", "expires", "loginSucResultAction", "loginType",
        "loginResult", "resultCode", "titleMsg", "errorCode",
        "open_id", "union_id", "username", "snsType",
    }
    for key, value in merged.items():
        if key in skip_keys or value is None or value == "":
            continue
        if isinstance(value, (dict, list)):
            continue
        if isinstance(value, bool):
            result[key] = "false" if not value else "true"
        else:
            result[key] = str(value)
    return result


def _elm_login_by_wxcode(wxcode: str) -> tuple[dict, str]:
    session = requests.Session()
    session.trust_env = False
    login_data = _elm_enrich_login_data(_elm_login_by_ipassport(session, wxcode))
    _elm_sync_cookies(session, login_data)
    cookies = _elm_build_cookie_dict(session, login_data)
    if not cookies.get("SID") and not cookies.get("cookie2"):
        raise RuntimeError("登录成功但未拿到 SID/cookie2")
    return cookies, (cookies.get("USERID") or cookies.get("user_id") or "")


def _yyb_entries() -> list[tuple[str, str]]:
    """读取 YYB_SERVER 环境变量：每行「地址@账号ID或OpenID」。"""
    out: list[tuple[str, str]] = []
    seen: set[tuple[str, str]] = set()
    for raw in os.environ.get("YYB_SERVER", "").splitlines():
        value = raw.strip()
        if not value or value == "[object Object]" or "@" not in value:
            continue
        endpoint, ref = (part.strip() for part in value.rsplit("@", 1))
        if not endpoint or not ref:
            continue
        if not endpoint.startswith(("http://", "https://")):
            endpoint = "http://" + endpoint
        key = (endpoint.rstrip("/"), ref)
        if key in seen:
            continue
        seen.add(key)
        out.append(key)
    return out


def _find_yyb_code(body) -> str:
    """从 YYB /wxapp/getCode 响应中提取 wx.login code。"""
    if isinstance(body, dict):
        for key in ("wx_code", "login_code"):
            value = body.get(key)
            if isinstance(value, str) and value and value not in ("invalid", "null"):
                return value
        for child in body.values():
            found = _find_yyb_code(child)
            if found:
                return found
        value = body.get("code")
        if isinstance(value, str) and value and value not in ("invalid", "null"):
            return value
    elif isinstance(body, list):
        for child in body:
            found = _find_yyb_code(child)
            if found:
                return found
    return ""


def _yyb_get_wx_code(endpoint: str, ref: str, app_id: str) -> str:
    """POST /wxapp/getCode；YYB 开启协议鉴权时带 Authorization: Bearer。"""
    headers = {"Content-Type": "application/json"}
    api_key = cfg("YYB_API_KEY")
    if api_key:
        headers["Authorization"] = "Bearer " + api_key
    sess = requests.Session()
    sess.trust_env = False
    resp = sess.post(endpoint + "/wxapp/getCode",
                     json={"ref": ref, "app_id": app_id},
                     headers=headers, timeout=30)
    if resp.status_code >= 400:
        raise RuntimeError(f"YYB HTTP {resp.status_code}")
    try:
        body = resp.json()
    except ValueError:
        raise RuntimeError("YYB 返回非 JSON")
    if isinstance(body, dict) and body.get("code") not in (0, "0", None):
        msg = body.get("message") or body.get("msg") or ("code=%s" % body.get("code"))
        raise RuntimeError("YYB 取码失败：" + str(msg)[:100])
    code = _find_yyb_code(body)
    if not code:
        raise RuntimeError("YYB 未返回 wx.login code")
    return code


def _load_accounts_from_yyb() -> list[tuple[str, str]]:
    """YYB 模式：读取 YYB_SERVER，逐账号取 wx code → ipassport 换 Cookie；失败号回退本地缓存 Cookie。"""
    entries = _yyb_entries()
    if not entries:
        log("❌ 未读到账号：请配置 ELM_COOKIE / elm_cookie.txt，或配置 YYB_SERVER（每行 地址@账号ID）")
        return []
    only_raw = cfg("ELM_ONLY_REFS")
    if only_raw:
        only = {x.strip() for x in re.split(r"[,，\s]+", only_raw) if x.strip()}
        entries = [(ep, ref) for ep, ref in entries if ref in only]
        log(f"[YYB] ELM_ONLY_REFS={','.join(sorted(only))} → 只跑 {len(entries)} 个账号")
    if not entries:
        log("❌ YYB_SERVER 中没有可用账号（检查账号格式与 ELM_ONLY_REFS）")
        return []
    log(f"[YYB] 取码换饿了么 Cookie：共 {len(entries)} 个账号")
    cache = _elm_load_cache()
    out: list[tuple[str, str]] = []
    for idx, (endpoint, ref) in enumerate(entries, 1):
        rmk = f"账号{ref}"
        last_exc = None
        got = False
        for attempt in (1, 2):
            try:
                code = _yyb_get_wx_code(endpoint, ref, ELE_APPID)
                if not code:
                    raise RuntimeError("YYB 取码失败")
                cookies, uid = _elm_login_by_wxcode(code)
                ck = _elm_cookies_to_string(cookies)
                if not ck:
                    raise RuntimeError("登录成功但 Cookie 为空")
                log(f"  🔑 [{rmk}] 取码换登录态成功（USERID {uid or '未知'}，Cookie {len(ck)} 字符）")
                _elm_save_cache(rmk, ck)
                out.append((rmk, ck))
                got = True
                break
            except Exception as exc:                         # noqa: BLE001
                last_exc = exc
                if "风控滑块" in str(exc) and attempt == 1:
                    wait = random.uniform(8.0, 14.0)
                    log(f"  ⚠ [{rmk}] 登录触发风控滑块，{wait:.0f}s 后换码重试")
                    time.sleep(wait)
                    continue
                break
        if not got:
            msg = str(last_exc).replace("\n", " ")[:120]
            cached = str(cache.get(rmk) or "").strip()
            if cached:
                log(f"  ⚠ [{rmk}] 取码/换登录态失败（{msg}），改用上次缓存的 Cookie")
                out.append((rmk, cached))
            else:
                AUTH_FAILS[rmk] = msg
                log(f"  ❌ [{rmk}] 取饿了么 Cookie 失败：{msg}")
                out.append((rmk, ""))
        if idx < len(entries):
            time.sleep(random.uniform(4.0, 7.0))
    return out


# =========================================================================== #
#  账号解析
# =========================================================================== #

def parse_cookie_line(line: str) -> tuple[str, str]:
    """
    从一行里剥出 (备注, 纯 Cookie)。

    同时兼容两种写法，判定依据是「# 后面是否还有 key=value」：
        备注#cookie    → 小号A#cookie2=xxx; _m_h5_tk=yyy; ...
        cookie#备注    → cookie2=xxx; _m_h5_tk=yyy; ...#小号A
        裸 cookie      → 直接识别，备注自动从 userId / munb 里取
    """
    s = str(line or "").strip().replace("\u3000", " ")
    if not s:
        return "", ""
    remark = ""
    if "#" in s:
        head, tail = s.split("#", 1)
        if "=" in tail:                 # 备注#cookie
            remark, s = head.strip(), tail.strip()
        else:                           # cookie#备注
            s, remark = head.strip(), tail.strip()
    # 去掉行首的时间戳/标签等干扰，从第一个 key=value 起取到行尾
    parts = s.split()
    start = next((i for i, p in enumerate(parts) if re.match(r"^[A-Za-z0-9_]+=", p)), -1)
    if start < 0:
        return remark, s if "=" in s else ""
    cookie = " ".join(parts[start:]).strip()
    if not remark:
        remark = cookie_remark(cookie)
    return remark, cookie


def cookie_remark(cookie: str) -> str:
    """从 Cookie 里挑一个可读标识当备注，避免把整条 Cookie 打进日志。"""
    get = lambda k: (re.search(rf"(?:^|;\s*){re.escape(k)}=([^;]+)", cookie) or [None, ""])[1]  # noqa: E731
    munb = get("munb")
    uid = get("userId") or get("UTUSER")
    if munb and uid:
        return f"{munb[:-4]}****" if len(munb) > 4 else munb
    if uid:
        return f"uid{uid[-6:]}"
    return "账号"


def load_accounts() -> list[tuple[str, str]]:
    """返回 [(备注, cookie), ...]，去重且保持顺序。"""
    raw = ""
    for name in ("ELM_COOKIE", "LUCKYSTAR", "XX_ACCOUNTS", "LS_ACCOUNTS", "LUCKYSTAR_ACCOUNTS"):
        v = os.environ.get(name)
        if v and v.strip():
            raw = v
            break
    extra = "\n".join(cfg(k) for k in ("ELM_COOKIE2", "ELM_COOKIE3") if cfg(k))
    if extra:
        raw = f"{raw}\n{extra}" if raw else extra

    # 兜底：读「饿了么Code登录」CLI 产出的 cookie 文件（每行 <时间> <openid> <账号> <cookie>）
    if not raw.strip():
        custom = cfg("ELM_COOKIE_FILE")
        names = [custom] if custom else ["elm_cookie.txt", "eleme_cookie.txt"]
        here = Path(__file__).resolve().parent
        found = False
        for name in names:
            for cand in (Path(name), here / name, Path.cwd() / name, Path("/ql/data") / name,
                         Path("/ql/data/scripts") / name):
                try:
                    if cand.is_file():
                        txt = cand.read_text(encoding="utf-8", errors="ignore")
                        if txt.strip():
                            log(f"📂 Cookie 来源：文件 {cand}")
                            raw = txt
                            found = True
                            break
                except Exception:                               # noqa: BLE001
                    continue
            if found:
                break

    # YYB 模式：没有任何 ELM_COOKIE / Cookie 文件 → 尝试走 YYB 自动取码换 Cookie
    if not raw.strip():
        return _load_accounts_from_yyb()

    out, seen = [], set()
    for line in raw.split("\n"):
        # 允许用 & 拼一行多号（Cookie 本身不含 & 作为分隔符时安全）
        for seg in line.split("&") if "&" in line and "=" not in line.split("&")[0] else [line]:
            remark, cookie = parse_cookie_line(seg)
            if not cookie or cookie in seen:
                continue
            # 必须像 Cookie：至少 2 组 key=value
            if len(re.findall(r"[A-Za-z0-9_]+=", cookie)) < 2:
                log(f"⚠ 跳过疑似非 Cookie 的行：{seg[:60]}…")
                continue
            seen.add(cookie)
            out.append((remark or f"账号{len(out) + 1}", cookie))
    return out


# =========================================================================== #
#  网络层：mtop
# =========================================================================== #

class MtopError(Exception):
    pass


class ElmAccount:
    """单账号：mtop 会话 + 业务编排。"""

    def __init__(self, remark: str, cookie: str) -> None:
        self.remark = remark
        self.cookie = cookie.strip()
        self.lat = float(cfg("ELM_LAT", "31.2304"))
        self.lng = float(cfg("ELM_LNG", "121.4737"))
        self.app_key = cfg("ELM_APPKEY", "12574478")
        self.gateway = cfg("ELM_GATEWAY", "https://waimai-guide.ele.me/h5/").rstrip("/") + "/"
        # ★★ 2026-12-12 实测：mtop 是**两套网关分片**的，发错网关必被拦。
        #   · mtop.ele.biz.growth.task.*（任务族：querytask/pageview/trigger/receiveprize）
        #     打到 waimai-guide.ele.me → 恒定 FAIL_SYS_USER_VALIDATE（x5secdata 人机校验），
        #     换参数、加 asac、换 jsv/子版本全部无效；
        #     同一 token 同一 Cookie 打到通用网关 acs.m.taobao.com → SUCCESS + 完整 mlist（25 条）。
        #   · 反过来 homepage / signin / lottery / mall 这些 ele 专有 API 在 acs 上是
        #     FAIL_SYS_API_NOT_FOUNDED，必须留在 waimai-guide.ele.me。
        #   想换任务族网关：ELM_GATEWAY_TASK，置空则全部走主网关。
        self.gateway_task = cfg("ELM_GATEWAY_TASK",
                                "https://acs.m.taobao.com/h5/").rstrip("/") + "/"
        self.app_version = cfg("ELM_APP_VERSION", "12.8.8")
        self.task_times = int(cfg("ELM_TASK_TIMES", "3") or 3)
        self.session = requests.Session()
        self.proxies = self._proxies()
        self.result: dict[str, str] = {}
        #: 各网关各自的 _m_h5_tk（主网关之外还会用到任务网关，token 不共享）
        self.gw_cookie: dict[str, str] = {}
        #: 405::行为受限 熔断标记（账号级风控，命中后整轮不再发任何写请求）
        self.hard_blocked = False
        self.risk_flagged = False
        #: 幸运星余额（跑之前 / 跑之后），用于日志里给每个号播报「现有多少币」
        self.star_start: int | None = None
        self.star_end: int | None = None
        # ★ 实测关键：必须伪装成微信小程序环境，否则所有写接口返回 405::行为受限
        self.appid = cfg("ELEME_APPID", "wxece3a9a4c82f58c9")
        self.uid = self._cookie_get("UTUSER") or self._cookie_get("userId")
        # 设备指纹：按账号独占、跨账号不复用、跨运行稳定（详见 alloc_device）。
        # key 优先用 munb/UTUSER/userId —— 可读且与其他项目（共用 fingerd 时）对得上，
        # 取不到才退回 Cookie 哈希。
        self.account_key = (self._cookie_get("munb") or self._cookie_get("UTUSER")
                            or self._cookie_get("userId")
                            or hashlib.md5(self.cookie.encode()).hexdigest()[:12])
        self.dev = alloc_device(self.account_key,
                               reset=os.environ.get("ELM_RESET_DEVICE") == "1")
        self.wechat_version = self.dev.get("wechatVersion") or cfg("ELM_WECHAT_VERSION", "8.0.58")
        self.utdid = self.dev.get("utdid", "") if STEALTH else ""
        self.hdr = {
            "User-Agent": self.dev["ua"] if STEALTH else
                          ("Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) "
                           "AppleWebKit/605.1.15 Mobile/15E148 "
                           f"MicroMessenger/{self.wechat_version} miniProgram/{self.appid}"),
            "Referer": f"https://servicewechat.com/{self.appid}/831/page-frame.html",
            "Origin": "https://servicewechat.com",
            "Accept": "application/json,text/plain,*/*",
            "Content-Type": "application/x-www-form-urlencoded",
            "Accept-Language": "zh-CN,zh;q=0.9",
            "x-tap": "wx",
        }
        if STEALTH:
            # 真实小程序环境必带的设备/链路头（格式逆向自登录 CLI）。
            # 账号间 utdid 互不相同 —— 同一台机器多账号共用指纹是典型的关联风控特征。
            self.hdr.update({
                "x-utdid": self.utdid,
                "x-ele-ua": " ".join(filter(None, [
                    "RenderWay/miniProgram",
                    f"MiniAppId/{self.appid}",
                    f"MiniAppVersion/{self.app_version}",
                    f"DeviceId/{self.uid}" if self.uid else "",
                    "AppName/Wechat",
                    (f"Xiaomi/{self.dev['model']}/Android {self.dev['androidVersion']}"
                     if self.dev.get("os") == "android"
                     else "Apple/iPhone/iOS 17.0"),
                    f"Wechat/{self.wechat_version}",
                    "channel/wechat_app",
                    "subChannel/wechat_app.default",
                    f"Longitude/{self.lng:.4f}",
                    f"Latitude/{self.lat:.4f}",
                ])),
            })
            if self.uid:
                self.hdr["x-uid"] = self.uid

    # ---------- 基础 ----------
    def _proxies(self) -> dict | None:
        """
        解析代理环境变量，支持三种格式（逗号/换行分隔多条）：
          1. 长效代理：IP|端口|用户名|密码|过期日期
             如 1.2.3.4|1234|user|pass|2026-12-31
          2. http://user:pass@ip:port  /  http://ip:port
          3. ip:port
        规则：
          · 过期条目自动剔除（打警告，绝不用过期代理跑请求）
          · 多条时按账号 cookie 哈希稳定选取（同账号永远同一出口 IP）
        """
        raw = cfg("ELM_PROXY") or cfg("LUCKYSTAR_PROXY") or cfg("PROXY") or cfg("GLOBAL_PROXY")
        if not raw or not raw.strip():
            return None
        entries = [e.strip() for e in re.split(r"[,\n]+", raw) if e.strip()]
        today = datetime.now().strftime("%Y-%m-%d")
        usable: list[str] = []
        for e in entries:
            parts = e.split("|")
            if len(parts) == 5:                          # 长效格式 IP|PORT|USER|PASS|EXPIRE
                ip, port, user, pwd, expire = (x.strip() for x in parts)
                if expire and expire < today:            # 字符串比较即日期比较
                    log(f"⚠ 代理 {ip}:{port} 已于 {expire} 过期，跳过")
                    continue
                e = f"http://{quote(user)}:{quote(pwd)}@{ip}:{port}"
            elif "://" not in e:
                e = "http://" + e
            usable.append(e)
        if not usable:
            log("⚠ 所有代理条目均已过期，本次直连运行")
            return None
        pick = usable[0] if len(usable) == 1 else \
            usable[int(hashlib.md5(self.cookie.encode()).hexdigest(), 16) % len(usable)]
        return {"http": pick, "https": pick}

    def _log(self, msg: str) -> None:
        log(f"【{self.remark}】{msg}")

    def _cookie_get(self, key: str) -> str:
        from urllib.parse import unquote                             # noqa: PLC0415
        m = re.search(rf"(?:^|;\s*){re.escape(key)}=([^;]*)", self.cookie)
        return unquote(m.group(1)) if m else ""

    @property
    def token(self) -> str:
        """mtop 签名 token = Cookie 里 _m_h5_tk 的下划线前段。"""
        return self._token_in(self.cookie)

    @staticmethod
    def _token_in(cookie: str) -> str:
        m = re.search(r"(?:^|;\s*)_?m_h5_tk=([^;]+)", cookie or "")
        return m.group(1).split("_")[0] if m else ""

    def _cookie_for(self, gw: str) -> str:
        """
        取某个网关该用的 Cookie 串。
        主网关用 self.cookie；任务网关首次直接借主网关 token（实测 acs 认这个 sign），
        之后若任务网关自己下发过 token，就用它自己那套，两边互不污染。
        """
        if gw == self.gateway:
            return self.cookie
        alt = self.gw_cookie.get(gw, "")
        if not alt:
            return self.cookie
        base = re.sub(r";\s*_m_h5_tk(_enc)?=[^;]*", "", self.cookie, flags=re.I)
        return base.rstrip("; ") + "; " + alt

    def _update_alt_cookie(self, gw: str, set_cookie: str) -> bool:
        """按网关分别保存 _m_h5_tk：主网关写回 self.cookie，其它网关写 gw_cookie。"""
        if gw == self.gateway:
            return self._update_cookie(set_cookie)
        if not set_cookie:
            return False
        kv = dict(re.findall(r"(_m_h5_tk(?:_enc)?)=([^;,\s]+)", self.gw_cookie.get(gw, "")))
        found = dict(re.findall(r"(_m_h5_tk(?:_enc)?)=([^;,\s]+)", set_cookie))
        if not found:
            return False
        kv.update(found)
        self.gw_cookie[gw] = "; ".join(f"{k}={v}" for k, v in kv.items())
        return True

    def _update_cookie(self, set_cookie: str) -> bool:
        if not set_cookie:
            return False
        upd = []
        for k in ("_m_h5_tk", "_m_h5_tk_enc"):
            m = re.search(rf"{k}=([^;,\s]+)", set_cookie)
            if m:
                upd.append(f"{k}={m.group(1)}")
        if not upd:
            return False
        clean = re.sub(r";\s*_m_h5_tk(_enc)?=[^;]*", "", self.cookie, flags=re.I)
        self.cookie = clean.rstrip("; ") + "; " + "; ".join(upd)
        return True

    def _grab_set_cookie(self, resp) -> str:
        """尽量把响应里所有 Set-Cookie 都收齐（requests 合并后常被截断）。"""
        parts = []
        try:
            parts.extend(resp.raw.headers.getlist("Set-Cookie"))
        except Exception:                                       # noqa: BLE001
            pass
        single = resp.headers.get("Set-Cookie", "")
        if single and single not in parts:
            parts.append(single)
        # 兜底：有些网关的 _m_h5_tk_enc 只落在 requests 自己的 cookie jar 里
        try:
            for c in self.session.cookies:
                if c.name.startswith("_m_h5_tk"):
                    kv = f"{c.name}={c.value}"
                    if kv not in "; ".join(parts):
                        parts.append(kv)
        except Exception:                                       # noqa: BLE001
            pass
        return "; ".join(parts)

    # ★★ 申领 _m_h5_tk 用哪些接口（2026-12-12 本机实测，勿改回 querytask）
    #   · querytask（原实现）：空 token 直接 FAIL_SYS_USER_VALIDATE + Set-Cookie: x5secdata=…
    #     → 人机验证，永远不会下发 _m_h5_tk，且反复撞会加深风控。日志表现正是
    #       「3 次都返回正常 JSON、没有任何异常、就是拿不到 token」。
    #   · mtop.common.getTimestamp：免签白名单，返回 SUCCESS 且**不下发任何** Set-Cookie。
    #   · homepage：返回 FAIL_SYS_TOKEN_EMPTY 并下发 _m_h5_tk / _m_h5_tk_enc ← 用它。
    #   · 拿到 token 后按 md5(token&t&appKey&data) 签名重发，ret 变成 FAIL_BIZ_NOT_LOGIN
    #     即证明签名格式正确（无登录态时的正常回包）。
    PRIME_APIS = (
        (API["homepage"], {"bizScene": BIZ_SCENE, "version": PAGE_VERSION,
                           "latitude": 31.2304, "longitude": 121.4737, "cpnCodes": "[]"}),
        (API["property_detail"], {"bizScene": BIZ_SCENE, "convertType": "INTERACT_CENTER",
                                  "pageNo": 1, "pageSize": 1}),
    )

    def prime_token(self, quiet: bool = False) -> bool:
        """
        App 端 Cookie 通常不含 _m_h5_tk —— mtop 会在首个请求里通过
        Set-Cookie 下发 <token>_<ts>，拿到后才能签名。这里主动申领一次。

        规则：只用「免登录但需要签名」的业务接口领 token；遇到 USER_VALIDATE
        （x5secdata 人机校验）立刻放弃该接口，不做无意义重试。
        """
        if self.token:
            return True
        if DRYRUN:
            self._log("[dryrun] Cookie 无 _m_h5_tk，跳过申领（真机运行会自动获取）")
            return True
        self._log("Cookie 无 _m_h5_tk，向 mtop 申领签名 token …")
        last = "未发出请求"
        for attempt in range(3):
            for api, data in self.PRIME_APIS:
                note = ""
                try:
                    res = self.mtop(api, "1.0", data, retry=1)
                    ret0 = str(((res or {}).get("ret") or [""])[0])
                except Exception as exc:                        # noqa: BLE001
                    # mtop 在拿到新 token 后会以「token 失效」为由抛出重试，
                    # 这种情况 token 其实已经写进 Cookie，下面统一判断。
                    ret0, note = "", str(exc)[:90]
                if self.token:
                    self._log(f"✅ 已获取 token {self.token[:8]}…"
                              f"（来源 {api.split('.')[-2]}）")
                    return True
                last = f"{api.split('.')[-2]}::{ret0 or note}"
                if re.search(r"USER_VALIDATE", ret0):
                    self._log("⚠ 该接口要求人机校验（x5secdata），跳过，换下一个接口申领")
                elif note:
                    self._log(f"   申领失败（{api.split('.')[-2]}）：{note[:70]}")
            if attempt < 2:
                time.sleep(1.2)
        if not quiet:
            self._log(f"❌ 仍未拿到 _m_h5_tk｜最后一次：{last}")
            self._log("   → 三条排查方向（按命中率排序）：")
            self._log("     1) 出口 IP 被 mtop 判风险：关掉 ELM_PROXY 直连再跑一次")
            self._log("     2) 网关改版：把 ELM_GATEWAY 换成 tb.ele.me 的 H5 网关再试")
            self._log("     3) Cookie 已失效：重抓 tb.ele.me H5 端完整 Cookie（本身就带 _m_h5_tk）")
        return False

    def _gw_for(self, api: str) -> str:
        """按 API 前缀挑网关：任务族走通用 mtop，其余走 ele 主网关。"""
        if self.gateway_task and api.startswith("mtop.ele.biz.growth.task."):
            return self.gateway_task
        return self.gateway

    # ---------- mtop 请求 ----------
    def mtop(self, api: str, version: str, data: dict,
             extra_headers: dict | None = None, retry: int = 3,
             env: dict | None = None) -> dict:
        """POST + subVersion 5.0，自动处理 token 刷新与过期重试。
        env: 覆盖 aladdin 投放环境（platform/product/prodVersion/ttid），
             用于拉不同端的任务池（淘宝端 / 支付宝端）。
        """
        payload = json.dumps(data, ensure_ascii=False, separators=(",", ":"))
        tried_main = False
        e = env or {}
        e_platform = str(e.get("platform") or "android")
        e_product = str(e.get("product") or "eleme")
        e_ver = str(e.get("prodVersion") or self.app_version)
        e_ttid = str(e.get("ttid") or f"{e_platform}@{e_product}_{e_platform}_{e_ver}")
        for attempt in range(retry):
            t = str(int(time.time() * 1000))
            gw = self.gateway if tried_main else self._gw_for(api)
            cookie = self._cookie_for(gw)      # 各网关的 _m_h5_tk 分开存，互不覆盖
            tok = self._token_in(cookie)
            query = {
                "jsv": "2.7.5",
                "appKey": self.app_key,
                "t": t,
                "sign": md5(f"{tok}&{t}&{self.app_key}&{payload}"),
                "api": api,
                "v": version,
                "type": "originaljson",
                "dataType": "json",
                "data": payload,
                # aladdin 投放校验（App 原生环境注入，缺一不可）
                "platform": e_platform,
                "product": e_product,
                "prodVersion": e_ver,
                "ttid": e_ttid,
            }
            if "locationInfos" in data:
                query["locationInfos"] = json.dumps([{"lng": self.lng, "lat": self.lat}],
                                                    separators=(",", ":"))
            url = f"{gw}{api}/{version}/5.0/?" + urlencode(query)

            if DRYRUN:
                self._log(f"[dryrun] {api} v{version}  ← {gw}")
                self._log(f"         token={tok[:8]}…  sign={query['sign']}")
                self._log(f"         data={payload[:200]}")
                return {"ret": ["SUCCESS::dryrun"], "data": {"data": {}}}

            headers = dict(self.hdr)
            headers["Cookie"] = cookie
            if STEALTH:                     # 链路追踪 id 必须每次不同，否则一眼假
                headers["x-eleme-requestid"] = (
                    hashlib.sha1(os.urandom(16)).hexdigest().upper() + "|" + t)
            headers.update(extra_headers or {})
            try:
                resp = self.session.post(url, headers=headers, timeout=15, verify=False,
                                         proxies=self.proxies)
            except Exception as exc:                            # noqa: BLE001
                if attempt == retry - 1:
                    raise MtopError(f"网络异常：{str(exc)[:120]}") from exc
                time.sleep(1.5 * (attempt + 1))
                continue

            refreshed = self._update_alt_cookie(gw, self._grab_set_cookie(resp))
            try:
                js = resp.json()
            except Exception:                                   # noqa: BLE001
                raise MtopError(f"响应非 JSON：{resp.text[:160]}") from None
            ret = js.get("ret")
            ret0 = ret[0] if isinstance(ret, list) and ret else ""
            if re.search(r"USER_VALIDATE", str(ret0)):
                # 滑块/人机校验（响应同时下发 x5secdata）。重试毫无意义，只会加深标记。
                # 若这是任务族 API 且还没试过主网关，先回落主网关（多半是发错网关）。
                if not tried_main and self._gw_for(api) != self.gateway:
                    self._log(f"⚠ {api.split('.')[-2]} 在任务网关被人机校验，回落主网关重试")
                    tried_main = True
                    continue
                self._log("⚠ mtop 要求人机校验（FAIL_SYS_USER_VALIDATE / x5secdata），"
                          "本接口已停止重试")
                return js
            if re.search(r"TOKEN_EXOIRED|TOKEN_EXPIRED|TOKEN_EMPTY", str(ret0), re.I):
                if refreshed:
                    time.sleep(0.8)
                    continue                                    # token 已刷新，重试
                raise MtopError(f"token 失效且未回传新 token：{ret0}")
            if "API_NOT_FOUNDED" in str(ret0) and not tried_main:
                # 该 API 不在当前网关上线：回落主网关再试一次
                tried_main = True
                continue
            return js
        raise MtopError("请求重试次数耗尽")

    def parse_ret(self, res: dict) -> dict:
        """mtop 返回解包：ret[0] 以 SUCCESS 开头，业务数据在 data.data。

        顺手做账号级风控识别：命中 FAIL_BIZ_USER_RISK / 用户存在风险 说明账号已被
        平台标记，继续发写请求只会加重（实测同项目的老脚本也是立刻中止）。
        """
        if not res:
            return {"ok": False, "msg": "空响应", "data": {}}
        ret = res.get("ret")
        ret0 = ret[0] if isinstance(ret, list) and ret else ""
        out = ({"ok": True, "msg": ret0, "data": (res.get("data") or {}).get("data",
                res.get("data") or {})} if str(ret0).startswith("SUCCESS")
               else {"ok": False, "msg": ret0 or str(res)[:120], "data": res.get("data") or {}})
        if not self.risk_flagged and RISK_RE.search(str(ret0)):
            self.risk_flagged = True
            self._log(f"🚫 账号被风控标记：{str(ret0)[:70]}")
            self._log("   → 本轮立即中止，不再发任何写请求（继续请求只会加重）：")
            self._log("     1) ELM_RESET_DEVICE=1 换设备指纹，或换用 App 抓包 Cookie")
            self._log("     2) 换出口 IP / 降低频率（单账号每天 1 次就够）")
            self._log("     3) 或等 24h~7d 标记自然衰减再试")
        return out

    # ---------- 业务 ----------
    def homepage(self) -> dict | None:
        self.lat, self.lng = jitter(self.lat, self.lng)
        data = {
            "bizScene": BIZ_SCENE,
            "version": PAGE_VERSION,
            "latitude": self.lat,
            "longitude": self.lng,
            "cpnCodes": json.dumps(CPN_CODES, separators=(",", ":")),
        }
        r = self.parse_ret(self.mtop(API["homepage"], "1.0", data))
        if not r["ok"]:
            msg = str(r["msg"])
            self._log(f"❌ 首页聚合失败：{msg}")
            if re.search(r"NOT_LOGIN|SESSION_EXPIRED|未登录|SESSION", msg, re.I):
                self._log("   → 这是「Cookie 换不到登录态」，不是你代码的问题："
                          "unb/cookie2 这套 App Cookie 已失效，重抓 tb.ele.me H5 端完整 Cookie"
                          "（需同时含 unb、cookie2、_m_h5_tk、_m_h5_tk_enc、sgcookie）")
            elif re.search(r"USER_VALIDATE", msg):
                self._log("   → 命中人机校验：换设备指纹（ELM_RESET_DEVICE=1）或换出口 IP 后再试")
            return None
        d = r["data"] or {}
        # missionCollectionId: resource.data.INTERACT_RESOURCE_CPN[0].missionCollectionId
        cpns = ((d.get("resource") or {}).get("data") or {}).get("INTERACT_RESOURCE_CPN")
        first = cpns[0] if isinstance(cpns, list) and cpns else {}
        mission_collection_id = (first or {}).get("missionCollectionId", "")
        # 签到 copyId: signIn.data.signInQueryPrizeDTOS[today].extInfo.copyId
        signin_data = (d.get("signIn") or {}).get("data") or {}
        dtos = signin_data.get("signInQueryPrizeDTOS") or []
        today = next((x for x in dtos if isinstance(x, dict) and x.get("today")), {}) or {}
        copy_id = (((today.get("extInfo") or {}).get("copyId"))
                   or ((signin_data.get("extInfo") or {}).get("copyId")) or "")
        strategy = signin_data.get("signInRewardStrategy", "")
        # 今日奖励参数（actCode / sceneCode / prizeMark / signInDay）—— 签到接口必传，
        # 缺了会报 FAIL_BIZ_REWARD_MODE_NOT_SIGNIN_AND_RECEIVE
        awards = ((today.get("extInfo") or {}).get("stageAward")) or []
        award = awards[0] if awards else {}
        signed_today = bool(today.get("signIn"))
        if DEBUG:
            self._log(f"[调试] homepage signIn={json.dumps(d.get('signIn'), ensure_ascii=False)[:600]}")
        if mission_collection_id:
            self._log("✅ 首页聚合成功")
        else:
            self._log(f"⚠ 首页成功但无 missionCollectionId，业务字段：{list(d.keys())}")
        lotteries = ((d.get("resource") or {}).get("data") or {}).get("INTERACT_CENTER_LOTTERY") or []
        return {"missionCollectionId": mission_collection_id, "copyId": copy_id,
                "signInRewardStrategy": strategy, "award": award,
                "signedToday": signed_today, "lotteries": lotteries,
                "orderFree": d.get("orderFreeDraw"),
                "star": self._star_from(d)}

    @staticmethod
    def _star_from(d: dict) -> int | None:
        """
        从首页聚合 data 里取幸运星余额：
          主取 data.property.data.STAR.amount（实测 5600）
          兜底 data.exchangeV2.data.propertyInfo.remainAmount（兑换商城带的同值）
        """
        v = (((d.get("property") or {}).get("data") or {}).get("STAR") or {}).get("amount")
        if v in (None, ""):
            v = (((d.get("exchangeV2") or {}).get("data") or {})
                 .get("propertyInfo") or {}).get("remainAmount")
        try:
            return int(float(v)) if v not in (None, "") else None
        except Exception:                                   # noqa: BLE001
            return None

    def refresh_star(self) -> int | None:
        """重新拉一次首页聚合取余额（只读，不触发任何写行为）；失败返回 None。"""
        try:
            r = self.parse_ret(self.mtop(API["homepage"], "1.0", {
                "bizScene": BIZ_SCENE, "version": PAGE_VERSION,
                "latitude": self.lat, "longitude": self.lng,
                "cpnCodes": json.dumps(CPN_CODES, separators=(",", ":")),
            }))
        except Exception:                                   # noqa: BLE001
            return None
        return self._star_from(r.get("data") or {}) if r.get("ok") else None

    def signin(self, copy_id: str = "", strategy: str = "",
               award: dict | None = None, signed_today: bool = False) -> None:
        if cfg("ELM_SKIP_SIGNIN") == "1":
            self.result["签到"] = "➖ 已跳过"
            return
        if signed_today:
            self.result["签到"] = "✅ 今日已签"
            return
        award = award or {}
        # 2026-12-12：参考社区版 v5.17 —— payload 只带 copyId + bizScene + 坐标。
        # 原实现额外带 actCode/sceneCode/prizeMark/signInDay（1.5.0 时代"必传"），
        # 实测现在会让 recordsignin 报 FAIL_BIZ_REWARD_MODE_NOT_SIGNIN_AND_RECEIVE
        data = {"bizScene": BIZ_SCENE, "latitude": self.lat, "longitude": self.lng}
        if copy_id:
            data["copyId"] = copy_id
        # 策略 RECEIVE_AND_SIGNIN → 独立签到；SIGNIN_AND_RECEIVE → 签到并领奖（同 v5.17）
        order = ((API["signin"], API["recordsignin"])
                 if strategy == "SIGNIN_AND_RECEIVE"
                 else (API["recordsignin"], API["signin"]))
        r = {"ok": False, "msg": "未执行"}
        mode = ""
        for api in order:
            try:
                r = self.parse_ret(self.mtop(api, "1.0", data, {"asac": ASAC["SIGNIN"]}))
            except Exception as exc:                            # noqa: BLE001
                r = {"ok": False, "msg": str(exc)}
            if r["ok"]:
                mode = "签到并领奖" if api == API["signin"] else "独立签到"
                break
            _msg = str(r.get("msg", ""))
            if re.search(r"已签到|REPEAT|ALREADY", _msg, re.I):
                break
            # 只有「签到模式不匹配」才换另一个接口；风控/系统错误一律不重试（避免加重风控）
            if "REWARD_MODE" not in _msg:
                break
        if not r["ok"]:
            msg = str(r.get("msg", ""))
            self.result["签到"] = ("✅ 今日已签" if re.search(r"已签到|REPEAT|ALREADY", msg, re.I)
                              else f"❌ {msg[:60]}")
            return
        if r["ok"]:
            rewards = (r["data"] or {}).get("rewards") or []
            total = sum(int(float(x.get("prizeValue") or x.get("equityValue") or 0))
                        for x in rewards if isinstance(x, dict))
            ptype = "幸运星" if (rewards and rewards[0].get("prizeType") == "STAR") else (
                (rewards[0].get("prizeType") if rewards else "") or "奖励")
            self.result["签到"] = f"✅ +{total} {ptype}（{mode}）"

    # ---------- 公共参数（前端 Kj()/定位 的等价物） ----------
    def _kj(self) -> dict:
        return {"bizScene": BIZ_SCENE, "version": PAGE_VERSION}

    def _loc(self) -> dict:
        return {"latitude": self.lat, "longitude": self.lng}

    def wallet(self) -> None:
        """幸运星资产：余额（首页 property）+ 今日收益（明细 querypropertydetail）。"""
        # 余额：此时今日收益已入账，重新拉一次首页拿最新值
        end = self.refresh_star()
        if end is not None:
            self.star_end = end
        today = datetime.now().strftime("%Y-%m-%d")
        got = 0
        # 今日明细：必须翻页（pageSize=20，单号一天常 30~40 条 GRANT；
        # 只取第一页会严重少算，2026-12-23 某号首页 20 条仅 +1370，实际全天 +3138）
        try:
            for pn in range(1, 9):
                r = self.parse_ret(self.mtop(API["property_detail"], "1.0", {
                    **self._kj(), **self._loc(), "convertType": "INTERACT_CENTER",
                    "pageNo": pn, "pageSize": 20}))
                if not r["ok"]:
                    if pn == 1:
                        self.result["资产"] = f"❌ {str(r.get('msg'))[:40]}"
                    break
                d = r["data"] or {}
                lst = d.get("list") or []
                if not lst:
                    break
                stop = False
                for it in lst:
                    gs = str(it.get("gmtCreateStr") or "")
                    if gs[:10] < today:
                        stop = True
                        continue
                    if gs.startswith(today) and it.get("detailType") == "GRANT":
                        try:
                            got += int(float(it.get("amount") or 0))
                        except Exception:                   # noqa: BLE001
                            pass
                if stop or len(lst) < 20:
                    break
            self.result["资产"] = f"今日 +{got}"
        except Exception as exc:                            # noqa: BLE001
            self.result["资产"] = f"❌ {str(exc)[:40]}"

    def mall(self) -> None:
        """
        兑换商城：列出可兑商品。默认**只报告不兑换**（兑换会花掉幸运星，
        属于花钱行为，必须显式开启）：ELM_EXCHANGE=1 才自动兑，ELM_EXCHANGE_MAX 限件数。
        """
        try:
            r = self.parse_ret(self.mtop(API["mall_list"], "1.0", {
                **self._kj(), **self._loc(), "propertyBizType": "STAR",
                "pageNo": 1, "pageSize": 30}))
        except Exception as exc:                            # noqa: BLE001
            self.result["兑换"] = f"❌ {str(exc)[:40]}"
            return
        if not r["ok"]:
            self.result["兑换"] = f"❌ {str(r.get('msg'))[:40]}"
            return
        items = (r["data"] or {}).get("list") or []
        bal = self.star_end if self.star_end is not None else self.refresh_star()
        if bal is None:
            bal = self.star_start
        # ★ 实测（2026-12-12）exchangeStatus 的真实取值只有这几种：
        #     AVAILABLE             可兑
        #     INVENTORY_NOT_ENOUGH  库存不足（多为每日 15:00 补货，抢完即无）
        #     EXCHANGE_NOT_STARTED  未到开放时间
        #     PROPERTY_NOT_ENOUGH   星星不够（gapAmount = 还差多少）
        #     EXCHANGE_LIMIT / EXCHANGE_ENDED  已达上限 / 已结束
        #   原实现把「可兑」写成 EXCHANGE_ABLE / CAN_EXCHANGE / ONLINE（全是臆造值），
        #   结果 AVAILABLE 的商品一件都进不了 ready —— 开了 ELM_EXCHANGE=1 也永远兑不到。
        REASON = {
            "INVENTORY_NOT_ENOUGH": "库存不足·15点补货",
            "EXCHANGE_NOT_STARTED": "未到开放时间",
            "EXCHANGE_LIMIT": "已达兑换上限",
            "EXCHANGE_ENDED": "活动已结束",
            "PROPERTY_NOT_ENOUGH": "星星不够",
        }
        ready, near = [], []
        for it in items:
            ex = it.get("exchangeInfo") or {}
            status = str(ex.get("exchangeStatus") or "")
            cost = int(ex.get("consumeAmount") or 0)
            gap = int(ex.get("gapAmount") or 0)
            name = ((it.get("materialInfo") or {}).get("title")
                    or (it.get("bizExtInfo") or {}).get("exchangeIntroduction", "")[:14]
                    or f"商品{str(it.get('exchangeId'))[-4:]}")
            if status in ("AVAILABLE", "EXCHANGE_ABLE", "CAN_EXCHANGE", "ONLINE", "INIT", ""):
                if not gap and (bal is None or cost <= bal):
                    ready.append((name, cost, it))
                else:
                    need = gap or max(0, cost - (bal or 0))
                    near.append(f"{name}（差 {need} 星，需 {cost}）")
            else:
                why = REASON.get(status) or ((it.get("extInfo") or {}).get("errorDesc") or status)
                near.append(f"{name}（{why}，{cost} 星）")
        self._log(f"🛒 兑换商城 {len(items)} 件：可兑 {len(ready)}｜差一点 {len(near)}"
                  + (f"｜余额 {bal} 星" if bal is not None else ""))
        for x in near[:5]:
            self._log(f"   · {x}")
        if not ready:
            self.result["兑换"] = f"➖ 暂无可兑（{near[0] if near else '无商品'}）"
            return
        # 挑选策略：cheapest=星星升序；其它值按「|」分隔当关键词（如 抽纸|挂件），命中的排前面
        pick = cfg("ELM_EXCHANGE_PICK", "")
        if pick == "cheapest":
            ready.sort(key=lambda x: x[1])
        elif pick:
            kws = [k.strip() for k in pick.split("|") if k.strip()]
            hit = [r for r in ready if any(k in r[0] for k in kws)]
            if hit:
                ready = hit + [r for r in ready if r not in hit]
                self._log(f"   🎯 按关键词「{pick}」优先：{hit[0][0]}")
        for n, c, _ in ready[:5]:
            self._log(f"   ✔ 可兑[{n}] {c} 星")
        if cfg("ELM_EXCHANGE") != "1":
            self.result["兑换"] = "➖ 可兑 " + "、".join(n for n, _, _ in ready[:2]) + "（未开启自动兑）"
            self._log("   （自动兑换默认关闭：会扣幸运星且**兑换后不可撤销、不返还**。"
                      "确认要兑再设 ELM_EXCHANGE=1，ELM_EXCHANGE_MAX 控制一次最多兑几件）")
            return
        max_n = max(1, int(cfg("ELM_EXCHANGE_MAX", "1") or 1))
        plan = ready[:max_n]
        spend = sum(c for _, c, _ in plan)
        self._log(f"💸 自动兑换已开启：本轮最多 {max_n} 件，预计消耗 {spend} 星"
                  + (f"（{bal} → 约 {bal - spend}）" if bal is not None else ""))
        done = 0
        for name, cost, it in plan:
            try:
                rr = self.parse_ret(self.mtop(API["mall_exchange"], "1.0", {
                    **self._kj(), **self._loc(),
                    "actId": it.get("exchangeActId"),
                    "exchangeCollectionId": it.get("exchangeCollectionId"),
                    "exchangeId": it.get("exchangeId"),
                    "actCode": it.get("actCode"),
                    # ★ 实测必传 source，缺了就 FAIL_BIZ_ILLEGAL_ARGUMENT::业务来源不能为空
                    #   （前端兑换详情页调用时带的业务来源）
                    "source": "INTERACT_CENTER",
                    "rightId": it.get("rightId") or "",
                    "propertyBizType": "STAR",
                }, {"asac": ASAC["MALL_EXCHANGE"]}))
            except Exception as exc:                        # noqa: BLE001
                self._log(f"   ⚠ 兑换失败：{str(exc)[:50]}")
                continue
            if rr["ok"]:
                done += 1
                if bal is not None:
                    bal -= cost
                self._log(f"   ✅ 已兑换：{name}（-{cost} 星，剩约 {bal if bal is not None else '?'}）")
            else:
                self._log(f"   ⚠ 兑换[{name}]：{str(rr.get('msg'))[:60]}")
            nap_human(2.0)
        self.result["兑换"] = (f"✅ 成功兑 {done} 件（-{sum(c for n, c, _ in plan[:done]) if done else 0} 星）"
                          if done else "➖ 兑换未成功")

    def orderfree_draw(self, order_free: dict) -> None:
        """下单免单抽奖（需 cityId，通常要真下单才有机会；失败静默）。"""
        if cfg("ELM_SKIP_ORDERFREE") == "1":
            return
        data = (order_free or {}).get("data") or {}
        city_id = ((data.get("extInfo") or {}).get("cityId")
                   or cfg("ELM_CITY_ID", ""))
        payload = {**self._kj(), "bizScene": "order_free_draw",
                   "longitude": str(self.lng), "latitude": str(self.lat)}
        if city_id:
            payload["cityId"] = city_id
        try:
            r = self.parse_ret(self.mtop(API["orderfree_draw"], "1.0", payload,
                                         {"asac": ASAC["ORDER_FREE_DRAW"]}))
        except Exception:                                   # noqa: BLE001
            return
        if r["ok"]:
            self.result["免单抽"] = "✅ " + (self.lottery_prize(r["data"]) or "已抽")
            self._log(f"🎟 下单免单抽奖：{self.result['免单抽']}")
        elif DEBUG:
            self._log(f"🎟 下单免单抽奖未成：{str(r.get('msg'))[:60]}")

    def quiz(self) -> None:
        """
        趣味话题答题：actId 不在首页返回里（在答题页 URL 上），
        需用 ELM_QUIZ_ACTID 显式传入才执行。
        """
        act = cfg("ELM_QUIZ_ACTID")
        if not act:
            return
        src = cfg("ELM_QUIZ_SOURCE", "INTERACT_CENTER")
        try:
            r = self.parse_ret(self.mtop(API["quiz_query"], "1.0", {
                "actId": act, "bizScene": src, "source": src, **self._loc()}))
            if not r["ok"]:
                self._log(f"❓ 答题取题失败：{str(r.get('msg'))[:50]}")
                return
            d = r["data"] or {}
            q = d.get("questionDTO") or (d.get("questionList") or [{}])[0]
            copy_id = d.get("copyId") or ""
            answered, correct = d.get("answeredCount", 0), d.get("correctCount", 0)
            self._log(f"❓ 答题 已答{answered}/对{correct}")
            qid = q.get("questionId")
            opts = q.get("optionList") or q.get("options") or []
            if not qid or not opts:
                self.result["答题"] = "➖ 今日无题"
                return
            oid = (opts[0] or {}).get("optionId") or (opts[0] or {}).get("id")
            rs = self.parse_ret(self.mtop(API["quiz_submit"], "1.0", {
                "actId": act, "bizScene": src, "source": src, "copyId": copy_id,
                "questionId": qid, "optionId": oid, **self._loc()}))
            if not rs["ok"]:
                self.result["答题"] = f"➖ {str(rs.get('msg'))[:30]}"
                return
            ra = self.parse_ret(self.mtop(API["quiz_award"], "1.0", {
                "actId": act, "bizScene": src, "source": src, "copyId": copy_id,
                **self._loc()}, {"asac": ASAC["QUIZ_AWARD"]}))
            self.result["答题"] = ("🎁 " + self.lottery_prize(ra["data"]) if ra["ok"]
                              else f"➖ {str(ra.get('msg'))[:30]}")
            self._log(f"❓ 答题结果：{self.result['答题']}")
        except Exception as exc:                            # noqa: BLE001
            self._log(f"❓ 答题异常：{str(exc)[:50]}")

    def draw_lottery(self, lotteries: list) -> None:
        """
        夺宝/抽奖（mtop.alsc.interact.playapp.reward.lottery.draw）。
        入参与风控头 asac 都逆向自 engage-hub 1.4.2 前端包；
        每个组件默认抽 ELM_DRAW_TIMES 次（默认 1），未中奖/无机会即停。
        """
        if cfg("ELM_SKIP_DRAW") == "1":
            self.result["夺宝"] = "➖ 已跳过"
            return
        if not lotteries:
            self.result["夺宝"] = "➖ 本次无夺宝入口"
            return
        times = max(1, int(cfg("ELM_DRAW_TIMES", "1") or 1))
        wins, notes = 0, []
        for c in lotteries:
            act_id = (c or {}).get("actId")
            comp_id = (c or {}).get("componentId")
            if not act_id or not comp_id:
                continue
            for k in range(times):
                if self.risk_flagged:
                    break
                data = {
                    "actId": act_id,
                    "componentId": comp_id,
                    "bizScene": "INTERACT_CENTER_LOT",
                    "bizCode": "INTERACT_CENTER_LOT",
                    "longitude": str(self.lng),
                    "latitude": str(self.lat),
                    "extParams": json.dumps({"desc": "幸运福利"}, ensure_ascii=False),
                }
                try:
                    r = self.parse_ret(self.mtop(API["lottery_draw"], "1.0", data,
                                                 {"asac": ASAC["LOTTERY_DRAW"]}))
                except Exception as exc:                    # noqa: BLE001
                    notes.append(f"异常{str(exc)[:30]}")
                    break
                if r["ok"]:
                    prize = self.lottery_prize(r["data"])
                    wins += 1
                    notes.append(prize)
                    self._log(f"🎰 夺宝中奖：{prize}")
                    nap_human(1.4)
                    continue
                msg = str(r.get("msg", ""))
                if re.search(r"NO_ENOUGH_REMAIN|CHANCE|已抽完|次数|日剩", msg, re.I):
                    self._log(f"🎰 夺宝 次数已用完（{msg.split('::')[-1][:20]}）")
                    notes.append("今日次数已用完")
                elif re.search(r"未中奖|NO_DECISION_STRATEGY|NOT_WINNING", msg, re.I):
                    self._log("🎰 夺宝 未中奖")
                    notes.append("未中奖")
                else:
                    self._log(f"🎰 夺宝 {msg[:40]}")
                    notes.append(msg[:40])
                break
        if wins:
            self.result["夺宝"] = f"✅ 中 {wins} 次：{'、'.join(notes[:4])}"
        elif notes:
            self.result["夺宝"] = f"➖ {notes[0]}"
        else:
            self.result["夺宝"] = "➖ 无机会"

    @staticmethod
    def lottery_prize(data) -> str:
        """从抽奖返回里提炼奖励描述（幸运星/券/红包）。"""
        items = data if isinstance(data, list) else [data]
        out = []
        for it in items:
            if not isinstance(it, dict):
                continue
            dis = it.get("discountInfo") or {}
            info = it.get("materialInfo") or it.get("rightMaterialInfoDTO") or {}
            amount = dis.get("reductionYuan") or dis.get("reduction") or dis.get("amount")
            btype = str(dis.get("benefitType") or it.get("prizeType") or "")
            name = (info.get("title") if isinstance(info, dict) else "") or \
                {"VIRTUAL_INTEGRAL": "幸运星", "STAR": "幸运星", "COUPON": "优惠券",
                 "RED_PACKET": "红包"}.get(btype, btype or "奖励")
            if dis.get("benefitType") == "VIRTUAL_INTEGRAL":
                out.append(f"+{amount or ''} 幸运星".replace(" 幸运星", " 幸运星")
                           + (f"（{dis.get('reductionYuan')}元）" if dis.get("reductionYuan") else ""))
            elif name and amount and str(amount) not in str(name):
                out.append(f"{name} +{amount}")
            else:
                out.append(str(name))
        return "、".join(x for x in out if x) or "奖励"

    def query_tasks(self, mission_collection_id: str, env: dict | None = None) -> list[dict]:
        loc = json.dumps({"lng": self.lng, "lat": self.lat}, separators=(",", ":"))
        data = {
            "bizScene": BIZ_SCENE,
            "accountPlan": ACCOUNT_PLAN,
            "longitude": self.lng,
            "latitude": self.lat,
            "locationInfos": json.dumps([loc], separators=(",", ":")),
            "missionCollectionId": mission_collection_id,
            "launchChannels": "[]",
        }
        r = self.parse_ret(self.mtop(API["querytask"], "1.0", data, env=env))
        if not r["ok"]:
            self._log(f"❌ 查询任务失败：{r['msg']}")
            return []
        lst = (r["data"] or {}).get("mlist")
        if not isinstance(lst, list):
            self._log(f"⚠ 未找到 mlist，字段：{list((r['data'] or {}).keys())}")
            return []
        if DEBUG:
            for t in lst:
                self._log(f"[调试] task={json.dumps(t, ensure_ascii=False)[:800]}")
        return lst

    def query_tasks_all(self, mission_collection_id: str) -> list[dict]:
        """多端合并任务池（eleme / taobao / alipay），按 missionDefId 去重。
        每条任务打上 `_env` 标记（来源端名），后续 pageview/trigger/receiveprize 用
        对应端的投放环境请求（实测淘宝端任务必须带 taobao ttid）。"""
        envs = list(TASK_ENVS)
        only = cfg("ELM_TASK_ENVS", "").strip()
        if only:
            want = {x.strip() for x in re.split(r"[,，\s]+", only) if x.strip()}
            envs = [(n, e) for n, e in envs if n in want]
        seen: dict[str, dict] = {}
        order: list[str] = []
        by_env: dict[str, int] = {}
        for name, env in envs:
            try:
                lst = self.query_tasks(mission_collection_id, env=env)
            except Exception as exc:                            # noqa: BLE001
                self._log(f"⚠ 查询任务[{name}]异常：{str(exc)[:80]}")
                continue
            n = 0
            for t in lst:
                mid = str(t.get("missionDefId") or "")
                if not mid:
                    continue
                if mid in seen:
                    # 同一任务在多个端出现：优先保留「未完成」的那条
                    old = seen[mid]
                    if str(old.get("status")) == "FINISH" and str(t.get("status")) != "FINISH":
                        t["_env"] = old.get("_env")
                        seen[mid] = t
                    continue
                t["_env"] = name
                seen[mid] = t
                order.append(mid)
                n += 1
            by_env[name] = n
        merged = [seen[mid] for mid in order]
        if len(envs) > 1:
            self._log(f"任务池合并：{'/'.join(f'{k}×{v}' for k, v in by_env.items())} → 去重 {len(merged)} 个")
        return merged

    @staticmethod
    def _task_env(task: dict) -> dict | None:
        """取任务来源端对应的 aladdin 环境参数；eleme/未知返回 None（走默认）。"""
        name = str(task.get("_env") or "")
        for n, e in TASK_ENVS:
            if n == name:
                return e
        return None

    # ---- 埋点 ----
    @staticmethod
    def _need_more(task: dict) -> bool:
        """
        任务是否还有未完成进度。
        已完成的（status=FINISH 或 stage.count 已达 finalStageCount）**不要**重复上报：
        实测对已完成任务再打 pageview 直接吃 405::行为受限，是纯加风控分的自杀操作。
        """
        av = (task.get("actionConfig") or {}).get("actionValue") or {}
        if str(task.get("status") or "") == "FINISH":
            return False
        total = int(av.get("finalStageCount") or 1)
        done = int((task.get("stage") or {}).get("count") or 0)
        return done < total

    @staticmethod
    def _is_pageview(task: dict) -> bool:
        ac = task.get("actionConfig") or {}
        return ac.get("actionType") == "PAGEVIEW" and bool((ac.get("actionValue") or {}).get("pageSpm"))

    @staticmethod
    def _is_trigger(task: dict) -> bool:
        ac = task.get("actionConfig") or {}
        sc = (ac.get("actionValue") or {}).get("scenceCode")
        return ac.get("actionType") == "THIRD" and sc in ("commercial_click", "inter_change")

    def report_pageview(self, task: dict) -> dict:
        ac = task.get("actionConfig") or {}
        av = ac.get("actionValue") or {}
        loc = json.dumps({"lng": self.lng, "lat": self.lat}, separators=(",", ":"))
        data = {
            "bizScene": BIZ_SCENE,
            "accountPlan": ACCOUNT_PLAN,
            "longitude": self.lng,
            "latitude": self.lat,
            "locationInfos": json.dumps([loc], separators=(",", ":")),
            "collectionId": task.get("missionCollectionId") or task.get("missionCollectId"),
            "missionId": task.get("missionId") or task.get("missionDefId"),
            "pageFrom": av.get("pageSpm"),
            "actionCode": ac.get("actionType"),
        }
        # ★ 实测（2026-12-12）：任务里基本没有 pageStageTime，前端是原样把
        #   actionValue.pageStageTime 塞进 viewTime，undefined 时 JSON 直接丢掉该字段。
        #   原实现无条件塞 random(8,16)，等于凭空多一个服务端从没见过的 viewTime。
        st = av.get("pageStageTime")
        if st not in (None, ""):
            try:
                data["viewTime"] = int(st)
            except Exception:                               # noqa: BLE001
                pass
        if task.get("instanceId"):
            data["instanceId"] = task["instanceId"]
        # pageview 实际版本为 1.1
        return self.parse_ret(self.mtop(API["pageview"], "1.1", data,
                                        {"asac": ASAC["PAGEVIEW"]},
                                        env=self._task_env(task)))

    def report_trigger(self, task: dict) -> dict:
        now = int(time.time() * 1000)
        data = {
            "latitude": self.lat,
            "longitude": self.lng,
            "riskScene": "duobao_external",     # 关键：THIRD 任务统一用这个值
            "bizScene": str(task.get("missionDefId")),
            "eventType": "THIRD",
            "eventSubType": "EVENT_FINISH",
            "eventId": now,
            "eventIdemPotent": now,
            "eventTime": now,
            "triggerType": "SYNC",
            "collectionId": str(task.get("missionCollectionId")),
            "missionId": str(task.get("missionDefId")),
            "missionXId": task.get("missionXId") or "",
        }
        # 注：原 JS 版这里把 asac 传在了第 5 个（不存在的）参数位，等于没发；
        #     此处保持一致，避免多带 header 反而被风控拦。
        return self.parse_ret(self.mtop(API["trigger"], "1.1", data,
                                        env=self._task_env(task)))

    # ---- 领奖 ----
    @staticmethod
    def reward_stage_index(task: dict) -> int:
        for i, st in enumerate(task.get("missionStageDTOS") or []):
            st = st or {}
            sa = st.get("sourceAction") or {}
            if (st.get("status") == "FINISH" and st.get("rewardStatus") != "SUCCESS"
                    and sa.get("actionSubtype") != "NO_REWARD"
                    and sa.get("actionSubSubType") not in ("REWARD_SEND_AUTO", "NOTIFY_REACH_STAGE")):
                return i
        return -1

    def receive_prize(self, task: dict) -> dict:
        idx = self.reward_stage_index(task)
        if idx < 0:
            return {"ok": False, "skip": True, "msg": "无可领奖阶段（已领完或未完成）"}
        loc = json.dumps({"lng": self.lng, "lat": self.lat}, separators=(",", ":"))
        data = {
            "bizScene": BIZ_SCENE,
            "accountPlan": ACCOUNT_PLAN,
            "longitude": self.lng,
            "latitude": self.lat,
            "locationInfos": json.dumps([loc], separators=(",", ":")),
            "missionCollectionId": task.get("missionCollectionId") or task.get("missionCollectId"),
            "missionId": task.get("missionId") or task.get("missionDefId"),
            "asac": ASAC["PRIZE"],
        }
        if task.get("instanceId"):
            data["instanceId"] = task["instanceId"]
        st = (task.get("missionStageDTOS") or [])[idx] or {}
        if st.get("stageCount") is not None:
            data["count"] = st["stageCount"]
        if st.get("stageSum") is not None:
            data["sum"] = st["stageSum"]
        return self.parse_ret(self.mtop(API["receiveprize"], "1.0", data,
                                        env=self._task_env(task)))

    @staticmethod
    def task_title(task: dict) -> str:
        ev = ((task.get("ext") or {}).get("extValue")) or {}
        pinned = ev.get("pinnedTaskTitle") or {}
        if pinned.get("value"):
            return str(pinned["value"])
        return str(task.get("missionName") or task.get("showTitle") or task.get("taskName")
                   or task.get("missionDefId") or "未知任务")

    @staticmethod
    def prize_name(item: dict) -> str:
        """奖励展示名：兼容 materialInfo / rightMaterialInfoDTO 两套字段，兜底用币种名。"""
        item = item or {}
        for holder in ("materialInfo", "rightMaterialInfoDTO", "prizeMaterialInfo"):
            title = ((item.get(holder) or {}).get("title")) or ""
            if title:
                break
        else:
            title = item.get("name") or ""
        if not title:
            ptype = item.get("prizeType") or ""
            title = {"STAR": "幸运星", "INTEGRAL_PROPERTY": "积分", "COUPON": "优惠券",
                     "RED_PACKET": "红包"}.get(ptype, ptype or "奖励")
        value = item.get("prizeValue") or item.get("equityValue") or item.get("value") or ""
        if value in ("", None):
            return title
        return title if re.search(r"\d", str(title)) else f"{title} +{value}"

    @classmethod
    def prize_summary(cls, data: dict) -> str:
        return "、".join(cls.prize_name(x) for x in ((data or {}).get("rlist") or [])[:4])

    # ---------- 编排 ----------
    # ---- 星饱饱养成（灰度功能；2026-12-23 新增） ----
    def cultivation(self) -> dict:
        """星饱饱：喂食(每天最多 3 次) → 领取攒下的星星 → 开免费 +20% 加成(1h)。

        接口来自 engage-hub 2.0.0 前端包（`cultivate.prop.use` / `cultivation.star.claim`
        / `cultivate.burst`，bizScene 是 `star_cultivate_game` 不是 interact_center）。
        账号若未进灰度，首页 `cultivateBase.data` 为空 → 直接跳过。
        返回 {"ok", "fed", "stars", "burst"}。
        """
        info: dict = {"ok": False, "fed": 0, "stars": 0, "burst": ""}
        if cfg("ELM_CULTIVATION", "1") == "0":
            return info
        data = {
            "bizScene": BIZ_SCENE,
            "version": PAGE_VERSION,
            "latitude": self.lat,
            "longitude": self.lng,
            "cpnCodes": json.dumps(CPN_CODES, separators=(",", ":")),
            "modules": json.dumps(["cultivateBase"], separators=(",", ":")),
        }
        try:
            p = self.parse_ret(self.mtop(API["homepage"], "1.0", data))
        except Exception as exc:                                # noqa: BLE001
            self._log(f"⚠ 星饱饱首页异常：{str(exc)[:60]}")
            return info
        base = (((p.get("data") or {}).get("cultivateBase") or {}).get("data") or {}) if p.get("ok") else {}
        if not base:
            return info
        info["ok"] = True

        # 1) 喂食（每喂一次产出一份 newUncollectedStar，需再 claim）
        cnt = int((base.get("food") or {}).get("count") or 0)
        for _i in range(min(cnt, 5)):
            payload = {
                "bizScene": CULTIVATE_BIZ,
                "requestId": "feed-" + uuid.uuid4().hex,
                "propType": "FREE_FOOD",
                "latitude": self.lat,
                "longitude": self.lng,
            }
            r = self.parse_ret(self.mtop(API["cultivation_feed"], "1.0", payload,
                                         {"asac": ASAC["CULTIVATION_FEED"]}))
            if not r["ok"]:
                self._log(f"⚠ 星饱饱喂食失败：{str(r['msg'])[:70]}")
                break
            info["fed"] += 1
            time.sleep(random.uniform(1.3, 2.3))

        # 2) 重新拉一次状态，把 uncollectedStars 逐个领掉
        try:
            p2 = self.parse_ret(self.mtop(API["homepage"], "1.0", data))
            b2 = (((p2.get("data") or {}).get("cultivateBase") or {}).get("data") or {})
        except Exception:                                       # noqa: BLE001
            b2 = {}
        for st in (b2.get("uncollectedStars") or []):
            iid = (st or {}).get("instanceId")
            if not iid:
                continue
            payload = {
                "bizScene": CULTIVATE_BIZ,
                "requestId": "claim-" + uuid.uuid4().hex,
                "instanceId": iid,
            }
            r = self.parse_ret(self.mtop(API["cultivation_claim"], "1.0", payload))
            if r.get("ok"):
                try:
                    info["stars"] += int((r.get("data") or {}).get("receivedStars") or 0)
                except (TypeError, ValueError):
                    pass
            else:
                self._log(f"⚠ 星饱饱领星失败：{str(r.get('msg'))[:70]}")
            time.sleep(random.uniform(1.2, 2.0))

        # 3) 免费加成 +20%（已生效则跳过；今日免费次数用过会返回 FREE_BURST_USED）
        buff = base.get("currBuff") or {}
        try:
            remain = int(buff.get("remainingTime") or 0)
        except (TypeError, ValueError):
            remain = 0
        if remain > 0:
            info["burst"] = f"加成生效中(剩{max(1, remain // 60000)}分)"
        else:
            payload = {"bizScene": CULTIVATE_BIZ, "triggerType": "FREE_BURST"}
            r = self.parse_ret(self.mtop(API["cultivation_burst"], "1.0", payload))
            if r.get("ok"):
                info["burst"] = "FREE_BURST(+20% 1h)"
                self._log("⚡ 星饱饱加成已开启：任务幸运星 +20%，签到幸运星 +20%（1 小时）")
            else:
                msg = str(r.get("msg") or "")
                if "FREE_BURST_USED" in msg:
                    info["burst"] = "今日免费加成已用过"
                else:
                    info["burst"] = f"加成未开启 {msg[:40]}"

        if info["fed"] or info["stars"]:
            self._log(f"🍚 星饱饱养成：喂食 {info['fed']} 次，领取 {info['stars']} 星"
                      + (f"｜{info['burst']}" if info["burst"] else ""))
        else:
            tail = f"｜{info['burst']}" if info["burst"] else ""
            if tail:
                self._log(f"🍚 星饱饱养成：无食物可喂{tail}")
        return info

    def run(self) -> dict:
        self._log(f"开始｜设备 {self.dev.get('model')} / Android {self.dev.get('androidVersion')}"
                  f" / {self.dev.get('channel')}")
        if not self.token and not self.prime_token():
            self.result["Cookie"] = "❌ 缺少 _m_h5_tk 且申领失败"
            self._log(self.result["Cookie"])
            return self.result

        mission_collection_id, copy_id, strategy, award, signed = "", "", "", {}, False
        hp: dict = {}
        try:
            hp = self.homepage() or {}
            mission_collection_id = hp.get("missionCollectionId", "")
            copy_id = hp.get("copyId", "")
            strategy = hp.get("signInRewardStrategy", "")
            award = hp.get("award") or {}
            signed = bool(hp.get("signedToday"))
        except Exception as exc:                                # noqa: BLE001
            self._log(f"❌ 首页聚合异常：{exc}")

        # 开跑前先播报本号现有幸运星（跑完会再报一次，方便看这轮薅到多少）
        self.star_start = hp.get("star")
        if self.star_start is None:
            self.star_start = self.refresh_star()
        if self.star_start is not None:
            self._log(f"💰 现有幸运星：{self.star_start}")
            self.result["余额"] = f"{self.star_start} 星"

        # 星饱饱养成：喂食 + 领星 + 开 +20% 加成（必须赶在签到/任务之前，加成才覆盖本轮）
        try:
            cult = self.cultivation()
            if cult.get("ok"):
                bits = []
                if cult.get("fed"):
                    bits.append(f"喂{cult['fed']}次")
                if cult.get("stars"):
                    bits.append(f"+{cult['stars']}星")
                if bits:
                    self.result["星饱饱"] = " ".join(bits)
        except Exception as exc:                                # noqa: BLE001
            self._log(f"⚠ 星饱饱异常：{str(exc)[:60]}")

        self.signin(copy_id, strategy, award, signed)

        # 夺宝/抽奖（首页聚合给出的 INTERACT_CENTER_LOTTERY 组件）
        try:
            self.draw_lottery(hp.get("lotteries") or [])
        except Exception as exc:                                # noqa: BLE001
            self.result["夺宝"] = f"❌ {exc}"
            self._log(f"⚠ 夺宝异常：{exc}")

        # 下单免单抽奖 / 答题（有入口才做）
        try:
            self.orderfree_draw(hp.get("orderFree") or {})
        except Exception as exc:                                # noqa: BLE001
            self._log(f"⚠ 免单抽异常：{str(exc)[:40]}")
        try:
            self.quiz()
        except Exception as exc:                                # noqa: BLE001
            self._log(f"⚠ 答题异常：{str(exc)[:40]}")

        if self.risk_flagged:                    # 账号已被标记，写请求一律不再发
            self.result["任务"] = "⛔ 风控中止（未再发写请求）"
            return self.finish(brief=True)      # 被标记就别再刷接口，只播报余额

        if not mission_collection_id:
            self.result["任务"] = "➖ 无 missionCollectionId，跳过"
            self._log("⚠ 未拿到 missionCollectionId，任务链路终止")
            return self.finish()

        if cfg("ELM_SKIP_TASKS") == "1":
            self.result["任务"] = "➖ 已跳过"
            return self.finish()

        try:
            tasks = self.query_tasks_all(mission_collection_id)
        except Exception as exc:                                # noqa: BLE001
            self.result["任务"] = f"❌ 查询异常 {exc}"
            return self.finish()

        # 第一轮：浏览埋点 + THIRD 触发
        kinds: dict[str, int] = {}
        for t in tasks:
            at = str(((t.get("actionConfig") or {}).get("actionType")) or "?")
            kinds[at] = kinds.get(at, 0) + 1
        self._log(f"第一轮：{len(tasks)} 个任务（" +
                  "、".join(f"{k}×{v}" for k, v in sorted(kinds.items())) + "），开始埋点")
        blocked = 0
        third_417 = 0                # 417 是**按任务**过滤的，不是整个入口都死，别一刀切停手
        third_blocked = False
        skipped_done = 0
        if HUMAN:                                   # 打乱顺序，别每次都是固定套路
            random.shuffle(tasks)
        for task in tasks:
            if self.risk_flagged:                # 埋点途中被标记 -> 立刻收手
                self._log("🚫 已被风控标记，中止剩余埋点")
                break
            title = self.task_title(task)
            try:
                if self._is_pageview(task):
                    av = (task.get("actionConfig") or {}).get("actionValue") or {}
                    need = min(max(0, int(av.get("finalStageCount") or 1)
                                   - int((task.get("stage") or {}).get("count") or 0)),
                               int(av.get("dayLimitCount") or 99),
                               max(1, self.task_times))
                    if need <= 0:
                        skipped_done += 1
                        continue                    # 已完成的任务重复上报 -> 405，直接跳过
                    if need > 1:
                        self._log(f"👁 浏览[{title}] 分{av.get('finalStageCount')}段，"
                                  f"已{(task.get('stage') or {}).get('count') or 0}段，补{need}次")
                    for i in range(need):
                        r = self.report_pageview(task)
                        if r["ok"]:
                            self._log(f"👁 浏览[{title}] 上报成功"
                                      + (f" ({i + 1}/{need})" if need > 1 else ""))
                            if i + 1 < need:
                                nap_human(2.0)
                            continue
                        msg = str(r["msg"])
                        self._log(f"👁 浏览[{title}] ⚠ {msg[:50]}")
                        if "405" in msg or "受限" in msg:
                            blocked += 1
                            if blocked >= 2:        # 已被限流就别继续撞，越撞越黑
                                self._log("⛔ 连续行为受限（405）：这是**账号级**短时风控，"
                                          "跟出口 IP 无关（同 IP 另一个号同样请求是 SUCCESS）。"
                                          "本轮立即停手，写请求一个都不再发")
                                self._log("   → 恢复：停用该号 6~24h；急用可换设备指纹"
                                          "（ELM_RESET_DEVICE=1）+ 换号，别连着试")
                                self.hard_blocked = True
                        break
                    if self.hard_blocked:
                        break
                    nap_human(1.6)
                elif self._is_trigger(task):
                    if third_blocked or not self._need_more(task):
                        continue
                    av = (task.get("actionConfig") or {}).get("actionValue") or {}
                    total = int(av.get("finalStageCount") or 1)
                    done = int((task.get("stage") or {}).get("count") or 0)
                    need = min(max(0, total - done), self.task_times)
                    self._log(f"👆 点击[{title}] {av.get('scenceCode')} 需{total}次/已{done}次/补{need}次")
                    for i in range(need):
                        r = self.report_trigger(task)
                        if not r["ok"]:
                            msg = str(r["msg"])
                            self._log(f"   ⚠ 触发 {i + 1}/{need}：{msg[:60]}")
                            if re.search(r"^417|过滤bizScene|防止作弊", msg):
                                third_417 += 1
                                self._log(f"   ↷ 417：这个任务的 bizScene 不在服务端"
                                          f"白名单（累计 {third_417} 个），跳过它继续试别的")
                                if third_417 >= 6:
                                    third_blocked = True
                                    self._log("   ⛔ 连续 6 个 THIRD 都被过滤：说明这批任务"
                                              "服务端只认真人跳转，别再试了")
                            break
                        nap_human(2.2)
            except Exception as exc:                            # noqa: BLE001
                self._log(f"⚠ 埋点异常[{title}]：{exc}")

        if self.hard_blocked:
            # 账号已「行为受限」：埋点全部停发，但已完成的奖励还是值得领一次
            # （领奖是写请求，所以只试一轮，撞到 405 立刻停）
            self._log("⛔ 账号已行为受限：不再发埋点请求，仅尝试领奖一次（已完成的不白做）")
        if skipped_done:
            self._log(f"⏭ 跳过 {skipped_done} 个已完成任务（已完成还重复上报，只会换回 405）")
        try:
            tasks2 = self.query_tasks_all(mission_collection_id)
        except Exception as exc:                                # noqa: BLE001
            self._log(f"❌ 重新查询异常：{exc}")
            tasks2 = tasks
        got, ok_cnt = [], 0
        for task in tasks2:
            if self.risk_flagged:                # 领奖途中被标记 -> 立刻收手
                self._log("🚫 已被风控标记，中止剩余领奖")
                break
            title = self.task_title(task)
            try:
                r = self.receive_prize(task)
                if r.get("ok"):
                    ok_cnt += 1
                    s = self.prize_summary(r.get("data") or {})
                    got.append(s or title)
                    self._log(f"🎁 领奖[{title}] 成功{s and '：' + s}")
                elif r.get("skip"):
                    pass
                else:
                    msg = str(r.get("msg"))
                    if "405" in msg or "受限" in msg:
                        self._log("⛔ 领奖也返回 405，立即停手（不再逐个任务去撞）")
                        break
                    if DEBUG:
                        self._log(f"⚠ 领奖[{title}]：{msg[:60]}")
                nap_human(1.8)
            except Exception as exc:                            # noqa: BLE001
                self._log(f"⚠ 领奖异常[{title}]：{exc}")
        self.result["任务"] = (f"✅ 领到 {ok_cnt} 份：{'、'.join(got[:5])}" if got
                           else f"➖ 无可领（{len(tasks2)} 个任务）")
        return self.finish()

    def finish(self, brief: bool = False) -> dict:
        """
        统一收尾（所有出口都走这里，保证每个账号的日志里都有余额一行）：
          资产/余额刷新 → 兑换商城 → 打印「现有 X → Y（本轮 +N）」→ 结果汇总
        brief=True（风控中止）时不再发任何请求，只播报已知余额。
        """
        if not brief:
            try:
                self.wallet()                   # 内部会刷新余额（此时今日收益已入账）
            except Exception as exc:                            # noqa: BLE001
                self._log(f"⚠ 资产查询异常：{str(exc)[:40]}")
            try:
                self.mall()
            except Exception as exc:                            # noqa: BLE001
                self._log(f"⚠ 兑换商城异常：{str(exc)[:40]}")
        s, e = self.star_start, self.star_end
        if s is not None and e is not None and e != s:
            self._log(f"💰 幸运星 {s} → {e}（本轮 {'+' if e >= s else ''}{e - s}）")
        elif e is not None:
            self._log(f"💰 幸运星余额：{e}")
        elif s is not None:
            self._log(f"💰 幸运星余额：{s}")
        self.result["余额"] = (f"{s} → {e} 星" if (s is not None and e is not None and e != s)
                          else f"{e if e is not None else s} 星"
                          if (e is not None or s is not None) else "")
        if not self.result.get("余额"):
            self.result.pop("余额", None)
        line = " ".join(f"{k}:{v}" for k, v in self.result.items())
        if line:
            self._log(line)
        return self.result


# =========================================================================== #
#  通知
# =========================================================================== #

def build_html(rows: list, ok_cnt: int, total: int, cost: int) -> str:
    """斑马纹 HTML 卡片（PushPlus template=html）
    2026-12-13 精简版：账号 / 当天收益 / 余额 / 签到✅❌ / 任务✅❌ / 兑换；
    失败原因统一收在表格下方红区，任务不再列明细。"""
    th = ('<th style="padding:9px 8px;border-bottom:2px solid #e8e8e8;text-align:left;'
          'font-size:13px;color:#555;white-space:nowrap;font-weight:600">')
    td = ('<td style="padding:9px 8px;font-size:13px;color:#333;border-bottom:1px solid #f0f0f0;'
          'white-space:nowrap">')
    head = ('<div style="font-family:sans-serif">'
            f'<div style="font-size:16px;font-weight:600;color:#222">饿了么幸运星 {ok_cnt}/{total}</div>'
            f'<div style="font-size:12px;color:#999;margin:4px 0 12px">'
            f'{datetime.now():%Y-%m-%d %H:%M} · 耗时 {cost}s</div>'
            '<table style="border-collapse:collapse;width:100%;background:#fff">'
            f'<thead><tr style="background:#fafafa">{th}账号</th>{th}当天收益</th>{th}余额</th>'
            f'{th}签到</th>{th}任务</th>{th}兑换</th></tr></thead><tbody>')
    body, fails = [], []
    for i, (rmk, res) in enumerate(rows):
        bg = "#f7f8fa" if i % 2 == 0 else "#ffffff"
        bal = str(res.get("余额", "—"))
        nums = re.findall(r"[\d]+", bal.replace(",", ""))
        cur = nums[-1] if nums else bal                       # 余额取箭头后那个数
        gain = "—"
        g = re.search(r"([+\-]\d+)", str(res.get("资产", "")))  # 优先用「今日 +N」
        if g:
            gain = g.group(1)
        elif len(nums) >= 2:
            try:
                gain = "%+d" % (int(nums[-1]) - int(nums[0]))
            except Exception:                               # noqa: BLE001
                pass

        def mark(key: str) -> str:
            v = str(res.get(key, ""))
            if v.startswith("✅"):
                return '<span style="color:#16a34a;font-weight:700">✅</span>'
            if v.startswith("❌"):
                fails.append((rmk, key, v.lstrip("❌").strip()))
                return '<span style="color:#dc2626;font-weight:700">❌</span>'
            return '<span style="color:#999">—</span>'

        body.append(
            f'<tr style="background:{bg}">{td}<b>{rmk}</b></td>'
            f'{td}<span style="color:#dc2626;font-weight:600">{gain}</span></td>'
            f'{td}{cur}</td>'
            f'{td}{mark("签到")}</td>{td}{mark("任务")}</td>'
            f'{td}{str(res.get("兑换", "—"))[:26]}</td></tr>')
    tail = ""
    if fails:
        items = "".join(
            f'<div style="font-size:12px;color:#a8071a;line-height:1.75">'
            f'<b>{r}</b> · {k}：{v[:80]}</div>' for r, k, v in fails)
        tail = ('<div style="margin-top:14px;padding:10px 12px;background:#fff1f0;'
                'border-left:3px solid #ff4d4f;border-radius:4px">'
                '<div style="font-size:13px;font-weight:600;color:#a8071a;margin-bottom:6px">'
                f'❌ 失败原因（{len(fails)} 项）</div>{items}</div>')
    return head + "".join(body) + "</tbody></table></div>" + tail


def send_notify(content: str, html: str | None = None) -> None:
    """只打印汇总日志（不内置推送）。"""
    log("\n" + "=" * 46)
    log(content)
    log("=" * 46)


# =========================================================================== #
#  入口
# =========================================================================== #

def main() -> int:
    argv = sys.argv[1:]
    log(f"===== 饿了么「幸运星」自动任务 v{SCRIPT_VERSION}"
        f"{' [DRYRUN]' if DRYRUN else ''} =====")

    accounts = load_accounts()
    if "--dump-account" in argv:
        for i, (rmk, ck) in enumerate(accounts, 1):
            tk = (re.search(r"_?m_h5_tk=([^;]+)", ck) or [None, ""])[1]
            log(f"[{i}] 备注={rmk} token={tk[:10]}… cookie长度={len(ck)} 组数="
                f"{len(re.findall(r'[A-Za-z0-9_]+=', ck))}")
        log(f"共 {len(accounts)} 个账号")
        return 0

    if not accounts:
        msg = "❌ 未读到账号：请配置 ELM_COOKIE / elm_cookie.txt，或配置 YYB_SERVER（每行 地址@账号ID）"
        log(msg)
        send_notify(msg)
        return 1

    _active = [(r, c) for r, c in accounts if c]
    log(f"账号 {len(accounts)} 个（取CK成功 {len(_active)}）| 经纬度 {cfg('ELM_LAT', '31.2304')},{cfg('ELM_LNG', '121.4737')} "
        f"| appKey {cfg('ELM_APPKEY', '12574478')} | 代理 {'开' if _active and ElmAccount(*_active[0]).proxies else '关'}")
    if _active:
        _px = ElmAccount(*_active[0]).proxies
        if _px:
            _h = _px["http"]
            _host = re.sub(r"^https?://", "", _h).split("@")[-1].split("/")[0]
            _masked = re.sub(r"(//[^:]+):[^@]+@", r"\1:***@", _h)
            log(f"🌐 代理出口（账号1）：{_host}（{_masked}）")
    no_token = [rmk for rmk, ck in _active if not re.search(r"_?m_h5_tk=", ck)]
    if no_token:
        log(f"ℹ {len(no_token)} 个账号的 Cookie 不含 _m_h5_tk（App 端 Cookie 形态），"
            f"运行时将自动向 mtop 申领（v1.5.1 起用 homepage 申领，不再用 querytask）")

    if "--risk-check" in argv:
        acc = ElmAccount(*accounts[0])
        log(f"[体检] 账号 {acc.remark}｜设备 {acc.dev.get('model')} / Android "
            f"{acc.dev.get('androidVersion')} / {acc.dev.get('channel')}")
        _ua = acc.hdr["User-Agent"]
        _mp = bool(re.search(r"MiniProgramEnv|miniProgram/|XWEB/|MMWEBSDK/", _ua))
        log(f"[体检] 环境头：小程序 UA = {'✓' if _mp else '✗（写接口必被 405 拦）'}｜"
            f"x-utdid = {acc.hdr.get('x-utdid', '(未发)')[:14]}…｜"
            f"x-ele-ua = {'✓' if acc.hdr.get('x-ele-ua') else '✗'}")
        if not acc.prime_token():
            log("[体检] ❌ 拿不到 _m_h5_tk，Cookie 可能已失效")
            return 1
        verdict = []
        hp = None
        try:
            hp = acc.homepage()
            verdict.append(("首页聚合", "✅ 通过" if hp else "❌ 失败"))
        except Exception as exc:                            # noqa: BLE001
            verdict.append(("首页聚合", f"❌ {exc}"))
        mid = (hp or {}).get("missionCollectionId", "")
        tasks = acc.query_tasks(mid) if mid else []
        verdict.append(("任务列表", f"✅ {len(tasks)} 个" if tasks else "❌ 空"))
        pv = next((t for t in tasks if acc._is_pageview(t)), None)
        if pv:
            r = acc.report_pageview(pv)
            verdict.append(("浏览埋点(写)", "✅ 放行" if r.get("ok")
                            else f"⛔ 被拦：{str(r.get('msg'))[:40]}"))
        tk = next((t for t in tasks if acc._is_trigger(t)), None)
        if tk:
            r = acc.report_trigger(tk)
            verdict.append(("点击埋点(写)", "✅ 放行" if r.get("ok")
                            else f"⛔ 被拦：{str(r.get('msg'))[:40]}"))
        log("")
        for name, res in verdict:
            log(f"[体检] {name:14s} {res}")
        blocked = any(("被拦" in v) or ("❌" in v) for _, v in verdict)
        log("")
        log("[体检] 结论：" + ("⛔ 当前指纹/环境被风控拦截 → 试 ELM_RESET_DEVICE=1 换设备，"
                            "或检查 Cookie 是否过期"
                            if blocked else
                            "✅ 全链路放行（写接口未被拦截），可以正常跑"))
        return 0 if not blocked else 1

    if "--dryrun" in argv:
        ElmAccount(*accounts[0]).run()
        log("\n[dryrun] 以上为请求构造结果，未发出任何真实请求")
        return 0

    if "--prime" in argv:
        # 只验一件事：这张 Cookie 能不能从 mtop 领到 _m_h5_tk（不发任何业务写请求）
        acc = ElmAccount(*accounts[0])
        log(f"[申领] 账号 {acc.remark}｜网关 {acc.gateway}")
        if acc.token:
            log(f"[申领] Cookie 自带 token：{acc.token[:10]}…")
        elif acc.prime_token():
            log(f"[申领] ✅ 领到 token：{acc.token[:10]}…（Cookie 现在是 {len(acc.cookie)} 字符）")
        else:
            log("[申领] ❌ 领不到 token，见上面三条排查方向")
            return 1
        try:
            hp = acc.homepage()
            log(f"[申领] 首页聚合：{'✅ 通过（Cookie 有效）' if hp else '❌ Cookie 换不到登录态'}")
        except Exception as exc:                                # noqa: BLE001
            log(f"[申领] 首页聚合异常：{str(exc)[:100]}")
        return 0

    if "--selftest" in argv:
        acc = ElmAccount(*accounts[0])
        log(f"[自检] {acc.remark} token={acc.token[:10]}…")
        if not acc.token and not acc.prime_token():
            log("[自检] ❌ 拿不到 _m_h5_tk，后面的请求都发不出去")
            return 1
        try:
            r = acc.parse_ret(acc.mtop(API["homepage"], "1.0", {
                "bizScene": BIZ_SCENE, "version": PAGE_VERSION,
                "latitude": acc.lat, "longitude": acc.lng,
                "cpnCodes": json.dumps(CPN_CODES, separators=(",", ":")),
            }))
            log(f"[自检] homepage ok={r['ok']} msg={str(r['msg'])[:80]}")
            log(f"[自检] 业务字段：{list((r['data'] or {}).keys())[:12]}")
            if not r["ok"]:
                log("[自检] 失败原因通常是：Cookie 过期 / _m_h5_tk 缺失 / 需要在同一网络环境重抓")
        except Exception as exc:                            # noqa: BLE001
            log(f"[自检] ❌ {exc}")
        return 0

    # ---- 每日一次锁：同一天重复执行（cron 配错 / 手动重跑）本身就是异常信号 ----
    today = datetime.now().strftime("%Y-%m-%d")
    state: dict = {}
    try:
        if STATE_FILE.is_file():
            state = json.loads(STATE_FILE.read_text(encoding="utf-8")) or {}
    except Exception:                                       # noqa: BLE001
        state = {}
    # 按账号维度的每日锁（2026-12-12 合并：原全局锁导致分批加号当天被整体跳过）
    done: dict = dict(state.get("done") or {})
    if not done and state.get("last_success_day"):          # 兼容旧结构
        for _a in (state.get("accounts") or []):
            done[_a] = state["last_success_day"]
    if ONCE_PER_DAY and not DRYRUN and os.environ.get("ELM_FORCE") != "1" and done:
        _before = len(accounts)
        accounts = [(r, c) for (r, c) in accounts if done.get(r) != today]
        _skip = _before - len(accounts)
        if _skip:
            log(f"⏭ 今日已跑过 {_skip} 个账号，本轮跳过；待跑 {len(accounts)} 个")
        if not accounts:
            log(f"⏭ 今日（{today}）所有账号均已执行，跳过以免重复请求；强制重跑请设 ELM_FORCE=1")
            return 0

    # 随机错峰启动（固定整点是最易被识别的特征）；ELM_OFFSET_MAX=0 关闭
    off_max = int(cfg("ELM_OFFSET_MAX", "900") or 0)
    if HUMAN and not DRYRUN and off_max > 0:
        wait = random.randint(0, off_max)
        log(f"⏳ 随机错峰启动：本次随机等待 {wait}s（约 {wait // 60} 分 {wait % 60} 秒）")
        log(f"   这是防风控用的正常行为，不是卡住；嫌慢可把环境变量 ELM_OFFSET_MAX 设为 0")
        left = wait
        while left > 0:                     # 分段等待 + 进度播报，避免青龙里看着像挂死
            step = min(30, left)
            time.sleep(step)
            left -= step
            if left:
                log(f"   ⏳ 错峰等待中…还剩 {left}s")
        if wait:
            log("▶ 错峰结束，开始执行")

    rows, ok_cnt = [], 0
    for i, (rmk, ck) in enumerate(accounts, 1):
        log(f"\n══════════ 账号 {i}/{len(accounts)}：{rmk} ══════════")
        if not ck:
            res = {"签到": ("❌ 取饿了么Cookie失败 " + AUTH_FAILS.get(rmk, "")).strip()}
        else:
            try:
                res = ElmAccount(rmk, ck).run()
                if str(res.get("签到", "")).startswith("✅") or str(res.get("任务", "")).startswith("✅"):
                    ok_cnt += 1
            except Exception as exc:                            # noqa: BLE001
                res = {"签到": f"❌ 异常 {exc}"}
        rows.append((rmk, res))
        if i < len(accounts):
            nap(8.0, 25.0)                                  # 账号间隔拉大：短时间同段请求最易被关联

    cost = int(time.time() - START_TS)
    keys = ["余额", "签到", "夺宝", "任务", "星饱饱", "兑换", "资产", "答题", "Cookie"]
    lines = [f"饿了么幸运星完成 {ok_cnt}/{len(accounts)}",
             f"耗时 {cost}s　{datetime.now():%Y-%m-%d %H:%M:%S}", ""]
    for rmk, res in rows:
        lines.append(f"【{rmk}】")
        lines.extend(f"  {k}：{res[k]}" for k in keys if res.get(k))
    # 逐账号记账：只有真正拿到签到/任务结果的账号才标记今日已完成
    for _rmk, _res in rows:
        if (str(_res.get("签到", "")).startswith("✅")
                or str(_res.get("任务", "")).startswith("✅")):
            done[_rmk] = today
    if ok_cnt:
        try:
            STATE_FILE.write_text(json.dumps(
                {**state, "last_success_day": today,
                 "last_success_at": datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
                 "accounts": [r for r, _ in rows],
                 "done": done}, ensure_ascii=False, indent=2),
                encoding="utf-8")
        except Exception:                                   # noqa: BLE001
            pass
    send_notify("\n".join(lines), html=build_html(rows, ok_cnt, len(accounts), cost))
    failed = any(str(v).startswith(("❌", "⛔"))
                 for _, _res in rows for v in _res.values())
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())

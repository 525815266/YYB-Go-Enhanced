# scripts/ — 青龙脚本库

经 YYB 多账号适配的 Python / Node 脚本。文件名保持原样（含中文名），只调整文件头部，这样同步上游和 fork 不会冲突。

## 文件分类

| 类别 | 识别方式 | 订阅时 |
| --- | --- | --- |
| 任务脚本（193） | 有 `__main__` 或顶层执行入口 | 创建任务 |
| 公共模块（3） | 被其他脚本 import / require，自身无入口：`yyb_compat.py`、`yyb_account_guard.py`、`yyb-account-guard.js` | 进黑名单和依赖：拉取，不建任务 |
| 工具（4） | `channel_oauth_probe.py`、`inspect_channel_artifacts.py`、`ldplayer_channel_probe.py`、`ldplayer_sdk_control.py` | 黑名单：不拉取 |
| 测试（12） | `test_*.py` | 黑名单：不拉取 |

新增非任务文件时同步更新订阅命令的黑名单。

## 头部规范（任务脚本）

```python
#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# name: 拼多多果园
# cron: 50 7 * * *
# new Env('拼多多果园');
```

JS 用 `//` 注释，三行相同。规则来自青龙订阅源码 `cli/src/internal/subscription/subscriptionRunner.ts`：

- 任务名取文件里第一个 `new Env('...')`。`// name:` 青龙不认（回退正则只允许 `#`），所以 JS 必须有 `new Env` 行。
- 定时取文件里第一个 `cron:`，整行只能是 5 段表达式，不能带尾注释；没有就随机时间。
- `# name:` / `# cron:` 同时是 `tools/yyb-scriptctl.sh install` 读的元数据（前 40 行、ASCII 冒号）。
- 公共模块、工具、测试不写 `cron` 和 `new Env`。

## 执行时间

- 新增定时由文件名哈希落在 06:05–22:55，同一小时 ±2 分钟内不排第二个任务，重跑结果不变。
- 已有 `cron` 不改；需要特定时间的脚本（如 `laichong_points.py`）单独指定。
- 避开整点；多小时任务用非等差列表（`6,13,21`），青龙会把等差列表压成 node-cron 不认的写法。

## 一键订阅

```bash
ql repo 'https://github.com/525815266/YYB-Go-Enhanced.git' '^scripts/' \
  '^scripts/(test_|inspect_|ldplayer_sdk_control|[a-z_]*_probe\.py|yyb_compat|yyb_account_guard|yyb-account-guard)' \
  '^scripts/(yyb_compat|yyb_account_guard|yyb-account-guard)' 'main' 'py js'
```

参数顺序：链接、白名单、黑名单、依赖文件、分支、文件后缀，与面板「订阅管理」的字段一一对应；面板里不带引号。完整说明在 `README.md` 的「一键订阅」一节。

## 取码与验证

- 账号来自 `YYB_SERVER`，取码走 `/wxapp/getCode`；不伪造微信手机号授权或加密字段。
- 改完头部逐个跑 `python3 -m py_compile 脚本名.py`、`node --check 脚本名.js`。语法通过、取码成功都不代表业务可用，没实测的在 `README.md` 写明“未验证”。

# 配置与账号安全

本文集中说明 YYB Go Enhanced 的运行配置、网页登录与数据安全。基础部署步骤见[根 README](../README.md)。

## 配置方式

Docker Compose 部署推荐复制 `.env.example` 为 `.env`，再修改需要的变量：

```bash
cp .env.example .env
docker compose pull yyb-go
docker compose up -d --no-build
```

首次安装还需要初始化数据目录权限和面板网络，完整步骤见 [Docker 部署说明](docker-deployment.md)。已有配置请保留，不要重新复制示例覆盖它。

原生二进制从 v0.2.25 起自动读取 `.env`，Windows、Linux、macOS 使用相同规则：

1. 使用 `-env-file 路径` 时只读取指定文件；相对路径按启动时的工作目录解析，文件不存在或格式错误会停止启动。
2. 未指定时，先查找程序所在目录的 `.env`，没有才读取当前工作目录的 `.env`，两份文件不会合并；都不存在则沿用进程环境和默认值。
3. 配置优先级为 **显式命令行参数 > 已有进程环境变量 > 所选 `.env` > 默认值**。进程中已设置为空的变量也不会被文件覆盖。

Windows 可把 `.env.example` 复制为程序旁的 `.env`，注意开启文件扩展名显示，避免保存成 `.env.txt`。使用 UTF-8 编码（支持 BOM 和 CRLF）；密码含 `#`、`$` 等字符时用单引号包裹。最小本机配置示例：

```dotenv
YYB_BIND_ADDRESS=127.0.0.1
YYB_PORT=8000
YYB_AUTH_DRIVER=sqlite
YYB_ADMIN_USER=admin
YYB_ADMIN_PASSWORD='请替换为强密码'
YYB_KEEPALIVE_INTERVAL=2m
YYB_KEEPALIVE_AHEAD=4m
```

```powershell
# PowerShell：也可选用其他文件，-port 显式覆盖文件中的 YYB_PORT
.\yyb-go-windows-amd64.exe -env-file .\production.env -port 8001
```

`YYB_BIND_ADDRESS`、`YYB_PORT`、`YYB_KEEPALIVE_INTERVAL`、`YYB_KEEPALIVE_AHEAD` 分别对应 `-host`、`-port`、`-keepalive-interval`、`-keepalive-ahead`；其余已有环境变量配置也支持从文件读取。监听 `0.0.0.0` 才允许从其他设备访问，请同时配置登录与协议鉴权。

Magisk 继续优先使用模块配置。Docker Compose 的 `.env` 用于 Compose 变量替换，仅写入该文件不代表任意变量都会传入容器，请核对服务的 `environment`/`env_file`。配置只在服务启动时读取，修改后需要重启；Docker 配置变化通常需要重新创建容器。

## Web 用户数据库

网页登录、用户、角色和会话默认保存在 SQLite：

```dotenv
YYB_AUTH_DRIVER=sqlite
YYB_AUTH_DSN=
```

默认文件为 `resource/db/auth.db`。微信账号、协议会话、代理和账号配置使用独立的协议 SQLite 数据库；切换 Web 用户数据库不会迁移或覆盖这些数据。

需要复用 MySQL 时：

```dotenv
YYB_AUTH_DRIVER=mysql
YYB_AUTH_DSN=yyb_go:数据库密码@tcp(mysql:3306)/yyb_go?charset=utf8mb4&parseTime=true&loc=UTC
```

MySQL 必须已创建目标数据库，且服务进程能够访问该地址。旧变量 `YYB_AUTH_MYSQL_DSN` 继续兼容；仅设置旧变量时会自动选择 MySQL。`YYB_AUTH_DRIVER=none` 会关闭网页登录，只适合受保护的本机调试环境。

## 管理员与普通用户

可在首次启动前预设管理员：

```dotenv
YYB_ADMIN_USER=admin
YYB_ADMIN_PASSWORD=请替换为强密码
```

未预设管理员时，第一个完成注册的用户自动成为管理员，之后注册的用户默认为普通用户。

- 普通用户可以管理本人微信账号、代理、授权链接、推送和账号级脚本任务。
- 管理员可以管理全部账号、用户、面板连接、全量同步和系统维护。
- 修改密码会注销该用户的其他会话；管理员重置密码或停用用户会注销其全部会话。
- 管理员可在控制台关闭公开注册。

### 忘记管理员密码（v0.2.32 起）

如果也忘记了用户名，在支持 `-list-admin-users` 的版本中，可把下列命令的 `-reset-admin-password admin` 换成 `-list-admin-users`，其余部署参数保持不变。该命令只在部署机终端查询已启用的管理员用户名，不修改账号或会话；请不要把输出公开到 issue。

在部署机器的终端执行本地恢复命令，最后的 `admin` 替换为**实际管理员用户名**。按提示输入两次新密码（不回显，10–72 字节）；成功后命令退出，不启动另一份 Web 服务，也不执行保活或面板同步。

Docker（容器名按实际修改）：

```bash
docker exec -it yyb-go /app/yyb-go -resource-root /app/resource -reset-admin-password admin
```

Windows（在平时启动程序的目录执行）：

```powershell
.\yyb-go-windows-amd64.exe -reset-admin-password admin
# 使用自定义配置和数据目录时，应与日常启动参数一致：
.\yyb-go-windows-amd64.exe -env-file .\production.env -resource-root D:\YYB\resource -reset-admin-password admin
```

Linux / macOS：

```bash
./yyb-go-linux-amd64 -resource-root ./resource -reset-admin-password admin
```

命令与服务共用 `.env`、`YYB_AUTH_DRIVER`、`YYB_AUTH_DSN` 和旧 MySQL 变量的选择规则；Docker 会读取容器的现有环境变量。自定义配置、SQLite 路径或 MySQL 连接必须与服务保持一致；不会因为忘记密码而自动切换数据库。SQLite 文件不存在会直接报错，不创建空库。Magisk 请在 root 终端先加载 `/data/adb/yyb-go/config.conf` 并导出其中的 `YYB_AUTH_DRIVER`、`YYB_AUTH_DSN`、`YYB_AUTH_MYSQL_DSN`，再使用模块内的 `bin/yyb-go`，指定 `-resource-root /data/adb/yyb-go/resource`；不要重新运行 `service.sh` 代替恢复命令。

仅重置指定的、已启用的管理员密码，并在同一事务内注销该用户的全部旧会话；普通用户、其他管理员、账号归属、微信凭据、代理和面板设置保留。不自动创建用户、提升普通用户权限或启用已停用用户。自动化时也可从标准输入提供一行密码；推荐交互输入，避免把密码写进命令历史、截图或日志。

`YYB_ADMIN_USER` / `YYB_ADMIN_PASSWORD` **仅初始化空用户库**，修改它们不会覆盖已有密码。不要删除 `auth.db` 来重置密码，也不要以关闭网页登录作为恢复办法。该能力仅在持有部署机器终端权限时可用，没有免鉴权的 Web 重置接口。

## Cookie 与 HTTPS

局域网 HTTP 部署保持：

```dotenv
YYB_COOKIE_SECURE=false
```

通过 HTTPS 反向代理提供服务时改为：

```dotenv
YYB_COOKIE_SECURE=true
```

开启后浏览器只会通过 HTTPS 发送登录 Cookie。若直接使用 HTTP 却设置为 `true`，会表现为登录后立即回到登录页。

## 服务监听

```dotenv
YYB_BIND_ADDRESS=0.0.0.0
YYB_PORT=8000
```

`0.0.0.0` 会监听所有网卡。只需本机访问时可改为 `127.0.0.1`；需要让另一台青龙服务器访问时，应监听局域网地址并通过防火墙限制来源，不要直接暴露到公网。

## 接口与集成令牌

### 协议接口令牌

`YYB_PROTOCOL_TOKEN` 用于保护 `/wx/*` 与 `/wxapp/*` 自动化接口：

```dotenv
YYB_PROTOCOL_TOKEN=请生成随机长字符串
```

启用后，调用方必须携带：

```http
Authorization: Bearer <token>
```

控制台「接口测试」在「协议令牌」输入框填写；接口文档使用 `Authorize → ProtocolBearer`（只填令牌，不带 `Bearer`）。这两个入口从 v0.2.35 起提供。控制台输入只在当前页面使用，不保存，刷新后需重新填写；服务器不会把已配置的令牌回传给页面。网页登录与协议令牌分别校验。

未设置时保留旧版兼容行为，因此更应把接口限制在可信内网、VPN 或受控反向代理后。

v0.3.18 起，`/openapi.json`、`/docs` 和 Swagger 页面资源仅在网页登录后可访问。未登录、会话失效，或未启用网页登录时返回 404。使用反代或 CDN 的部署，应清除旧版本文档缓存并保留登录 Cookie 与 `Cache-Control: no-store`。协议接口仍单独校验协议令牌。排查异常请求时，访问日志记录路由模板与 HTTP 状态，反代部署请结合反代日志确认来源。

### 控制面集成令牌

`YYB_INTEGRATION_TOKEN` 用于可信控制面调用集成接口，与网页登录密码、面板 Client Secret 和协议接口令牌不是同一种凭据：

```dotenv
YYB_INTEGRATION_TOKEN=请生成另一条随机长字符串
```

不要在脚本、截图、Issue 或公开日志中提交这些令牌。

## 授权链接加密密钥

```dotenv
YYB_ACCOUNT_LINK_KEY=请生成随机长字符串
```

该密钥用于加密保存授权短链接的历史 URL。生产环境应显式设置，并在升级、迁移和恢复时保持不变。更换密钥后，旧记录可能无法解密。

## 面板变量名、对外服务地址与账号引用方式

默认以变量名 `YYB_SERVER` 和数字账号 ID 同步到自动化面板。如需要将变量名修改为自定义的环境变量，或使脚本访问反代域名/指定公网端口而非容器内网地址，可通过环境变量预设默认值，或在控制台 **「面板连接设置」** 中在线修改并即时热生效（写入 SQLite `app_settings`，清空保存可恢复环境变量默认值）：

```dotenv
YYB_QINGLONG_SERVER=1.2.3.4:8001       # 对外服务地址，兼容别名 YYB_QINGLONG_SERVER_FORMAT，默认 yyb-go:8000
YYB_QINGLONG_SERVER_ENV=YYB_SERVER_PROD # 自定义面板环境变量名，默认 YYB_SERVER
```

如果账号可能删除或重排，也可将引用标识改为稳定的 OpenID：

```dotenv
YYB_QINGLONG_REF_MODE=openid
```

可选值为 `id` 或 `openid`。旧变量 `YYB_ACCOUNT_REF_MODE` 继续兼容。切换变量名或对外地址后，已通过「账号运行管理」托管的定时任务会自动刷新；全量/单账号同步与删除清理也会统一操作当前配置的变量名。切换引用方式（`id` / `openid`）后应在控制台重新同步一次全量变量。

## 本机微信快速授权

该能力默认关闭：

```dotenv
YYB_ENABLE_PC_LOGIN=false
```

设为 `true` 仅显示实验性的快速登录入口。选中快速登录后，浏览器尝试连接 `https://localhost.weixin.qq.com`。电脑微信确认与 YYB 保存账号是两个步骤，只有服务端成功换票并保存账号才算完成。

限制如下：

- 本机微信必须已登录且未锁定。
- 浏览器和企业安全策略必须允许访问微信本地服务。
- 检测失败时可手动切换到扫码登录。浏览器读不到本机微信状态不代表微信已退出登录。
- 应用宝扫码和快速登录共用授权回调。若上游拒绝回调或未返回必要 Cookie，接口返回 422，`data.retryable=false`。此时切换登录方式不能保证解决问题，不要反复提交原授权。
- [微信网站应用登录](https://developers.weixin.qq.com/doc/oplatform/Website_App/WeChat_Login/Wechat_Login.html)的快速登录结果返回到审核登记的应用回调地址。仅打开官方登录页面不会把应用宝的登录结果传给本服务。
- 该流程仍需要用户确认，不提供无交互的静默登录。

## 订阅心跳配置（v0.3.23 起）

应用宝与手游助手渠道为每个账号维护独立的设备标识及后台订阅心跳连接，开箱可用，无需额外手工配置设备标识。可通过以下参数或管理员设置页「运行参数」调整心跳周期与超时（越界值自动夹到允许范围）：

```dotenv
# 订阅心跳间隔，默认 300s，允许 10s~300s
YYB_APPSTORE_PING_INTERVAL=300s
# 心跳响应超时，默认 15s，允许 3s~120s
YYB_APPSTORE_PING_TIMEOUT=15s
# 可选：显式指定自有设备的 qimei36（36 位十六进制）与配套标识覆盖
# YYB_APPSTORE_QIMEI36=
# YYB_APPSTORE_CLIENT_ID=
# YYB_APPSTORE_QIMEI_UUID42=
# YYB_APPSTORE_QIMEI_FINGERPRINT=
# YYB_APPSTORE_QIMEI_H38=
# YYB_APPSTORE_QIMEI_Q36=
```

> 当 `YYB_APPSTORE_QIMEI36` 填错格式时，服务端会记录一次告警日志并忽略该覆盖值。

## DNS 污染与广告过滤回退（DoH）

部分路由器/NAS 上的 AdGuard Home 或广告过滤规则会拦截腾讯灯塔/设备指纹域名（例如 AdGuard SDNS Filter 中的 `||snowflake.qq.com^`）以及 QQ 浏览器换票域名 `kde.qq.com`，把域名解析成 `0.0.0.0`、`0.0.0.1` 或 `::`，导致应用宝扫码在生成二维码前报错：

```text
签发应用宝设备身份失败: 签发应用宝设备 qimei36 失败: Post "https://snowflake.qq.com/ola/v2": dial tcp 0.0.0.0:443: connect: connection refused
```

服务默认开启 DoH 回退（覆盖 `qimei36` 签发客户端以及直连 `NewHTTPTransport` / `NewLoginBufferClient`）：

- 优先使用系统/本地 DNS（尊重 `YYB_DNS_SERVERS` 与 `/etc/hosts`），正常解析结果直接直连，不额外发起 DoH 请求；
- 当本地 DNS 查询失败、返回 `0.0.0.0/8`（含 `0.0.0.0`、`0.0.0.1`）、`::`、`198.18.0.0/15`（fake-IP）等不可用地址，或直连系统返回的 IP 失败时，自动通过 HTTPS DoH（默认阿里 DNS `https://dns.alidns.com/resolve`、腾讯 DNSPod `https://doh.pub/dns-query`）查询真实 IPv4 并直连；
- 直连时 TLS SNI、证书域名校验与 HTTP `Host` 仍保持原域名不变；配置了账号代理或 `HTTPS_PROXY` 时不会绕过代理直连目标站（只回退解析代理服务器自身地址）；
- 回退发生时日志记录一次（按域名每小时去重）`yyb-doh: <域名> 本地 DNS 异常...已通过 DoH 回退解析...`。

```dotenv
# 默认 on；设为 off/0/false/no 可关闭 DoH 回退恢复纯系统 DNS 行为
YYB_DOH_FALLBACK=on
# 可选：自定义 DoH JSON 端点（需支持 ?name=<域名>&type=A 并返回 application/dns-json）
# YYB_DOH_ENDPOINTS=https://dns.alidns.com/resolve,https://doh.pub/dns-query
```

如果希望在路由器层面根治（同时让局域网其他设备访问这些域名不被误伤），可在路由器 AdGuard Home 的「过滤器 → 自定义规则」中加入白名单规则并清除 DNS 缓存：

```text
@@||snowflake.qq.com^
@@||kde.qq.com^
```

## 对外接口跨域配置（#213）

默认关闭跨域（保持同源策略）。如需在第三方前端网页（如 Vue）中直接调用 `/wx/*`、`/wxapp/*`、`/health` 等对外接口，可通过以下环境变量按需开启：

```dotenv
# 允许的 Origin（逗号分隔），例如 https://app.example.com,http://localhost:5173；或设为 * 放行全部来源
YYB_CORS_ALLOW_ORIGINS=
```

安全边界说明：该开关**仅**作用于 `/wx/*`、`/wxapp/*`、`/health`、`/healthz`（并在令牌校验前响应 `OPTIONS` 预检请求），不会为 Web 控制台管理接口（如 `/accounts`、`/api/*`、`/settings`）添加 CORS 响应头。建议在公网或跨站点使用时配合 `YYB_PROTOCOL_TOKEN` 并填写明确的 Origin 白名单，而非通配符 `*`。

## 协议设备标识（v0.2.58 起）

```dotenv
YYB_DEVICE_IDENTITY=stable
```

默认 `stable`：每个账号固定一套设备，ManualAuth 的 AppDeviceId 和每个取码 / 取号 / 转发请求携带的设备地址都保持不变，与官方客户端持久保存设备的做法一致。设备由实例首次启动时生成并保存在 `app_settings` 的随机种子与账号 OpenID 派生，重启、缓存重建、重新扫码都不变；不同账号、不同部署之间互不相同。旧版每次握手和每个请求都换新的随机设备。

改为 `random` 可完全恢复旧行为。其他值会在启动时报错。已有协议会话不会因升级重新握手，下一次握手才使用固定设备；会话自带的原生 AutoAuth 仍使用建立时的设备。这是贴近官方行为、降低“同一账号频繁出现新设备”的调整，不能保证上游不再拒绝授权。

## 掉线通知（v0.2.58 起）

账号因授权被拒变为“需重新扫码”或“需补授权”时，推送掉线提醒。手动标记失效不推送。开启熔断后，**会话层**熔断会另外推送“小程序协议异常”，不会占用后续掉线提醒；单个目标熔断不推送。

三类提醒按接收目标分别在进程内去重。掉线提醒按本次授权计一次；协议异常和续期异常各按连续的一轮故障计一次。协议冷却结束、H5 或取号成功不算小程序恢复；小程序取码成功后再发生会话熔断，可以再次提醒。只有收到成功响应才记为已送达；失败的目标在本轮超时预算内最多重试一次，之后再次发生对应状态变化时仍可补发。重新扫码或服务重启后重新计数。没有配置渠道时不消耗提醒机会。

```dotenv
YYB_NOTIFY_CHANNEL=pushplus
YYB_NOTIFY_TOKEN=你的 token
YYB_NOTIFY_TOPIC=
YYB_NOTIFY_ACCOUNT_PUSH=true
```

- `YYB_NOTIFY_CHANNEL`：`serverchan`（Server酱，支持 Server酱³ 的 `sctp` 开头 SendKey）、`pushplus`、`qywx`（企业微信群机器人 key）或 `webhook`（通用 `http://` / `https://` Webhook 地址）；留空关闭管理员渠道。设置了渠道却没有 token（或 `webhook` URL 格式无效）、或渠道名无效时启动报错。
- `YYB_NOTIFY_TOPIC`：仅 PushPlus 群组编码使用。
- `YYB_NOTIFY_ACCOUNT_PUSH`：默认 `true`，账号已在面板配置脚本推送渠道时，也推送到该账号自己的渠道，多用户部署可以通知到账号主人；设为 `false` 只推送到管理员渠道。令牌仍保存在面板环境变量中，仅在发送时读取。`/runs` 账号独立推送同样支持 `webhook`：地址保存在账号专属 `YYB_RUN_ACCOUNT_<id>_WEBHOOK_URL` 环境变量中，并向托管任务导出 `WEBHOOK_URL`、`WEBHOOK_METHOD='POST'`、`WEBHOOK_CONTENT_TYPE='application/json'`、`WEBHOOK_BODY='{"title":"$title","content":"$content"}'`；通过 `webhook` 发送掉线通知时以 JSON POST 提交 `{"title", "content", "text"}` 并接受 `2xx` 响应（若响应 JSON 包含非 `0` 的 `errcode`/`errno` 或非 `0`/`200` 的 `code` 仍视为拒收）。

推送内容只含账号编号、备注 / 昵称、渠道、状态、时间和数字诊断码，不含 OpenID、凭据或 token。发送是异步的，不阻塞续期和协议请求；掉线提醒结果记录为 `account.notified` / `account.notify_failed`，协议异常提醒为 `protocol.notified` / `protocol.notify_failed`。

从首次后台续期失败起满 30 分钟后，若后台再次失败，推送一次“后台续期异常”提醒（标题 `YYB Go 后台续期异常`），结果记录为 `renewal.notified` / `renewal.notify_failed`。它不判定授权失效。后台、手动或按需刷新成功保存新的凭据或续期计划后结束本轮告警，即使随后获取业务票据失败。仅确认原凭据、跳过检查不算恢复；手动刷新失败不触发该提醒。

## 强制 IPv4 拨号（v0.3.15 起）

```dotenv
YYB_FORCE_IPV4=false
```

默认关闭（沿用系统 `tcp` 双栈协商）。在仅配置私有 IPv6 或 NAT64 网络不稳定的容器/云手机环境中，可将 `YYB_FORCE_IPV4` 设为 `true`（或 `1`、`yes`、`on`），使直连协议拨号（TCP / 代理握手底层拨号）、扫码/OAuth 直连 HTTP 客户端及动态代理提取优先使用 IPv4（`tcp4`）；目标主机为显式 IPv6 字面量时保持双栈拨号不受影响。

## 取码熔断（v0.2.59 起）

```dotenv
YYB_CIRCUIT_BREAKER=on
```

默认 `on`。熔断只控制流量，从不修改账号状态、清空凭据或触发续期；被熔断的请求立即返回 HTTP `429`（带 `Retry-After` 和 `data.circuit_open`），不再发往上游，与上游 `502`、重扫 `409` 区分，脚本应据此退避。

- **目标层：** 同一账号 + AppID + 请求类型（取码 / 取号 / operateWxData）在 30 分钟内连续 2 次被应用层 `-14` 拒绝，或连续 3 次返回空 code，暂停该目标 10 分钟。取号 / operateWxData 被拒不会拦住同 AppID 的取码（v0.2.60 起）。
- **会话层：** 同一账号 5 分钟内有 3 个不同 AppID 的取码被 `-14` 拒绝，暂停该账号全部业务请求 15 分钟。
- 电脑管家取码同时出现应用层 `-14`、`ManualAuth -10`、电脑管家票据拒绝 `6` 时，也按该 AppID 的一次拒绝统计。单独的票据错误、网络超时不算这个组合。不据此认定账号掉线，也不额外探测或刷新授权。
- 换票或刷新凭据后实际重试的请求，只用最后一次业务结果计数。首次错误仍可用于诊断，不重复计数；已被替换的授权不参与新授权的统计。
- `/accounts` 与 `/integration/accounts` 默认每组仍返回一个主 ID，`status` 取可见成员中的最佳状态。有告警时，`fleet_warnings` 列出相应成员的 `id`、`scan_product` 及告警字段，不表示整组失效。这个 ID 仅用于定位渠道，协议请求仍使用主 ID。
- 独立账号或 `?include_members=1` 的逐渠道记录直接返回告警字段：`protocol_health: degraded` 表示“协议异常”，`unverified` 表示冷却已结束、等待实际小程序取码验证；`renewal_health: failing` 表示后台 OAuth 或 native 会话续期失败且尚未恢复。两类告警可同时显示，控制台只计入一次“待确认”。已失效或需补授权的渠道以授权状态为准。字段缺省不保证在线。
- 电脑管家的“下次续期”是本地计划。首次收到小于 15 天的正间隔，1 分钟后可检查；连续收到短间隔时按最新间隔的一半安排，最短 5 分钟。间隔达到 15 天时仍取一半，未知间隔按一天安排。实际执行取决于后台检查周期，不能据此推断服务端有效期。
- 小程序取码成功清空该账号的会话层和对应目标。H5、取号或其他操作成功只清除各自目标，不证明小程序取码已恢复。重新扫码、手动置失效也会清空。控制台每 15 秒读取列表更新状态，不会为了验证状态主动取码。
- 记录：运行日志 `protocol.circuit_open` / `protocol.circuit_deferred`，v0.2.60 起事件带 `app_id` 与请求类型。
- v0.2.95 起，管理员可在「个人设置 → 协议熔断总控」保存总开关；首页「调用配置」可保存当前渠道账号的开关。**全局关闭覆盖所有账号，全局开启时按账号开关执行**，账号未设置默认开启。多渠道同微信的账号各自保存，切换渠道账号后分别设置。
- 总控尚未保存时以 `YYB_CIRCUIT_BREAKER` 为默认，保存后 SQLite 中的总控优先于环境变量；重启后保留。开关修改清除相应冷却计数，下次请求生效，不取消已经发出的上游请求。删除账号会清理设置，压缩 ID 会同步迁移，授权合并保留目标账号设置。
- 管理 API：`GET/PUT /api/circuit-settings`（管理员），`GET/PUT /accounts/circuit-settings?ref=<账号引用>`（仅可见账号），PUT 为 `{"enabled":true}` 或 `{"enabled":false}`。响应含 `global_enabled`、`account_enabled`、`effective`；仅使用网页登录管理权限，协议令牌不能修改。
- 关闭熔断不关闭独立限速、AppID 黑白名单／动态名单、登录预算或授权失效处理；仍可能收到 `pacing` 的 429 或上游拒绝。它不触发刷新，不延长授权寿命。阈值保持编译期默认值。详见[取码熔断与触发规律](code-circuit-breaker-20261101.md)。

## 登录预算与取码限速（v0.2.61 起）

```dotenv
YYB_LOGIN_BUDGET=3
YYB_LOGIN_WINDOW=10m
```

同一账号因业务请求触发的 OAuth 层调用（新的登录票据、ManualAuth 恢复、强制刷新）在 `YYB_LOGIN_WINDOW` 内最多 `YYB_LOGIN_BUDGET` 次（默认 10 分钟 3 次）。用完后，本来要重新登录的请求保持它自己的错误（取码是原来的 `-14`），不再向上游登录，也不登记该 AppID 的退避，缓存会话也不作废；窗口滑过后同一 AppID 仍可修复。后台续期和面板手动刷新不受限。`off` 或 `0` 关闭。拒绝只汇总成 `protocol.login_limited` 事件。依据和验证方法见[任务高峰、重新登录与登录预算](code-pacing-20261102.md)。

取码限速默认开启：

```dotenv
YYB_CODE_MIN_GAP=3s
YYB_CODE_MAX_WAIT=20s
```

同一账号向上游发出的取码 / 取号 / operateWxData 请求至少相隔 `YYB_CODE_MIN_GAP`，槽距现在超过 `YYB_CODE_MAX_WAIT` 的请求立即返回 HTTP `429`（带 `Retry-After`，`data.circuit_open` 为 `pacing`），不访问上游，也不修改账号状态；`0` 或 `off` 关闭。熔断和登录预算只统计失败与 OAuth 层调用，一个全部成功的突发它们拦不住，限速补的就是这个缺口。依据和限制见[任务高峰、重新登录与登录预算](code-pacing-20261102.md)。

不重启就要调整时，在数据库目录（Compose 默认 `data/db`）放一个 `tuning.json`，一秒内生效：

```json
{"login_budget": 3, "login_window_ms": 600000, "code_min_gap_ms": 3000, "code_max_wait_ms": 20000, "fresh_session_window_ms": 120000}
```

缺少的键沿用上面的配置值，文件无法解析时保留上一次有效设置，删除文件恢复配置值。

## 刚成功后的 `-14` 保护（v0.2.65 起可调）

```dotenv
YYB_FRESH_SESSION_WINDOW=2m
```

同一账号的会话刚取到过 code 后的这段时间内，单个 AppID 的 `-14` 被当成该 AppID 自己的拒绝，不再取新票据重新登录（v0.2.60 起，之前写死为 2 分钟）。默认 `2m`，行为不变；`off` 或 `0` 关闭；也可以写成其他时长。`tuning.json` 的 `fresh_session_window_ms` 不重启生效（`0` 关闭，上限 1 小时）。

什么时候需要动它：脚本在同一账号上批量取不同 AppID 的 code，而这个账号的会话用一次就要重新登录才能换下一个 AppID 时，这个保护会把本来能修好的 `-14` 放弃，随后会话熔断（3 个不同 AppID 的 `-14` 暂停整号 15 分钟）又把这些 `-14` 当成整个会话被拒。实验室里同样的 40 个 AppID，默认只拿到 1 个，关闭后拿到 40 个。要接近这个取码量，还要同时放开 `YYB_LOGIN_BUDGET` 和 `YYB_CODE_MIN_GAP`；熔断可以保持开启。代价是本机不再替你限制密集登录，而密集登录是否会让授权被吊销目前没有答案，所以默认值没有改。数据、限制和复现方式见[取码量对照实验](dense-batch-lab-20261103.md)。

## 取码 AppID 保护

v0.2.63 起，取码请求带着已知的网站应用 AppID（腾讯电脑管家 `wx5cd60c5d4817a188`、京东网页登录护照 `wx2f5d8f9715c59d10`）时，服务端直接返回 `403`，请求不发往上游。依据见[网站应用 AppID 取码与授权失效](website-appid-getcode-20261103.md)。

```dotenv
YYB_CODE_ALLOW_APPIDS=
YYB_CODE_DENY_APPIDS=
```

两项都是逗号或空格分隔的 AppID 列表，大小写不敏感。`YYB_CODE_ALLOW_APPIDS` 放行指定 AppID，优先级最高；`YYB_CODE_DENY_APPIDS` 在内置名单之外追加自己的禁用名单。被拒绝的请求不占限速槽位、不进熔断计数，日志里记为 `protocol.appid_denied`。只影响取码请求，取号和 operateWxData 不受影响。

## 数据目录与备份

Compose 默认持久化：

```text
data/db
data/avatars
data/qr
```

升级前至少备份 `data/db`；使用外部 MySQL 时还要单独备份对应数据库。不要把以下内容提交到 Git：

- `.env` 与数据库文件；
- OpenID、微信登录凭据和协议会话；
- 代理提取 URL、账号密码及白名单密钥；
- 面板 Client Secret、API Token 和授权链接密钥。

镜像或二进制回滚不等于数据库回滚。跨版本恢复时，应同时核对程序版本和数据备份时间。

## 运行参数面板（v0.2.78）

管理员可在「个人设置 → 运行参数」调整「单账号单小程序取码上限」。默认每个账号与 AppID 的组合在滚动 10 分钟内最多取码 10 次。上限可设为 0–1000，填 `0` 关闭这项次数限制。设置写入数据库，即时生效，重启后保留。触发时返回 `429`、`Retry-After` 和 `data.code_burst_limited: true`。协议错误熔断与取码最小间隔各自独立执行。

取码限速、登录预算、新鲜会话窗口与动态黑名单开关/阈值可以在面板「个人设置 → 运行参数」（管理员）在线调整，也可以继续用环境变量或数据库旁的 `tuning.json`。三者的优先级：`tuning.json`（面板保存即写它，1 秒内生效并保留到重启之后）> 环境变量默认值；「恢复 env 默认」按钮删除 tuning 文件。动态黑名单的热开关与阈值不写入 tuning 文件，重启后回到 env 配置。仍需环境变量/重启的配置（密钥、鉴权数据库、监听地址、通知渠道等）不在面板范围内。

公众号 H5 授权另提供两个可在「个人设置 → 运行参数」在线开关并持久化到 SQLite 的选项（默认均为 `true`）：

- `YYB_H5_A8KEY_FALLBACK`：当 `1254` `oauth_authorize` 返回 `-12028` 时是否自动回退到 `5112` A8Key 网页确认（网页确认已统一复用账号代理与 Windows 微信 UA）；关闭后仅走 `1254`。
- `YYB_H5_PREFER_NON_APPSTORE`：多渠道编队存在其他可用渠道成员（如 `pcmgr`、`gameassist`、`qbbrowser`）时，H5 授权是否优先分流至非应用宝成员以减少对应用宝主号的影响。

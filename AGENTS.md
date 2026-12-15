# AGENTS.md — YYB Go Enhanced

## 仓库定位

自托管的 YYB 协议服务与微信账号管理控制台：扫码添加微信账号、后台续期保活，向青龙等面板脚本提供 `wx.login` code 等兼容接口（`/wx/*`、`/wxapp/*`）。基于 [SuperNaiBA/YYB_GO](https://github.com/SuperNaiBA/YYB_GO) 增强，产品约束见 `PRODUCT.md`。

## 技术栈

- Go 1.23（module `yyb_go`，Gin，SQLite / MySQL）；控制台模板与静态资源在 `resource/`，嵌入二进制发布。
- `scripts/` 是 Python / Node 青龙脚本库；`tests/` 含 Python unittest 与 Playwright 浏览器测试。

## 常用命令

来源：`Dockerfile`、`.github/workflows/`、`docs/release-builds.md`。

- 测试：`go test ./...`（Docker 构建与 Release 工作流都会跑）
- 并发子集：`go test -race ./internal/httpapi -run 'Circuit|Breaker|Fleet|MultiLink|LDPlayer|AppID' -count=1`
- 静态检查：`go vet ./...`
- Python 单测：`python3 -m unittest tests.test_release_notes -v`、`python3 -m unittest tests.test_pdd_h5_script tests.test_website_appid_scripts`
- Magisk 启动脚本回归：`bash ./tests/magisk-protocol-token.sh`
- 本地构建并运行：`go build -o yyb-go ./cmd/yyb-go && ./yyb-go -resource-root ./resource`（默认监听 `127.0.0.1:8000`）
- 多平台打包：`bash ./scripts/build-release.sh [linux-amd64|…]`；Magisk：`VERSION=x.y.z VERSION_CODE=… bash ./scripts/build-magisk.sh arm64`（产物在 `dist/`）
- 容器：`docker compose up -d --build`（构建阶段执行 `go test ./...`）

## 目录

| 路径 | 作用 |
| --- | --- |
| `cmd/yyb-go` | 服务入口：命令行参数、环境变量、本地管理员命令 |
| `cmd/protocol-lab` | 仅本机使用的协议实验，不进生产构建 |
| `internal/protocol` | ILink / MMTLS 协议、AutoAuth 续期、登录预算 |
| `internal/httpapi` | HTTP 接口、控制台 API、熔断、编队、面板同步 |
| `internal/store`、`internal/auth` | 账号与凭据存储；Web 用户与权限 |
| `internal/pcmgr` `gameassist` `qbbrowser` `ldplayer` `qr` `oauth` | 各扫码 / 授权渠道 |
| `internal/proxysource` `eventlog` `version` | 代理来源、运行事件日志、构建信息 |
| `resource/` | 内嵌的控制台模板与静态资源 |
| `scripts/` | 青龙脚本库 — 进入后先读 `scripts/AGENTS.md` |
| `extensions/qbbrowser-token` | QQ 浏览器伴生扩展 |
| `packaging/` | Magisk 模块、宿主机维护执行器 |
| `docs/` | 文档与调查记录，索引见 `docs/README.md` |

## 文档

配置 `docs/configuration.md` · 接口 `docs/protocol-api.md` · 面板接入 `docs/panel-integration.md` · 授权稳定性 `docs/authorization-stability.md` · 构建发布 `docs/release-builds.md`

## 发版

`VERSION`（不带 `v`）是唯一版本源。发版前先改 `VERSION` 和 `CHANGELOG.md`（必须有非空的 `## vX.Y.Z - 日期` 章节，否则 Release 任务失败），再打 `vX.Y.Z` 标签。

## 约束

- 严禁提交 `.env`、`data/`、数据库、代理密钥、OpenID、微信凭据；日志和 issue 不得含令牌、Cookie。
- 不伪造微信签名、加密数据或授权返回值。
- 取码成功、语法通过、退出码 0 都不等于业务可用；没验证的就写“未验证”。

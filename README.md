# mailcas-go

[![Go Version](https://img.shields.io/badge/Go-1.25%2B-00ADD8.svg?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

配置驱动的 **CAS → 腾讯企业邮** 单点登录网关（Go 标准库实现）。

> 用户点击单点链接 → 校验学校 CAS 2.0 登录态拿到工号 → 按配置把工号映射为「企业邮箱」`biz_mail`（默认：OAuth2 成员授权 + MySQL 映射；通讯录直取已失效）→ 换取腾讯企业邮一次性免密链接 → 302 跳转进邮箱。

**适用场景**：任何使用 CAS 统一身份认证、并使用腾讯企业邮（或企业微信「企业邮箱」）的学校。每所学校下载本项目后，在**自己的一台服务器**上用 `docker compose` 独立部署一个实例，只需改 `.env`、不需要改代码。

> **企业微信前提**：邮箱/企业邮箱（`biz_mail`）等敏感字段**一律需成员 OAuth2 授权**——早期官方公告曾豁免 2022-06-20 之前创建的存量自建应用，但实测（2026-12）存量应用同样无法通过通讯录 `user/get` 取到（表现为 `errcode=0` 但字段为空，成员资料页仍显示有邮箱）。因此默认且唯一可行的企微路线是 **`MAIL_RESOLVER=wecom_oauth`（方案 C：OAuth2 成员授权 + MySQL 映射，新建自建应用即可用，成员首次点一次「同意」后长期无感）**；`wecom` 通讯录模式已失效、仅保留历史兼容（启动告警）。不希望成员手工授权的学校可改用其他 `MailResolver` 数据源（CAS 属性、LDAP 等），详见 [配置参考](docs/00-配置参考.md)。
>
> **学校已有门户人员库？** 用 **`MAIL_RESOLVER=external_db`**：邮箱以校方 `user.mail` 为准，程序只读 `uid`/`mail`/`status`/`role` 四列、只回写 `mail` 一列，**不建表、不插行、不覆盖校方已维护的邮箱**；成员未登记邮箱时才跳企微扫码并回写。建表与列级授权 SQL 见 [中间库接入指南](docs/05-中间库接入.md)。

## 核心特性

- **零代码接入**：全部学校差异（CAS 地址与路径、回调路由、工号→邮箱映射、兜底地址、超时）都通过环境变量配置，代码不含任何学校专属默认值。
- **极简依赖**：唯一第三方依赖为 MySQL 驱动（纯 Go）；`wecom_oauth` 模式仅增加一张自建 MySQL 映射表（启动自动建表），`external_db` 模式直接用校方现成中间库（不建表），无 Redis，适合学校内网离线编译与部署。
- **token 无状态**：token 仅缓存在进程内存，重启即重新获取；映射以 MySQL 为唯一可信源。已失效的 `wecom` 兼容模式不打开任何数据库连接。
- **首次授权不卡外部浏览器**：`wecom_oauth` / `external_db` 模式下，非企微客户端访问且邮箱为空时，通过企微「应用消息」把授权卡片（含一次性授权链接）推送给本人并在浏览器展示指引页；**指引页每 5 秒自动刷新回登录入口，成员在企微同意授权后原浏览器标签页会自动进入邮箱**（无需手动刷新）；企微客户端内仍直接跳授权页，推送失败自动退回 302。默认开启，`WXWORK_SEND_AUTH_MESSAGE=false` 可关闭。
- **安全基线**：只读根文件系统、非 root 运行、丢弃全部 capabilities、TLS 证书校验、结构化脱敏日志、`Cache-Control: no-store` 防重放。
- **可观测性**：`/healthz` 存活检查、`/readyz` 就绪检查（探测映射库）、`/metrics` Prometheus 指标、构建版本注入。
- **一键 HTTPS**：可选 `tls` profile 内置 Nginx + Certbot 容器，自动申请与续期 Let's Encrypt 证书、80 跳 443、`/metrics` 不对外暴露，无需宿主机 cron 或挂载 `docker.sock`。
- **工程规范**：单元测试、`go vet`、`make check-env`、GitHub Actions CI。

## 快速开始（一校一份，三步上线）

```bash
# 1. 复制并填写配置（把本校必填项填真实值，见 docs/00-配置参考.md）
cp .env.example .env
vim .env && chmod 600 .env
make check-env            # 校验必填项已填、无「请填写」占位符

# 2. 一键构建并启动
docker compose up -d --build

# 3. 验证健康检查与版本
curl http://127.0.0.1:8080/healthz   # 存活：返回 ok
curl -i http://127.0.0.1:8080/readyz # 就绪：映射库可用返回 200 ready，不可用返回 503
curl http://127.0.0.1:8080/metrics   # 查看指标与 mailcas_build_info
```

前置 Nginx 反代（HTTPS、域名绑定、保护 `/metrics`）：手工配置或用内置一键 HTTPS（`./scripts/ssl-setup.sh`）见 [docs/02-部署指南.md](docs/02-部署指南.md) 第 3 节。

## 单点登录流程

```
浏览器访问 /login
  │
  ├─ 无 ticket 参数
  │     └─ 302 -> <CAS_BASE_URL><CAS_LOGIN_PATH>?service=<PUBLIC_BASE_URL><LOGIN_PATH>
  │
  └─ 带 ticket=ST-xxx（CAS 登录完成后回调）
        │
        ├─ 1. 校验 CAS 票据，取得身份标识（通常是工号）
        ├─ 2. 按配置把工号映射为邮箱账号（默认 wecom_oauth：查 MySQL 映射，未命中走授权；wecom 通讯录模式已失效）
        ├─ 3. 校验账号状态（已禁用/已退出成员直接兜底拦截）
        ├─ 4. 用邮箱账号换取企业邮一次性免密登录链接（约 300 秒有效）
        └─ 5. 302 跳转进入企业邮
```

系统故障（CAS/上游不可达、数据库不可用等）一律 302 到 `FALLBACK_URL`，用户不会看到 500 错误页。
`external_db` 模式的**业务错误**（人员库无此 uid、状态异常、邮箱域名不符等）会显示可读错误页
（或跳校方自建 `ERROR_PAGE_URL`），让用户知道该找信息化部门，而不是反复重试。

## 目录结构

```
exmailcas-go/
├── main.go               # 入口、路由、优雅退出、panic 恢复、日志初始化
├── config.go             # 配置加载、校验、service/CAS URL 构造、脱敏配置摘要
├── resolver.go           # MailResolver 接口与映射来源工厂（可插拔）
├── wecom.go              # wecomResolver：通讯录 gettoken + user/get（已失效，仅保留兼容）
├── wecom_oauth.go        # wecomOAuthResolver：方案 C OAuth2 授权 + state 防重放 + 自愈
├── oauth_api.go          # OAuth2 公共链路（取 token / code 换身份 / ticket 换 biz_mail），两个来源层共用
├── mapping_store.go      # MySQL 映射存储（exmail_mapping，启动自动建表）
├── external_store.go     # 校方中间库存储（只读 4 列、只写 1 列，不执行任何 DDL）
├── external_resolver.go  # externalDBResolver：四态判断 + 精确域名白名单 + 只填空回写
├── errorpage.go          # 业务错误码与可读错误页（不回显任何敏感信息）
├── cas.go                # CAS 2.0 ST 票据校验（XML）
├── exmail.go             # 腾讯企业邮：gettoken + get_login_url
├── httpclient.go         # 带超时与 TLS 校验的 HTTP 客户端
├── token.go              # 并发安全的 token 缓存
├── handler.go            # /login 主流程编排 + /healthz + /readyz + 企微授权回调
├── metrics.go            # /metrics Prometheus 指标
├── *_test.go             # 单元测试
├── Makefile              # build / test / vet / fmt / check-env / docker-*
├── Dockerfile            # 多阶段构建，静态二进制，版本注入
├── docker-compose.yml    # 单实例编排 + 安全加固 + 可选 tls / mysql profile
├── .env.example          # 配置模板（每校复制一份 .env）
├── deploy/               # HTTPS 运行时挂载目录（证书/ACME 验证/Nginx 配置模板）
├── .github/workflows/ci.yml  # GitHub Actions CI：vet / test / build / docker build
├── .workflow/ci.yml      # Gitee Go CI：gofmt / vet / test / build
├── go.mod
├── README.md             # 本文件
├── CHANGELOG.md          # 版本变更记录
├── LICENSE               # MIT 许可证
├── CONTRIBUTING.md       # 贡献指南
├── SECURITY.md           # 安全漏洞报告策略
├── CODE_OF_CONDUCT.md    # 贡献者行为准则
└── docs/
    ├── 00-配置参考.md          # 全部配置项、校验规则、映射扩展方式
    ├── 01-开发指南.md          # 代码结构、业务流程、本地运行与测试
    ├── 02-部署指南.md          # 环境准备、凭据获取、Docker/Nginx、升级回滚
    ├── 03-接入验收清单.md      # 部署上线前的检查清单与验收用例
    ├── 04-运维与故障排查.md    # 日常维护、监控指标、告警、错误码速查
    ├── 05-中间库接入.md        # external_db 对接校方中间库：建表 DDL、列级授权、错误码、FAQ
    └── 06-交付部署测试指引.md  # 面向校方的分阶段部署与联调测试步骤（含跨机部署、验收用例、回滚）
```

## 文档导航

- [配置参考](docs/00-配置参考.md) — 全部配置项、校验规则、映射来源扩展
- [开发指南](docs/01-开发指南.md) — 代码结构、业务流程、本地运行与测试
- [部署指南](docs/02-部署指南.md) — 环境准备、凭据获取、Docker/Nginx 与一键 HTTPS、升级回滚
- [接入验收清单](docs/03-接入验收清单.md) — 上线前检查清单与端到端验收用例
- [运维与故障排查](docs/04-运维与故障排查.md) — 日常维护、监控指标、告警、错误码速查
- [中间库接入](docs/05-中间库接入.md) — 对接校方现成人员库的建表与授权 SQL、错误码、FAQ
- [交付部署测试指引](docs/06-交付部署测试指引.md) — 面向校方的分阶段部署与联调测试步骤（跨机部署、验收用例、上线回滚）
- [贡献指南](CONTRIBUTING.md) — 如何参与开发、提交规范与代码约定
- [安全策略](SECURITY.md) — 安全漏洞报告渠道与已知安全基线

## 安全提示

- `.env` 含明文密钥，**不要提交到 Git**，权限设为 `600`。
- 上线前轮换从旧服务器拷贝出的全部密钥（企业微信自建应用 secret、企业邮 login_secret）。
- CAS 的 `service` URL（即 `PUBLIC_BASE_URL + LOGIN_PATH`）需在 CAS 服务端登记为可信；`CAS_BASE_URL`、`CAS_LOGIN_PATH`、`CAS_VALIDATE_PATH` 务必与本校 CAS 实际部署一致。
- `/metrics` 建议用 Nginx 拒绝外网访问，仅对内网监控开放。

## 许可证

本项目采用 [MIT License](LICENSE) 开源，可自由使用、修改、商用与再分发，仅需保留版权声明。欢迎学校、集成商直接部署，也欢迎提交 issue 与 PR。

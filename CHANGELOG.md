# 变更记录

## v3.8.0 — 授权完成后原浏览器自动进入邮箱（指引页自动刷新）

- **【现场体验】** 外部浏览器展示「授权消息已发送到你的企业微信」指引页后，成员在企微里点卡片同意，邮箱是在**企微内置浏览器**里打开的，原门户/浏览器标签页仍停在指引页不动（两个浏览器互不相通）。现指引页每 **5 秒**用 `<meta http-equiv="refresh">` 自动刷新回登录入口：一旦授权完成（`user.mail` 已回写 / 映射已落库），原浏览器标签页会**自动进入邮箱**，无需手动刷新；仍用 meta refresh，不引入任何 JS/外链。
- **【防重复推送】** 推送成功后写一个 HttpOnly / SameSite=Lax / Secure（HTTPS 时）/ Path=登录入口 的短命 cookie `mailcas_auth_wait`（`v1.<卡片失效时刻>.<已推卡片数>.<uid 摘要>`，绑定本人，换人登录同浏览器不会误用）：
  - 卡片有效期内刷新：只重绘指引页，不重新签发 state、不重复发卡片；
  - 卡片过期仍未授权：自动补发一张新卡片（最多 **3** 张，含首次）；
  - 补发用尽：展示「授权链接已过期」页，停止自动刷新与推送，附「重新进入登录入口」链接（避免无人值守页面长时间反复发应用消息）。
  - 缓存/安全边界不变：cookie 仅影响「是否重复发卡片」的体验，伪造它无法绕过任何校验（等待分支位于 CAS 校验与 Resolve 之后）；页面仍不含 uid、邮箱、授权链接或脚本。
- **【行为细节】** 首次授权完成或业务错误/兜底跳转时清除等待 cookie；`wecom_oauth` 与 `external_db` 两种模式共用同一套逻辑；`WXWORK_SEND_AUTH_MESSAGE=false` 时完全不使用等待状态（原 302 行为不变）。
- **【验证】** 新增 6 组用例（cookie 编解码与非法值、指引页 meta refresh 与转义、等待状态机四步：首次/有效期内重绘不重推/过期补发计数递增/用尽展示过期页并清 cookie、cookie 绑定 uid 防串用、两种模式「回调后刷新自动进邮箱」端到端），全量测试 `go test -race` 通过，覆盖率见提交说明。
- **【文档】** `.env.example`、`docs/00`、`docs/01`、`docs/05`、`docs/06`（T15 验收口径与 FAQ）、README 同步更新。

## v3.7.1 — 升级指引免逐个确认（纯文档，无代码变化）

- **【现场体验】** 学校以 root 覆盖升级源码时，`cp -a 新源码/. 旧目录/` 对每个已存在文件都弹 `overwrite ...?`（RHEL/CentOS 默认 `alias cp='cp -i'`，几十个文件逐个按 y 不现实）。`docs/02-部署指南.md` 第 6 节新增「覆盖目录时避免逐个文件确认」说明，给出三种免询问做法：升级包直接 `unzip -o 升级包.zip -d 部署目录/`（不确认且不碰 `.env`）、`command cp -a` / `\cp -a` 绕过别名、或 `rsync -a`；该节示例的 `cp` 同步改为 `cp -f`（`-f` 在 `-i` 别名之后生效）。
- 随包分发的《交付说明》《升级说明》同步改为「一条 `unzip -o -d 部署目录`」写法，并说明别名坑与 `tar -xf -C` 兜底。
- Go 源码、配置项、依赖零变化；已按 v3.7.0 部署的环境无需升级。

## v3.7.0 — 企微应用消息推送授权卡片（外部浏览器不再只看到「请在企微客户端打开」）

- **【新功能】** `wecom_oauth` 与 `external_db` 两种 OAuth 模式共用的体验优化：外部浏览器（UA 不含 `wxwork`/`wecom`）访问登录入口、CAS 通过且需要授权（`mail`/映射为空）时，不再直接 302 到企微 OAuth 授权页（外部浏览器只会显示「请在企业微信客户端打开链接」），而是：
  1. 服务端调用企微 `message/send` 接口（复用自建应用 `WXWORK_CONTACT_SECRET` + `WXWORK_AGENTID` 与同一 access_token 缓存）向本人企微推送一条 **textcard** 应用消息「登录企业邮箱需要授权」，卡片链接即带一次性 state 的授权页 URL（无需再走 CAS，5 分钟内有效）；
  2. 浏览器展示可读指引页「授权消息已发送到你的企业微信」（无外链、无脚本、不含 uid/邮箱/授权链接，`no-store`）；成员在企微点卡片 → 同意 → 回调回写 → 自动进邮箱；
  3. **失败自动兜底**：推送失败（如成员不在应用可见范围 `81013`、接口限流、网络抖动）记录 `push auth card failed, fallback to redirect` 并退回原 302 授权页行为；企微内置浏览器打开仍直接 302 授权页，不发消息。
- **【安全与稳定性】** 同一成员 60 秒内不重复推送（冷却去重，避免应用消息频率限制）；授权回调消费 state 后清除冷却记录（卡片被消费但授权失败时，重新登录能收到新卡片而非被旧卡片拦住）；`message/send` 遇 token 失效（42001 等）自动刷新重试一次；所有错误只记 errcode/errmsg，不含 token；指引页占位符经 `html.EscapeString` 转义。
- **【配置】** 新增 `WXWORK_SEND_AUTH_MESSAGE`（默认 `true`，`false` 关闭）；启动日志摘要增加 `wxwork_send_auth_message`；`.env.example`、`docs/00`、`docs/03`、`docs/04`、`docs/05`、`docs/06`（T15/T16 用例与 FAQ）、`docs/01`、README 同步更新。
- **【验证】** 新增 `wecom_notify_test.go` 11 组用例（UA 识别、冷却器、推送成功→回调回写端到端、企微内直跳、开关关闭、发送失败退回 302、token 过期重试、冷却去重、回调消费 state 后重发、wecom_oauth 共用链路、指引页转义、配置默认值/关闭/摘要）；全量 144 个测试函数 `go test -race` 全绿，覆盖率 84.0%，`gofmt`/`go vet`/`staticcheck` 无告警。

## v3.6.6 — 构建默认走国内 Go 代理 + 容器重启排障指引（无服务行为变化）

- **【现场问题修复】** 学校现场 `docker compose up -d --build` 时 `go mod download` 因 `proxy.golang.org` 超时失败（中国大陆普遍不可达）。Dockerfile 增加 `ARG GOPROXY=https://goproxy.cn,direct` + `ENV GOPROXY`，compose 构建参数同步透传（可用 `.env` 或 `--build-arg` 覆盖为官方/校内代理）。此前学校需手工 sed Dockerfile，现开箱即用。
- **【文档】** `docs/06` 6.3 节新增「容器反复重启（Restarting (1)）」排障表：这是程序 fail fast 而非 Docker 故障，先 `docker logs --tail 50 mailcas-go`，按报错对号入座（配置缺失/占位符、DSN 主机写 127.0.0.1 的容器语义陷阱、防火墙不通、Access denied 的授权 host 须为宿主机 IP、侧表未建/列级授权不足、监听失败）；并说明 GOPROXY 默认值、基础镜像拉取慢属 Docker Hub 网络问题、未传 VERSION 时 build_info 显示 dev 不影响功能。`docs/02` 离线构建说明同步 GOPROXY 默认值。
- Go 源码、go.mod/go.sum 无任何变化；v3.6.3 现场手工加 GOPROXY 的改法与本修复等效，可继续测试。

## v3.6.5 — 同类缺陷修复：SSL 脚本的 .env 加载（无服务行为变化）

- **【阻断修复】** `scripts/ssl-setup.sh` 与 `scripts/ssl-renew.sh` 存在与 v3.6.4 所修 `make run` 相同的缺陷：`set -a; . ./.env` 整体 source 会被 DSN 值中的 `tcp(...)` 括号触发 shell 语法错误，**静默丢失该行之后所有变量**——而 `TLS_DOMAIN` / `TLS_EMAIL` 恰在模板末尾，导致启用 HTTPS 时脚本误报「未设置 TLS_DOMAIN」。两脚本改为与 Makefile 相同的逐行 `IFS='=' read` 解析导出（跳过注释/空行/非法键名，剔除 CRLF）。已实测：含括号 DSN 的夹具下末尾 TLS 变量完整读取；`bash -n` 语法检查通过。
- v3.6.4 的 `.env.example` 段落拆分与 `make run` 修复见下条；服务 Go 代码自 v3.6.2 起无任何变化。

## v3.6.4 — 修复 .env 模板段落误导与 make run 加载缺陷（无服务行为变化）

- **【模板修复】`.env.example` 段落归属误导**：`WXWORK_AGENTID` / `WXWORK_CALLBACK_PATH` / `WXWORK_STATE_TTL_SEC` 原放在「方案 C 专用（MAIL_RESOLVER=wecom_oauth 时必填/生效）」段内，但 `external_db` 模式同样强制要求 `WXWORK_AGENTID>0`（config.go 校验，缺失拒绝启动）。学校选 external_db 时按段落标题理解会漏填/注释掉 agentid，导致启动失败。现拆为两段：「企微 OAuth 授权共用（wecom_oauth 与 external_db 均必填/生效）」（agentid、回调路径、state TTL、API 基址、上线前置五项）与「方案 C 专用（仅 wecom_oauth）」（MYSQL_DSN、映射新鲜度、WXWORK_MAIL_ALLOW_DOMAINS），并在 external_db 段头部与 MAIL_RESOLVER 注释中明确：须填共用段、注释掉 MYSQL_DSN、COMPOSE_PROFILES 不含 mysql。程序校验本身无缺陷（fail fast 行为正确），本次仅修模板标注。
- **【阻断修复】`make run` 的 .env 加载方式**：原 recipe 用 `set -a; . ./.env` 整体 source，DSN 值中的 `tcp(...)` 括号是 shell 语法字符，导致 source 在该行报语法错误并**静默丢失其后所有变量**（EXT_*、EXMAIL_*、FALLBACK_URL 等），表现为莫名其妙的配置缺失报错。改为逐行 `IFS='=' read` 解析导出（跳过注释/空行/非法键名，剔除 CRLF 的 \r），值不再经过 shell 求值。已实测：external_db 夹具下全部变量正确注入，程序走到中间库连接阶段；缺 agentid 时精确报「必须配置 WXWORK_AGENTID」。Docker 部署路径（compose env_file）不受此缺陷影响。
- **【验证】** check-env recipe 两分支实测（有/无 AGENTID）；新 run recipe 真进程冒烟两分支；`go test`/`go vet` 全绿。模板修正不影响任何 Go 代码与服务行为。

## v3.6.3 — 新增《交付部署测试指引》（无代码行为变化）

- **【文档】新增 `docs/06-交付部署测试指引.md`**：面向校方与实施方的分阶段交付手册（external_db 模式），共 6 个阶段——① 校方 DBA 建侧表与列级授权（含权限自检 SQL 与回传清单）；② 网络开通与跨机连通性实测（防火墙矩阵、TCP/出网/时间同步检查、连接失败对照表）；③ 程序服务器部署（`.env` 逐项填写、构建启动、healthz/readyz/build_info 基础检查、Nginx/HTTPS）；④ 企微/企业邮/CAS 三方配置核对；⑤ 联调与验收测试（A~E 五类测试账号、T1~T14 端到端用例、X1~X7 跨机专项）；⑥ 上线与回滚。附角色分工、开工前信息收集清单、FAQ 与变量速查附录。
- **【口径确认】** 明确「计划外身份（role=3）允许登录」为默认口径：`EXT_ROLE_DOMAIN_MAP` 默认不启用（保持注释），启用后 role=3 将被拒绝，需校方书面确认后才可开启。
- **【文档联动】** `README.md` 目录树与文档导航补 docs/06（并修正目录树项目名为 `exmailcas-go`）；`docs/03-接入验收清单.md`、`docs/05-中间库接入.md` 头部增加到指引的交叉引用。

## v3.6.2 — 文档与配置模板补齐（无代码行为变化）

- **【文档】** `docs/00-配置参考.md` 补上 `external_db` 的全部配置项（此前总表与校验规则均无该模式，学校 IT 查配置参考找不到任何说明）：新增 9 个专用变量表、`MAIL_RESOLVER` 枚举、external_db 专项校验规则，以及「方案 C 的变体」流程与差异说明（只读 4 列只写 1 列、精确域名匹配、不做自愈重扫、业务错误不跳兜底页）。
- **【文档】** `docs/04-运维与故障排查.md`：日志 `msg` 由「共四种」改为按环节列表（补 `wecom oauth callback failed`、`login rejected by business rule` 等）；新增「业务错误页」8 个 `code` 的触发条件与排查；指标补 `wecom_oauth` / `user_error` 两个 stage；修正「任何环节失败都会 302 到 FALLBACK_URL」的表述（业务错误走错误页）；告警建议与就绪探测说明同步。
- **【文档】** `docs/03-接入验收清单.md` 新增 external_db 附加清单（E1~E9：人员表结构、侧表、列级授权、白名单/状态/身份交叉校验/列宽/错误页/启动自检）与 10 条附加验收用例（未登记邮箱回写、只填空不覆盖、无此人、离职/退学、子域不放行、超长、串号、企业邮侧不可用不自愈、中间库故障、缺 UPDATE 权限拒绝启动）。
- **【文档】** `docs/02-部署指南.md` 新增「2.2 external_db 模式：对接校方现成中间库」（不需要本节 MySQL 准备，改走校方 DBA 建表与授权）；就绪探测描述由「wecom_oauth 模式」改为「数据库类模式」。
- **【文档】** `docs/01-开发指南.md` 文件职责表补 `oauth_api.go`/`mapping_store.go`/`external_store.go`/`external_resolver.go`/`errorpage.go` 等新文件与 `handleWecomCallback`/`handleReadyz`，测试清单补外部库相关用例，Go 版本要求由 1.21+ 更正为 1.25+。
- **【文档】** `README.md` 修正「任一环节失败都 302 到 FALLBACK_URL」（业务错误走可读错误页）、补 `docs/05` 目录与导航；`SECURITY.md` 增「数据最小化」安全基线；`.env.example` 修正 external_db 段中「自愈时只改侧表」的过时描述（现为只累加 `fail_count`、不做自愈重扫）。
- **【文档】** `CHANGELOG.md` 补回此前缺失的 `v3.6.1` 条目：已发布标签 `v3.6.1` 的修复内容此前被合并在 `v3.6.0` 条目里，导致标签与记录不一致。

## v3.6.1 — 修复 external_db 两处交付阻断缺陷（自愈死循环 / 回写绕过 role 校验）

- **【阻断修复 1｜自愈死循环】** 实测复现：校方库 `mail` 有值但该邮箱在企业邮侧可用性为账号类错误时，旧实现把侧表 `sso_state` 置 0 强制重扫；但本模式回写**只填空不覆盖**，重扫取到的 `biz_mail` 写不进库，流程退回同一个坏值再次失败——用户**每次登录都要扫码且必然失败**。修复：`external_db` 不再置失效，改为 `RecordFailure` 只累加 `fail_count`，并新增可选接口 `loginFailurePresenter` 渲染 `mail_login_rejected` 错误页；瞬时错误（网络/限流/token）既不记失败也不打扰用户。`wecom_oauth` 行为不变（其映射表可 upsert 覆盖，自愈有效）。
- **【阻断修复 2｜回写绕过 role 交叉校验】** `CompleteAuthorization` 原先用 `validateMail(mail, 0)` 跳过身份-域名校验，启用 `EXT_ROLE_DOMAIN_MAP` 时会把「学生 + 教师域邮箱」**写进校方生产库**且当次登录还成功。修复：回写前先 `Lookup` 取 `role`/`status`，不合规当场拒绝、绝不写库；同时覆盖「授权期间校方删行 / 置为离职」两种时序。
- **【补强｜启动期写权限探测】** 原 `probeSchema` 只探测 SELECT，文档却声称「权限不足时拒绝启动」；缺 `UPDATE` 时服务能正常启动，但每个 `mail` 为空的用户回写都失败，表现为「个别人一直进不去邮箱」且日志只有一句。补两条 **0 行无害** `UPDATE` 探测（不可能存在的 uid + 赋原值，不改任何数据），缺失则 fail fast 并指明是哪张表、缺哪种权限。侧表 `INSERT` 刻意不探测（需真实插入再回滚，会在门户库留 binlog 与锁开销），由 `docs/05` 交校方确认。
- **【依赖】** `go mod tidy`：修正 `go.mod` 中 mysql 驱动被误标为 `// indirect`（实为直接依赖），补 `go.sum` 缺失的 `klauspost/compress` 条目。
- **【测试】** 用例 125 → 131，覆盖率 83.5% → 83.8%：新增死循环回归（连续 4 次登录断言绝不跳授权页）、role 回写拦截、匹配时放行、授权期间删行/离职、写权限 fail fast、探测不改数据。三处关键断言做「破坏 → 变红 → 恢复」反向验证。
- **【文档】** `docs/05` 自愈章节改写为「不做自愈重扫」并说明根因，错误码表增 `mail_login_rejected`，权限验证 SQL 增写权限项，FAQ 增三条。

## v3.6.0 — 新增 `external_db` 来源层：对接校方现成中间库（门户人员表）

- **【新功能】新增 `MAIL_RESOLVER=external_db`**：面向「学校已有门户人员库」的场景，邮箱以**校方 `user.mail` 为唯一可信源**，程序不再维护自己的映射表。四态判断：① `uid` 行不存在 → **直接报错**（不推去扫码，否则未在门户登记的人可通过扫码自助入库、绕过门户人员管控）；② `status` 不在白名单（离职/退学）→ 报错；③ 侧表 `sso_state=0` 或 `mail` 为空 → 跳企微 `snsapi_privateinfo` 扫码，取到 `biz_mail` 回写 `user.mail`；④ `mail` 有值 → 校验域名后换企业邮登录链接。`wecom_oauth`（自建映射表）行为完全不变，两套共存。
- **【数据边界】对校方生产库只读 4 列、只写 1 列**：读 `uid`/`mail`/`status`/`role`，写 `mail`。**不执行任何 DDL**、**绝不 INSERT 新行**（`uid` 由门户业务维护）、**绝不覆盖校方已维护的邮箱**（回写带 `TRIM(mail) = ''` 条件，兼容纯空白值）。启动即探测两张表的必需列与 SELECT 权限，不可用则 fail fast 并指明是哪张表。
- **【自愈隔离】失效只写独立侧表 `exmail_sso`**：`get_login_url` 账号类错误只把侧表 `sso_state` 置 0 并累加 `fail_count`，**绝不修改 `user.mail` / `user.status`**（人员表是门户生产数据，程序无权因一次登录失败改动它）。侧表用 `INSERT ... ON DUPLICATE KEY UPDATE`——校方批量导入的用户侧表无行，纯 `UPDATE` 会静默影响 0 行导致自愈彻底失效。
- **【安全】域名白名单改精确匹配**：客户明确只允许 `nfu.edu.cn` 与 `stu.nfu.edu.cn`，故 `external_db` 模式**不做子域后缀匹配**（配 `nfu.edu.cn` 不会放行 `evil.nfu.edu.cn`）；`wecom_oauth` 保持原有后缀匹配语义不变。邮箱长度上限对齐 `user.mail` 的 `varchar(50)`，**前置拦截超长值**——MySQL 非严格模式会静默截断，截断后的地址可能指向他人。表名来自环境变量且会被拼进 SQL，故严格白名单校验（仅字母/数字/下划线、不以数字开头、≤64 字符），非法值拒绝启动。
- **【可读报错】区分「业务错误」与「系统故障」**：客户要求「中间库无此 uid 直接报错」，原实现对所有失败一律 302 到 `FALLBACK_URL`，用户只看到邮箱登录页、只能反复重试。新增 7 个稳定错误码（`user_not_found`/`account_inactive`/`mail_invalid`/`mail_domain_rejected`/`mail_role_mismatch`/`mail_not_provisioned`/`auth_failed`），业务错误渲染内置错误页（403、`no-store`、无外部资源、全转义）或 302 到校方自建 `ERROR_PAGE_URL`（附带 `code`/`msg`）；系统故障仍 302 兜底、详情只写日志。错误页**不回显** uid、邮箱、数据库地址、SQL。
- **【并发安全】回写竞态以校方值为准**：扫码期间校方并发填上了邮箱时（`RowsAffected=0`），重新读取并以校方值为准，绝不用自己刚取到的 `biz_mail` 继续（校方可能已作废该邮箱）；校方值若为非法域名同样拒绝，不借 `biz_mail` 绕过白名单。
- **【重构】OAuth 链路抽出 `oauthAPI`**：`wecom_oauth` 与 `external_db` 共用同一套「取 token → code 换身份 → ticket 换 `biz_mail`」实现，避免安全逻辑（token 缓存、身份绑定校验）出现两份、日后修一处漏一处。`wecom_oauth` 行为不变，69 个既有用例全绿。
- **【键的区分】查库键 = CAS uid，身份校验键 = 模板渲染的 userid**：两者在模板非 `{uid}` 时不同，混用会把邮箱写到错误的行上。`external_db` 严格分离。
- **【配置】** 新增 `EXT_DB_DSN`（**不要求 `parseTime`**——本模式不读任何 DATETIME 列，强制要求反而会让校方按常规习惯写的 DSN 被无故拒绝）、`EXT_USER_TABLE`、`EXT_SSO_TABLE`、`EXT_ALLOWED_STATUS`、`EXT_MAIL_ALLOW_DOMAINS`（必填）、`EXT_ROLE_DOMAIN_MAP`（可选身份-域名交叉校验）、`EXT_MAIL_MAX_LEN`、`EXT_TRACK_LAST_CHECK`（默认关，避免每次登录都写校方生产库）、`ERROR_PAGE_URL`。
- **【文档】新增 `docs/05-中间库接入.md`**：面向校方 DBA，含流程图、侧表 DDL、列级授权 SQL（`SELECT(uid,mail,status,role)` + `UPDATE(mail)`，使程序在权限层面碰不到 `id_card`/`phone`）、错误码表、运维要点、常见问题。`.env.example` 增「校方中间库专用」段；`make check-env` 识别新模式（十个分支已实测）。
- **【测试】** 新增 56 个用例（总数 69 → 125，覆盖率 82.8% → 83.5%）：`external_store_test.go` 用零依赖假驱动断言**真实 SQL 文本**（LEFT JOIN、只填空条件、不含 `SELECT *`、不触碰敏感列、失效只写侧表、upsert 形态、参数顺序）；`external_test.go` 覆盖四态分支、精确域名匹配、长度边界、身份-域名交叉校验、并发回写三种竞态、身份不匹配不落库、DB 故障不触发授权、错误页不泄露。存储层覆盖率由 0% 提升至 85~100%。三处关键安全断言（`TRIM` 只填空、`LEFT JOIN`、失效只写侧表）均做「临时破坏 → 测试变红 → 恢复」反向验证。`gofmt`/`vet`/`-race`/`staticcheck` 全部干净。

## v3.5.1 — 交付前阻断项修复：DSN 强制 parseTime、就绪探测、配置模板补全

- **【阻断修复】`MYSQL_DSN` 强制 `parseTime=true`**：`loadConfig` 现用 MySQL 驱动自身解析 DSN，格式非法或未开启 `parseTime` 一律拒绝启动（fail fast）。背景：映射表 `updated_at` 是 DATETIME，驱动默认返回字节流，`Lookup` 扫描进 `time.Time` 必然报错，会导致**所有登录失败并兜底**，而日志只有一句「查询邮箱映射失败」，运维几乎无法定位。错误信息不回显 DSN（含密码）。同时记录 DSN 的 `loc`，在启用 `WXWORK_MAPPING_TTL_DAYS>0` 时输出时区一致性告警。
- **【新增】`/readyz` 就绪探测**：`wecom_oauth` 模式下真实 Ping 映射库，不可用返回 `503 not ready`；`/healthz` 保持纯存活语义（外部库故障不重启容器）。探测使用独立 ctx（`context.WithoutCancel`），客户端断开不会取消探测；响应体不含任何连接信息。此前 `mappingStore.Ping` 已实现但无人调用，「容器健康但全员兜底」的隐性故障无法被发现。
- **【阻断修复】配置模板与 compose 对齐**：`.env.example` 补 `COMPOSE_PROFILES` / `MYSQL_PASSWORD` / `MYSQL_ROOT_PASSWORD`（内置 MySQL 用）与 `MAILCAS_BIND_IP` 说明；`docker-compose.yml` 把两个密码的 `:?` 改为 `:-`——compose 解析整份文件时即做变量插值，`:?` 会让未启用 mysql profile 的默认部署也被拦住；缺失保护改为「mysql 镜像拒绝空密码启动 + `make check-env` 在启用 profile 时强制校验」。
- **【自检】`make check-env` 增两项**：`MYSQL_DSN` 必须含 `parseTime=true`；`COMPOSE_PROFILES` 含 `mysql` 时必须配置两个密码且不得为占位符。
- **【文档】** docs/00 DSN 校验与内建端点（含 `/readyz`）、docs/02 就绪验证与离线构建说明（原文「纯标准库、无需 go mod download」已失实，现已存在 MySQL 驱动依赖）、docs/03 C6 与新增就绪探测用例、docs/04 就绪检查、README 端点说明同步更新。
- **【测试】** 新增 `readyz_test.go`（无映射库/Ping 成功/Ping 失败不泄露连接信息/客户端取消仍探测/405）、`TestLoadConfigDSNParseTimeRequired`（含密码不泄露）；`TestLoadConfigReservedPath` 覆盖 `/readyz` 与回调路由冲突；`TestLoadConfigInvalidValues` 增 3 个 DSN 用例。

## v3.5.0 — 事实修正：敏感字段一律需成员授权（含存量应用），默认来源切换为 wecom_oauth

- **【事实修正】「2022-06-20 前的老应用可直读敏感字段」表述全部纠正**：早期官方公告曾豁免 2022-06-20 之前创建的存量自建应用（可继续通过通讯录 `user/get` 直读 `biz_mail`/`email`），但**实测（2026-12）存量应用同样取不到**，与官方社区现行答复一致（敏感信息需走 OAuth2 授权链接）。现口径：**邮箱/企业邮箱等敏感字段一律需成员 OAuth2 授权（方案 C），与应用创建时间无关**。代码注释、空字段诊断、`48009` 提示、`.env.example`、README、docs/00~04 中所有「须用老应用/老应用可直读」的失实表述已同步修正。
- **【行为变化】默认 `MAIL_RESOLVER` 由 `wecom` 改为 `wecom_oauth`（方案 C）**：通讯录路线对任何应用都已不可用，默认值不应再指向失效路线。**升级注意**：显式配置 `MAIL_RESOLVER=wecom` 的部署不受影响（仍可加载，仅告警）；未配置该项的部署升级后默认走 `wecom_oauth`，必须补配 `MYSQL_DSN` 与 `WXWORK_AGENTID`，否则拒绝启动（fail fast）。
- **【弃用】`wecom` 通讯录模式标记为已失效**：仅保留历史兼容，`newServer` 启动时输出弃用告警并指引迁移 `wecom_oauth`；该模式实际登录将全部兜底。
- **【诊断】空字段报错与 `48009` 提示重写**：不再归因于「应用过新」或「成员未设置」，统一指向「敏感字段一律需成员 OAuth2 授权（含存量应用）」并给出可操作的迁移指引。
- **【自检】`make check-env` 对齐新默认**：未显式配置 `MAIL_RESOLVER=wecom` 时（含缺省），按 `wecom_oauth` 检查 `MYSQL_DSN`/`WXWORK_AGENTID` 必填与占位符。
- **【测试】** 更新提示文案断言；新增 `TestNewServerWecomDeprecationWarning`（弃用告警）、`TestLoadConfigWecomExplicitCompat`（显式 wecom 兼容）；默认值断言改为 `wecom_oauth`，配置夹具注入 oauth 必填项。

## v3.4.0 — 方案 C：企业微信 OAuth2 成员授权取 biz_mail 落 MySQL（wecom_oauth）

- **【新功能】新增 `MAIL_RESOLVER=wecom_oauth` 映射来源**：按《企业微信授权对接腾讯邮箱SSO开发说明文档》方案 C 实现「一次授权、长期复用、失效自愈」。CAS 校验拿到工号后查 MySQL 映射表 `exmail_mapping`，命中直接换 `login_url` 无感进邮箱；未命中 302 到企微授权页（`scope=snsapi_privateinfo` + `agentid` + 一次性 `state`），成员点「同意」后回调内**同一请求**完成 `getuserinfo(code)` → `getuserdetail(ticket)` → 校验落库 → 换链接跳转。**新建自建应用即可用**，不再依赖 2022-06-20 前的老应用；默认 `wecom` 模式行为完全不变。
- **【安全】授权回调四重防护**（修正文档 V1.0 参考代码的缺陷）：① `state` 128 位随机、一次性消费、默认 300s 过期、绑定 CAS 工号，防 CSRF/重放；② 企微返回 `userid` 必须与 CAS 账号按模板渲染值一致，防会话混淆/越权拿他人邮箱；③ `biz_mail` 落库前校验格式 + 学校域名白名单（`WXWORK_MAIL_ALLOW_DOMAINS`）；④ 全程日志/错误不含 code、user_ticket、access_token、完整邮箱。
- **【自愈】分类失效而非「报错即清」**：`get_login_url` 仅**账号类业务错误**才把映射置 `status=0` 触发重新授权；网络抖动/限流/token/权限类错误（-1/40001/40014/42001/60011/60020/45009/45033）不清映射，避免一次抖动放大成全员授权风暴。数据库查询失败同样走兜底而非强制重新授权。
- **【数据层】MySQL 为唯一可信源，不引入 Redis**：启动自动建表（`IF NOT EXISTS`）、连不上 fail fast 拒绝启动；表结构修正文档 V1.0：删除与 UNIQUE 重复的 `idx_userid`、不存姓名（额外 PII）、增加 `updated_at`；`INSERT ... ON DUPLICATE KEY UPDATE` 保证并发授权幂等且保留首次授权时间。可选 `WXWORK_MAPPING_TTL_DAYS` 映射新鲜度检查兜住邮箱变更/离职。唯一第三方依赖 `go-sql-driver/mysql`（纯 Go），默认 wecom 模式不打开任何数据库连接。
- **【运维】compose 新增可选 `mysql` profile**（`COMPOSE_PROFILES=mysql`，mysql:8.4，数据落 `./deploy/mysql-data`，端口仅映射宿主机回环）；`make check-env` 对 wecom_oauth 模式追加 `MYSQL_DSN`/`WXWORK_AGENTID` 必填检查；`/metrics` 新增 `mailcas_sso_failure_total{stage="wecom_oauth"}`；优雅退出关闭连接池。
- **【构建链】Go 1.21 → 1.25+（MySQL 驱动要求），CI/Dockerfile 升至 Go 1.27 / Alpine 3.24**（原 Go 1.23 与 Alpine 3.20 均已 EOL）；Dockerfile 增加 `go.sum` 与 `go mod download` 缓存层。
- **【测试】新增 30+ 用例**：httptest 一体 mock（CAS+企微+企业邮）端到端、state 重放/过期/缺失、身份不匹配、biz_mail 空/域名非法、token 失效自动重试、自愈分类（账号类清/瞬时类不清）、数据库故障不强制重授权、映射超龄重授权、回调方法限制、state 容量上限、配置 fail-fast；SQL 层用零依赖假驱动覆盖真实语句与参数。三处安全机制均做「临时移除 → 测试变红 → 恢复」反向验证。`govulncheck` 无漏洞、`staticcheck` 干净。
- **【文档】docs/00 新增「方案 C」专节**（流程/双授权/企微客户端内打开约束/多实例会话保持/合规/覆盖率正确 SQL 口径）；docs/03 新增 C1~C11 附加验收清单与 9 条附加验收用例；`.env.example` 增补方案 C 配置段与上线前置说明。
- **【已知约束】**授权页只能在企业微信客户端内打开（PC 企微工作台/手机企微），外部浏览器会提示「请在企业微信客户端打开链接」——门户入口建议放企微工作台；state 在进程内存，多实例部署需会话保持；`user_ticket` 官方有效期 1800 秒（文档 V1.0「极短且仅一次」表述有误，一次性的是 code），本实现仍按同一请求内立即使用处理。

## v3.3.1 — 修正企业微信 `biz_mail` 读取限制说明与空字段诊断

- **【排障】空字段报错不再武断归因于成员未设置**：`user/get` 返回 `errcode=0` 但 `biz_mail`/`email` 为空时，错误信息现在同时提示「成员未设置」与「自建应用创建于 2022-06-20 之后，企业微信不再通过该接口返回邮箱/企业邮箱等敏感字段」两种可能，并附官方文档链接；`48009` 的提示也补充了同一限制。新增 `TestWecomResolverEmptyMailFieldHint` 锁定该提示。
- **【文档】纠正错误前提**：`.env.example`、`README.md`、`docs/00~04` 原先笼统宣称「用自建应用 secret 即可读 `biz_mail`」，现明确必须使用**创建于 2022-06-20 之前的自建应用**；2022-06-20 后新建的应用调用 `user/get` 会返回 `errcode=0` 但邮箱字段为空（成员资料页有企业邮箱也一样），换 secret 无法绕过。同步补充「应用过新」的排查步骤与验收用例，并说明无老应用时需改用 CAS 属性、LDAP 等其他映射来源。

## v3.3.0 — 一键部署 Nginx + Certbot 自动 HTTPS

- **【新功能】内置可选 `tls` profile**：`docker-compose.yml` 新增 `nginx`（`nginx:1.27-alpine`）与 `certbot`（`certbot/certbot`）两个服务，仅在 `COMPOSE_PROFILES=tls` 时启动，默认不影响现有 8080 直连部署。mailcas 端口映射改为 `${MAILCAS_BIND_IP:-0.0.0.0}:8080:8080`，启用 HTTPS 时可收紧为回环、只由 nginx 经内网 `mailcas:8080` 反代。
- **【新功能】自动申请与续期 Let's Encrypt 证书**：`scripts/ssl-setup.sh` 一键完成域名校验（含 `TLS_DOMAIN` 与 `PUBLIC_BASE_URL` 主机一致性检查，避免 `INVALID_SERVICE`）、webroot 申请证书、由模板生成 `deploy/nginx/conf.d/10-https.conf` 并 reload nginx、启动 certbot 常驻续期容器；支持 `TLS_STAGING` 测试环境与 `--force` 重签。certbot 每 12h `renew --webroot`，nginx 每 12h 平滑 reload，无需宿主机 cron、不挂载 `docker.sock`。
- **【新功能】Nginx 配置**：`deploy/nginx/conf.d/00-http.conf` 仅 80 端口（ACME HTTP-01 验证 + 301 跳 HTTPS，不依赖证书故可先启动）；`deploy/nginx/templates/10-https.conf.tmpl` 为 HTTPS 模板，含 TLSv1.2/1.3、HSTS、HTTP/2、`/metrics` 拒绝外网、超时与转发头。证书、验证文件与生成的 `10-https.conf` 加入 `.gitignore` / `.dockerignore`，不入库。
- **【运维】配套脚本与文档**：新增 `scripts/ssl-renew.sh`（手动续期）、Makefile `ssl-setup` / `ssl-renew` 目标；`deploy.sh` 在启用 tls 但未签发证书时给出提示；`.env.example`、`docs/00-配置参考.md`、`docs/02-部署指南.md`（3.1 节）、`README.md` 同步更新。

## v3.2.5 — `/healthz` 响应补换行，消除探活误判

- **【体验】`/healthz` 响应由 `ok` 改为 `ok\n`**：原响应无换行符，交互式执行 `curl http://127.0.0.1:8080/healthz` 时输出与 shell 提示符粘连在同一行，容易被误判为「无返回」。补末尾换行后输出单独成行，HTTP 状态码、响应头与 `Content-Length` 语义不变，容器健康检查与文档约定不受影响。
- `TestHealthz` 断言收紧：精确校验 body 为 `"ok\n"`，并断言 `Cache-Control: no-store` 与 `Content-Type: text/plain; charset=utf-8` 的具体值（原仅判非空）。

## v3.2.4 — 修复 token 并发惊群与嵌套 URL 泄密 + 测试体系加固

- **【安全】修复嵌套 `url.Error` 导致内层 URL 泄密**：v3.2.3 的 `sanitizeReqErr` 只脱敏最外层 `*url.Error`，而 `http.Client` 失败时常返回多层嵌套（`Get "外层": Get "内层": dial tcp ...`），内层 URL 仍完整携带 `ticket` / `access_token`。改为递归脱敏内层 `*url.Error`。该缺陷由本轮新增的 `TestValidateCASTicketNoTicketLeak` 实际捕获。
- **【并发】修复 token 失效瞬间的并发惊群**：`accessToken` 原 `force=true` 路径跳过两次 `cache.get()` 检查，`lockRefresh` 只串行化不收敛——N 个并发请求同时收到 `42001` 后各自强制刷新，实测 **20 并发 → 20 次上游 `gettoken`**（与 `token.go` 注释承诺的"最多一个 goroutine 请求上游"矛盾）。改为传递「被拒绝的 stale token」：首个 goroutine 刷新写入新 token 后，其余 goroutine 发现缓存 token 已不同于自己的 stale 即直接复用，收敛为 **1 次**上游调用。同时覆盖企业微信与企业邮两条链路。
- **【排障】消除误导性错误提示**：`wecomErrHint` 对 `40001/40014/42001` 原提示"将自动刷新重试"，但重试在返回该错误前已发生并失败，会误导运维以为系统还会重试；改为中性描述，并在 `lookupMail` / `getLoginURL` 重试失败后显式追加"已自动刷新 token 重试 1 次仍失败"。
- **【可维护】删除死代码**：`wecom.go` / `exmail.go` 的 `attempt` 循环兜底 `return`（"重试后仍失败"）不可达——`attempt=1` 时必然在循环内 return；改为在循环外汇总 `lastErr` 并按是否重试过给出准确文案。
- **测试体系加固**（覆盖率 77.7% → **81.9%**）：
  - 修复 3 个恒真/重复测试：`TestLoadConfigNoSchoolDefaults`（原断言的是自己刚注入的值，改为清空环境变量后验证 fail-fast）、`TestWecomErrHint`（原只断言非空，改为断言具体可操作关键词）、删除与 `wecom_test.go` 重复的 `TestIsTokenExpiredCodes`。
  - 补齐 `handleLogin` 主流程此前零覆盖的两个失败分支（resolve 失败、get_login_url 失败），并**首次断言 metrics 打点**（`resolveFail` / `exmailFail` / `success`），防止告警指错环节。
  - `TestLoginFlowAccountDisabled` 改为表驱动，补上注释声称但实际零覆盖的 `status=5`（退出企业）。
  - 补 `Config.summary()` 不泄露 secret 的断言、`validateCASTicket` 非 200 响应分支、CAS XML 的 XXE 防护锁定、`Cache-Control` 具体值断言。
  - `TestTokenCacheConcurrentRefresh` 改为调用**真实的** `wecomResolver.accessToken`（旧版在测试里重新实现一遍刷新逻辑并断言自己那遍实现，掩盖了上述惊群缺陷），新增 `TestAccessTokenStaleConverges` 与 `TestAccessTokenStaleRefreshesWhenCacheUnchanged`（确认收敛不等于跳过刷新）。
  - wecom / exmail 测试改用生产同款 `newHTTPClient`（原用无超时的 `http.DefaultClient`，验证的是与生产不一致的行为）。
- 修正 `main.go` 中 `errCh` 分支的过时注释（端口占用已在 `net.Listen` 处直接退出）。

## v3.2.3 — 修复网络错误日志泄密 + 构建链版本升级

- **【安全】修复上游不可达时密钥写入日志**：`gettoken` 等接口把 `corpsecret` / `access_token` 放在查询参数中，而 `net/http` 在请求失败时会把**完整 URL** 写入 `*url.Error`；此前 `getJSON` 与 `validateCASTicket` 用 `%w` 原样包装该错误，导致网络抖动或企业微信 / 企业邮不可达时，明文密钥会随 `cas validate failed` 等日志落到日志文件与采集系统。新增 `redactURL` / `sanitizeReqErr`，在包装前把查询串替换为 `xxx`，同时保留主机、路径与错误类别（超时 / 连接拒绝等）以便排障。新增回归测试 `TestGetJSONNetworkErrorNoSecret`、`TestRedactURL`、`TestSanitizeReqErr`。
- **构建链升级至维护期内版本**：`Dockerfile` 由 `golang:1.21-alpine` / `alpine:3.19`（均已 EOL）升级为 `golang:1.23-alpine` / `alpine:3.20`；GitHub Actions 与 Gitee Go 流水线的 Go 版本同步升至 `1.23`。`go.mod` 的 `go 1.21` 作为最低版本声明保持不变。
- **CI 测试启用竞态检测**：GitHub Actions 的测试步骤改为 `go test -race`，用于提前暴露 token 缓存等并发路径的数据竞争。
- **`/metrics` 方法限制**：与 `/healthz` 对齐，仅响应 `GET` / `HEAD`，其余方法返回 `405` 并带 `Allow` 头。
- **启动日志顺序修正**：改为先 `net.Listen` 绑定端口、成功后再打印「启动」与「配置摘要」，端口被占用时直接输出 `监听端口失败` 并以非零码退出，不再先打出误导性的启动成功日志。

## v3.2.2 — 修复配置校验 fail-fast 盲区 + CI 验证闭环

- **修复 `LOGIN_PATH` 无斜杠输入被静默纠正**：`loadConfig()` 在加载时即对 `LOGIN_PATH` / `CAS_LOGIN_PATH` / `CAS_VALIDATE_PATH` 调用 `normalizePath` 自动补斜杠，导致后续路径校验读到的已是规范化后的值，`LOGIN_PATH=login` 这类非法输入被静默纠正成 `/login`、绕过 fail-fast。改为校验原始环境变量值，将「校验」与「规范化」分离，恢复 fail-fast 语义。
- **CI 验证闭环**：新增 Gitee Go 流水线（`.workflow/ci.yml`，`step: build@golang` 语法），在远端完成 `gofmt` / `go vet` / `go test` / `go build` 的实测验证，抓出上述静态审查未暴露的 bug；所有单元测试通过。
- 补充 `.gitattributes`（统一 LF 换行符）与 `.gitignore`（排除 `.workbuddy/`）。

## v3.2.1 — 消除包级可变状态与启动错误处理规范化

- **API 基址改为依赖注入**：删除 `wecomAPIBase` / `exmailAPIBase` 两个包级可变全局变量，改为常量 `defaultWecomAPIBase` / `defaultExmailAPIBase`，通过 `wecomResolver.apiBase` / `exmailClient.apiBase` 字段注入。消除「将来测试加 `t.Parallel()` 会触发数据竞争」的技术债；`exmailClient` 结构体同时封装企业邮的 client / cfg / cache 依赖。
- **启动错误处理规范化**：`main.go` 中 `ListenAndServe` 失败不再在 goroutine 内 `os.Exit(1)`，改为通过 `errCh` 回传主流程，由 `select` 统一处理，保证 `defer` 清理逻辑不被跳过。
- **测试重构**：`withWecomServer` / `withExmailServer` 等基于全局变量注入的 helper 改为返回 `apiBase` 字符串，测试通过结构体字段注入 mock 地址。
- **check-env 加固**：识别 corpid 占位符 `ww_xxxxxxxxxxxx` 未被填写，实现真正的 fail-fast。

## v3.2.0 — 安全边界加固与并发刷新收敛

- **账号禁用拦截**：`handleLogin` 在换取一次性登录链接前校验账号状态，`status=2`（已禁用）/`5`（退出企业）直接兜底跳转，不再为失效账号发放登录凭据；未激活（`4`）与未知（`0`）暂不拦截，避免通讯录未回填 status 的学校误伤正常成员。
- **并发刷新 singleflight**：`tokenCache` 新增 `lockRefresh` 刷新锁，企业微信与企业邮的 `accessToken` 均在「二次 get 检查 + 串行刷新」模式下收敛并发刷新，避免 token 失效瞬间高并发请求各自刷 token 造成上游惊群与限流。
- **健康检查方法校验**：`/healthz` 仅响应 `GET` / `HEAD`，其余方法返回 `405`。
- **Prometheus 指标转义修正**：`mailcas_build_info` 的 label 输出由 `%q` 改为 `promLabel`，只做 Prometheus 认可的三类转义（`\\`、`\"`、`\n`），避免 version/commit 含特殊字符时产生不符合规范的输出。
- **CI 格式检查强制化**：gofmt 检查由「仅提示」改为未格式化即 `exit 1`，阻止格式问题进入主干。
- **测试覆盖**：新增 `TestTokenCacheConcurrentRefresh`（并发刷新只请求上游一次）、`TestLoginFlowAccountDisabled`（禁用账号拦截）、`TestHealthzMethodNotAllowed`、`TestPromLabel`。

## v3.1.0 — 企业微信映射链路实战优化（真实部署踩坑沉淀）

- **错误码可操作化**：新增 `wecomErrHint`，把企业微信常见错误码（`60020` IP 白名单、`48009` 权限、`60111` userid 不存在等）翻译成可直接照做的中文排查提示，直接写入日志，降低学校运维排查门槛。
- **secret 选型纠正**：文档与配置注释全面纠正——读取 `biz_mail` 应使用**「自建应用」secret**，而非「通讯录同步」secret（企业微信自 2022 年起已禁止通讯录同步 secret 从新增 IP 读通讯录，报 `48009`）。
- **上线前自检清单**：`docs/02-部署指南.md` 新增第 7 节「上线前自检清单」，把端口绑定（`127.0.0.1` vs `0.0.0.0`）、安全组、域名/IP 拼写、Casdoor service 登记、企业微信可信 IP 等高频坑逐项列出。
- **测试覆盖**：新增 `TestWecomErrHint`，固化关键错误码必须有可操作提示的约束。
- **安全**：`.env.test` 移除真实明文 secret，并在 `.gitignore` 中排除，避免凭据泄露。

## v3.0.0 — 面向任意学校交付的重设计版本

- **代码健壮性与安全加固**：
  - 新增 panic 恢复中间件（`recoverMiddleware`），单个请求异常不再拖垮进程；
  - 修复 `LOGIN_PATH="/"` 时的路由丢失问题，根路径与登录入口统一处理；
  - 新增 `LOGIN_PATH` 与内建端点（`/healthz`、`/metrics`）的冲突校验；
  - CAS XML 改用 `xml.Decoder` 严格模式解析，并显式说明 Go 标准库对 XXE 的天然免疫；
  - URL 校验改用 `url.Parse`，彻底拒绝 `http://` 这类残缺值；
  - `healthz` 响应补充 `Cache-Control: no-store`。
- **部署与工程规范**：
  - `docker-compose.yml` healthcheck 明确使用 busybox 自带的 `wget`，避免额外依赖；
  - `Makefile` 的 `run` 目标增加 `.env` 存在性检查；
  - `.gitignore` / `.dockerignore` 规范化。
- **文档重写（通用化）**：
  - 去除所有特定学校（华南农大 / NFU）与旧 PHP 系统专属内容；
  - 新增 `docs/03-接入验收清单.md`，替换原「旧服务器切换方案」，面向新学校接入；
  - README、配置参考、开发指南、部署指南、运维排障统一为通用表述。

## v2.2.0 — 定位收敛为单校独立部署 + 轻量化与可观测性优化

- **部署形态收敛**：明确定位为「每校下载项目、在自己服务器用 docker compose 单实例部署」，不实现多校共用服务器。
- **安全加固**：只读根文件系统、tmpfs、cap_drop、no-new-privileges、非 root 运行。
- **可观测性**：构建版本注入、`mailcas_build_info` 指标。

## v2.1.0 — 生产就绪加固与可观测性

- **安全加固**：302 统一加 `Cache-Control: no-store`，脱敏配置摘要。
- **可观测性**：新增 `/metrics`。

## v2.0.0 — 通用化与工程规范化

- **去硬编码**：移除学校专属默认值，全部配置驱动。
- **可插拔映射**：`MailResolver` 接口与工厂。
- **单元测试**：配置、CAS、映射、企业邮、完整链路测试。

## v1.0.0 — 初版

- 用 Go 标准库实现 CAS 2.0 登录、企业微信通讯录取 `biz_mail`、腾讯企业邮 `get_login_url`、302 跳转、token 缓存、健康检查与 Docker 部署。

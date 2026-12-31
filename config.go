package main

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Config 保存服务运行所需的全部配置，均来自环境变量。
// 设计原则：代码里不含任何学校专属默认值，学校差异全部通过配置注入；
// 敏感凭据不写入代码、不写入日志，仅通过环境变量或 .env 注入。
type Config struct {
	SchoolName string // 学校标识，仅用于日志区分（可选，例如 "example"）

	ListenAddr    string // HTTP 监听地址，如 ":8080"
	PublicBaseURL string // 本服务对外基址，如 https://mailcas.example.edu.cn（构造 CAS service 用）
	LoginPath     string // 本服务登录/回调路由，同时作为 CAS service URL 的路径后缀，如 "/login"

	CASBaseURL      string // CAS 认证中心基址，如 https://auth.example.edu.cn
	CASLoginPath    string // CAS 登录路径，如 "/login" 或 "/cas/login"
	CASValidatePath string // CAS 票据校验路径，如 "/serviceValidate" 或 "/cas/serviceValidate"

	MailResolver string // 工号->邮箱映射来源：wecom_oauth（OAuth2 成员授权 + 自建映射表，方案 C，默认）/ external_db（校方现成中间库）/ wecom（通讯录 user/get，已失效仅保留兼容）

	WecomCorpID         string // 企业微信 corpid
	WecomSecret         string // 企业微信自建应用 secret（wecom_oauth/external_db 模式调 OAuth 接口 / wecom 模式读通讯录）
	WecomUserIDTemplate string // 工号到企业微信 userid 的模板，'{uid}' 代表 CAS 工号
	WecomMailField      string // 从通讯录成员取哪个邮箱字段：biz_mail / email（仅 wecom 模式；该模式已取不到敏感字段）

	// WecomSendAuthMessage：非企微客户端访问且需要授权时，是否通过企微应用消息
	// 把授权卡片推送给本人（默认 true）。wecom_oauth 与 external_db 共用。
	WecomSendAuthMessage bool

	// ---- 以下 OAuth 授权链路配置（wecom_oauth 与 external_db 共用） ----

	WecomAgentID          int           // 自建应用 agentid（snsapi_privateinfo 下必填）
	MySQLDSN              string        // 映射库 DSN，如 user:pass@tcp(host:3306)/mailcas?parseTime=true（绝不写入日志）
	MySQLLoc              string        // DSN 解析出的时区（仅用于启动告警，不含密码），默认 UTC
	WecomCallbackPath     string        // OAuth 回调路由，默认 /wecom/callback
	WecomStateTTL         time.Duration // 授权 state 有效期（一次性），默认 300s
	WecomMappingTTL       time.Duration // 映射新鲜度：超龄重新授权；0 = 不过期（靠自愈机制）
	WecomMailAllowDomains []string      // biz_mail 域名白名单（学校企业邮域名），空 = 仅基本格式校验并告警
	WecomAPIBase          string        // 企微 API 基址，默认 https://qyapi.weixin.qq.com/cgi-bin（测试可注入）
	WecomAuthorizeBase    string        // 授权页基址，默认 https://open.weixin.qq.com（测试可注入）

	// ---- 以下仅 MAIL_RESOLVER=external_db（校方中间库）使用 ----

	ExtDBDSN            string           // 中间库 DSN（绝不写入日志）；不要求 parseTime（本模式不读 DATETIME 列）
	ExtDBLoc            string           // DSN 解析出的时区（仅用于日志，不含密码）
	ExtUserTable        string           // 人员表名，默认 user（必须是安全标识符）
	ExtSSOTable         string           // SSO 状态侧表名，默认 exmail_sso（必须是安全标识符）
	ExtAllowedStatuses  []int            // 允许登录的 status 值，默认 [1]（1正常；2离职 3退学 拒绝）
	ExtMailAllowDomains []string         // 邮箱域名白名单，**精确匹配**，必填（客户要求只允许固定域名）
	ExtRoleDomainMap    map[int][]string // 可选：身份 -> 允许域名，用于交叉校验防串号
	ExtMailMaxLen       int              // 邮箱长度上限，对齐 user.mail 列宽，默认 50
	ExtTrackLastCheck   bool             // 是否每次成功登录后更新侧表 last_check，默认 false（避免无谓写库）
	ErrorPageURL        string           // 可选：业务错误的自定义错误页；空 = 使用内置错误页

	ExmailCorpID string // 腾讯企业邮 corpid
	ExmailSecret string // 企业邮 login_secret（用于 get_login_url）

	FallbackURL    string        // 任何环节失败时的兜底跳转地址
	HTTPTimeout    time.Duration // 单次上游 HTTP 请求超时
	TokenCacheSkew time.Duration // token 提前过期时间，避免临界失效
	LogLevel       string        // debug / info / warn / error
}

// serviceURL 返回注册给 CAS 的服务地址。
// 固定为 PUBLIC_BASE_URL + LOGIN_PATH，保证 login 跳转与 serviceValidate 校验
// 使用完全一致的 service 参数（CAS 协议要求二者严格相等）。
func (c *Config) serviceURL() string {
	return c.PublicBaseURL + c.LoginPath
}

// casLoginRedirect 返回将浏览器重定向到 CAS 登录页的 URL。
func (c *Config) casLoginRedirect() string {
	return c.CASBaseURL + c.CASLoginPath + "?service=" + url.QueryEscape(c.serviceURL())
}

// loadConfig 从环境变量加载并校验全部配置。
// 任何必填项缺失或非法值都会返回错误，调用方据此 fail fast 拒绝启动。
func loadConfig() (*Config, error) {
	cfg := &Config{
		SchoolName:      getEnv("SCHOOL_NAME", ""),
		ListenAddr:      getEnv("LISTEN_ADDR", ":8080"),
		PublicBaseURL:   strings.TrimRight(getEnv("PUBLIC_BASE_URL", ""), "/"),
		LoginPath:       normalizePath(getEnv("LOGIN_PATH", "/login")),
		CASBaseURL:      strings.TrimRight(getEnv("CAS_BASE_URL", ""), "/"),
		CASLoginPath:    normalizePath(getEnv("CAS_LOGIN_PATH", "/login")),
		CASValidatePath: normalizePath(getEnv("CAS_VALIDATE_PATH", "/serviceValidate")),
		// 默认 wecom_oauth（方案 C）：企业微信敏感字段（biz_mail/email 等）一律需成员
		// OAuth2 授权，通讯录 user/get 对新老应用均不再返回，wecom 模式已不可用。
		MailResolver:          strings.ToLower(getEnv("MAIL_RESOLVER", "wecom_oauth")),
		WecomCorpID:           getEnv("WXWORK_CORPID", ""),
		WecomSecret:           getEnv("WXWORK_CONTACT_SECRET", ""),
		WecomUserIDTemplate:   getEnv("WXWORK_USERID_TEMPLATE", "{uid}"),
		WecomMailField:        strings.ToLower(getEnv("WXWORK_MAIL_FIELD", "biz_mail")),
		WecomCallbackPath:     normalizePath(getEnv("WXWORK_CALLBACK_PATH", "/wecom/callback")),
		WecomSendAuthMessage:  parseBool(getEnv("WXWORK_SEND_AUTH_MESSAGE", "true")),
		WecomAPIBase:          strings.TrimRight(getEnv("WXWORK_API_BASE", defaultWecomAPIBase), "/"),
		WecomAuthorizeBase:    strings.TrimRight(getEnv("WXWORK_AUTHORIZE_BASE", defaultWecomAuthorizeBase), "/"),
		WecomMailAllowDomains: parseList(getEnv("WXWORK_MAIL_ALLOW_DOMAINS", "")),
		ExmailCorpID:          getEnv("EXMAIL_CORPID", ""),
		ExmailSecret:          getEnv("EXMAIL_LOGIN_SECRET", ""),
		FallbackURL:           getEnv("FALLBACK_URL", ""),
		LogLevel:              strings.ToLower(getEnv("LOG_LEVEL", "info")),

		// ---- external_db（校方中间库）----
		ExtDBDSN:            getEnv("EXT_DB_DSN", ""),
		ExtUserTable:        getEnv("EXT_USER_TABLE", "user"),
		ExtSSOTable:         getEnv("EXT_SSO_TABLE", "exmail_sso"),
		ExtMailAllowDomains: parseList(getEnv("EXT_MAIL_ALLOW_DOMAINS", "")),
		ExtTrackLastCheck:   parseBool(getEnv("EXT_TRACK_LAST_CHECK", "false")),
		ErrorPageURL:        strings.TrimRight(getEnv("ERROR_PAGE_URL", ""), "/"),
	}

	// 数值项解析
	skewSec, err := strconv.Atoi(getEnv("TOKEN_CACHE_SKEW_SEC", "200"))
	if err != nil || skewSec < 0 {
		return nil, fmt.Errorf("TOKEN_CACHE_SKEW_SEC 必须是非负整数")
	}
	cfg.TokenCacheSkew = time.Duration(skewSec) * time.Second

	timeoutSec, err := strconv.Atoi(getEnv("HTTP_TIMEOUT_SEC", "10"))
	if err != nil || timeoutSec <= 0 {
		return nil, fmt.Errorf("HTTP_TIMEOUT_SEC 必须是正整数")
	}
	cfg.HTTPTimeout = time.Duration(timeoutSec) * time.Second

	// ---- wecom_oauth（方案 C）相关数值项 ----
	// agentid 在 snsapi_privateinfo 授权下必填；非 oauth 模式允许不填（0）。
	agentID, err := strconv.Atoi(getEnv("WXWORK_AGENTID", "0"))
	if err != nil || agentID < 0 {
		return nil, fmt.Errorf("WXWORK_AGENTID 必须是非负整数")
	}
	cfg.WecomAgentID = agentID

	stateTTLSec, err := strconv.Atoi(getEnv("WXWORK_STATE_TTL_SEC", "300"))
	if err != nil || stateTTLSec <= 0 {
		return nil, fmt.Errorf("WXWORK_STATE_TTL_SEC 必须是正整数")
	}
	cfg.WecomStateTTL = time.Duration(stateTTLSec) * time.Second

	mappingTTLDays, err := strconv.Atoi(getEnv("WXWORK_MAPPING_TTL_DAYS", "0"))
	if err != nil || mappingTTLDays < 0 {
		return nil, fmt.Errorf("WXWORK_MAPPING_TTL_DAYS 必须是非负整数（0 = 映射不过期，靠自愈机制）")
	}
	cfg.WecomMappingTTL = time.Duration(mappingTTLDays) * 24 * time.Hour

	cfg.MySQLDSN = getEnv("MYSQL_DSN", "")

	// ---- external_db（校方中间库）数值与映射项 ----
	maxLen, err := strconv.Atoi(getEnv("EXT_MAIL_MAX_LEN", "50"))
	if err != nil || maxLen <= 0 || maxLen > 255 {
		return nil, fmt.Errorf("EXT_MAIL_MAX_LEN 必须是 1~255 的整数（应与中间库 mail 列宽度一致，默认 50）")
	}
	cfg.ExtMailMaxLen = maxLen

	statuses, err := parseIntList(getEnv("EXT_ALLOWED_STATUS", "1"))
	if err != nil {
		return nil, fmt.Errorf("EXT_ALLOWED_STATUS 必须是非负整数列表（逗号分隔），默认 1：%w", err)
	}
	cfg.ExtAllowedStatuses = statuses

	if raw := getEnv("EXT_ROLE_DOMAIN_MAP", ""); raw != "" {
		m, err := parseRoleDomainMap(raw)
		if err != nil {
			return nil, err
		}
		cfg.ExtRoleDomainMap = m
	}

	// 必填项校验：缺失则启动失败（fail fast），避免带着空密钥或误连默认学校上线
	required := map[string]string{
		"PUBLIC_BASE_URL":       cfg.PublicBaseURL,
		"CAS_BASE_URL":          cfg.CASBaseURL,
		"FALLBACK_URL":          cfg.FallbackURL,
		"WXWORK_CORPID":         cfg.WecomCorpID,
		"WXWORK_CONTACT_SECRET": cfg.WecomSecret,
		"EXMAIL_CORPID":         cfg.ExmailCorpID,
		"EXMAIL_LOGIN_SECRET":   cfg.ExmailSecret,
	}
	for name, val := range required {
		if val == "" {
			return nil, fmt.Errorf("缺少必填环境变量 %s", name)
		}
	}

	// URL 格式校验：必须是可解析的绝对 http/https URL
	for name, val := range map[string]string{
		"PUBLIC_BASE_URL": cfg.PublicBaseURL,
		"CAS_BASE_URL":    cfg.CASBaseURL,
		"FALLBACK_URL":    cfg.FallbackURL,
	} {
		if err := validateHTTPURL(name, val); err != nil {
			return nil, err
		}
	}

	// 路径校验：三个路径项必须以 / 开头。
	// 注意：loadConfig 顶部已对它们做过 normalizePath（会自动补斜杠），
	// 因此这里必须校验「原始环境变量值」而非规范化后的值，否则像
	// LOGIN_PATH=login 这样的非法输入会被静默纠正成 /login，绕过 fail-fast。
	for name, val := range map[string]string{
		"LOGIN_PATH":        getEnv("LOGIN_PATH", "/login"),
		"CAS_LOGIN_PATH":    getEnv("CAS_LOGIN_PATH", "/login"),
		"CAS_VALIDATE_PATH": getEnv("CAS_VALIDATE_PATH", "/serviceValidate"),
	} {
		if !strings.HasPrefix(val, "/") {
			return nil, fmt.Errorf("%s 必须以 / 开头", name)
		}
	}

	// LOGIN_PATH 不能与内建端点冲突
	if isReservedPath(cfg.LoginPath) {
		return nil, fmt.Errorf("LOGIN_PATH 不能为内建端点 %s", cfg.LoginPath)
	}

	// 映射来源与字段白名单校验
	switch cfg.MailResolver {
	case "wecom":
		// 通讯录模式（已失效，仅保留历史兼容）：字段白名单仍生效。
		// 敏感字段一律需成员 OAuth2 授权（含 2022-06-20 前创建的存量应用），
		// 该模式实际取不到邮箱，newServer 会输出弃用告警。
		if cfg.WecomMailField != "biz_mail" && cfg.WecomMailField != "email" {
			return nil, fmt.Errorf("不支持的 WXWORK_MAIL_FIELD=%q，仅支持 biz_mail / email", cfg.WecomMailField)
		}
	case "wecom_oauth":
		// 方案 C：映射库与 agentid 必填，回调路由不得与既有路由冲突
		if cfg.MySQLDSN == "" {
			return nil, fmt.Errorf("MAIL_RESOLVER=wecom_oauth 必须配置 MYSQL_DSN（映射库连接串）")
		}
		if err := validateMySQLDSN(cfg); err != nil {
			return nil, err
		}
		if cfg.WecomAgentID <= 0 {
			return nil, fmt.Errorf("MAIL_RESOLVER=wecom_oauth 必须配置 WXWORK_AGENTID（snsapi_privateinfo 授权下 agentid 必填）")
		}
		if cfg.WecomCallbackPath == cfg.LoginPath || isReservedPath(cfg.WecomCallbackPath) {
			return nil, fmt.Errorf("WXWORK_CALLBACK_PATH 不能与 LOGIN_PATH 或内建端点冲突：%s", cfg.WecomCallbackPath)
		}
		if err := validateHTTPURL("WXWORK_API_BASE", cfg.WecomAPIBase); err != nil {
			return nil, err
		}
		if err := validateHTTPURL("WXWORK_AUTHORIZE_BASE", cfg.WecomAuthorizeBase); err != nil {
			return nil, err
		}
		for _, h := range cfg.WecomMailAllowDomains {
			if strings.ContainsAny(h, "/:@ \t") {
				return nil, fmt.Errorf("WXWORK_MAIL_ALLOW_DOMAINS 只能填域名（不含协议、端口与路径），非法项：%q", h)
			}
		}
	case "external_db":
		// 校方中间库：OAuth 链路必填项与 wecom_oauth 相同，存储改为外部库。
		if cfg.ExtDBDSN == "" {
			return nil, fmt.Errorf("MAIL_RESOLVER=external_db 必须配置 EXT_DB_DSN（中间库连接串）")
		}
		if err := validateExtDBDSN(cfg); err != nil {
			return nil, err
		}
		if cfg.WecomAgentID <= 0 {
			return nil, fmt.Errorf("MAIL_RESOLVER=external_db 必须配置 WXWORK_AGENTID（snsapi_privateinfo 授权下 agentid 必填）")
		}
		if cfg.WecomCallbackPath == cfg.LoginPath || isReservedPath(cfg.WecomCallbackPath) {
			return nil, fmt.Errorf("WXWORK_CALLBACK_PATH 不能与 LOGIN_PATH 或内建端点冲突：%s", cfg.WecomCallbackPath)
		}
		if err := validateHTTPURL("WXWORK_API_BASE", cfg.WecomAPIBase); err != nil {
			return nil, err
		}
		if err := validateHTTPURL("WXWORK_AUTHORIZE_BASE", cfg.WecomAuthorizeBase); err != nil {
			return nil, err
		}
		// 表名会被拼进 SQL（无法用占位符），必须严格白名单校验。
		if !isSafeIdentifier(cfg.ExtUserTable) {
			return nil, fmt.Errorf("EXT_USER_TABLE 必须是安全标识符（仅字母/数字/下划线，不以数字开头，≤64 字符）：%q", cfg.ExtUserTable)
		}
		if !isSafeIdentifier(cfg.ExtSSOTable) {
			return nil, fmt.Errorf("EXT_SSO_TABLE 必须是安全标识符（仅字母/数字/下划线，不以数字开头，≤64 字符）：%q", cfg.ExtSSOTable)
		}
		if cfg.ExtUserTable == cfg.ExtSSOTable {
			return nil, fmt.Errorf("EXT_USER_TABLE 与 EXT_SSO_TABLE 不能是同一张表")
		}
		// 域名白名单必填：客户要求「不是本校域名则报错」，留空等于放弃这层校验。
		if len(cfg.ExtMailAllowDomains) == 0 {
			return nil, fmt.Errorf("MAIL_RESOLVER=external_db 必须配置 EXT_MAIL_ALLOW_DOMAINS（邮箱域名白名单，精确匹配，逗号分隔）")
		}
		for _, h := range cfg.ExtMailAllowDomains {
			if strings.ContainsAny(h, "/:@ \t") {
				return nil, fmt.Errorf("EXT_MAIL_ALLOW_DOMAINS 只能填域名（不含协议、端口与路径），非法项：%q", h)
			}
		}
		if cfg.ErrorPageURL != "" {
			if err := validateHTTPURL("ERROR_PAGE_URL", cfg.ErrorPageURL); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("不支持的 MAIL_RESOLVER=%q，仅支持 wecom / wecom_oauth / external_db", cfg.MailResolver)
	}
	if !strings.Contains(cfg.WecomUserIDTemplate, "{uid}") {
		return nil, fmt.Errorf("WXWORK_USERID_TEMPLATE 必须包含占位符 {uid}")
	}
	if !isValidLogLevel(cfg.LogLevel) {
		return nil, fmt.Errorf("不支持的 LOG_LEVEL=%q", cfg.LogLevel)
	}
	return cfg, nil
}

// isReservedPath 判断路径是否为内建端点（不可被 LOGIN_PATH / 回调路由占用）。
func isReservedPath(p string) bool {
	switch p {
	case "/healthz", "/readyz", "/metrics":
		return true
	default:
		return false
	}
}

// validateMySQLDSN 用驱动自身解析 DSN，确保格式合法且**必须开启 parseTime**，
// 并把解析出的时区写入 cfg.MySQLLoc（仅用于启动告警）。
//
// 为什么强制 parseTime=true：映射表 updated_at 是 DATETIME，驱动默认以 []byte
// 返回，Lookup 扫描进 time.Time 会直接报错——表现为「每一次登录都失败并兜底」，
// 而日志只有一句「查询邮箱映射失败」，运维几乎无法定位。因此在启动阶段 fail fast，
// 把这个必然故障提前到配置校验。
//
// 错误信息绝不回显 DSN（其中含数据库密码）；驱动自身的报错也不含 DSN 内容。
func validateMySQLDSN(cfg *Config) error {
	dsnCfg, err := mysql.ParseDSN(cfg.MySQLDSN)
	if err != nil {
		return fmt.Errorf("MYSQL_DSN 格式非法（%v）；正确示例：user:pass@tcp(host:3306)/mailcas?parseTime=true&loc=Local&timeout=5s", err)
	}
	if !dsnCfg.ParseTime {
		return fmt.Errorf("MYSQL_DSN 必须包含 parseTime=true：映射表的 DATETIME 字段需读入时间类型，" +
			"缺少该参数会导致所有登录在查询映射时失败并兜底")
	}
	if dsnCfg.Loc != nil {
		cfg.MySQLLoc = dsnCfg.Loc.String()
	} else {
		cfg.MySQLLoc = "UTC"
	}
	return nil
}

// validateExtDBDSN 用驱动自身解析中间库 DSN，确保格式合法。
//
// 与 MYSQL_DSN 的关键差异：**不强制 parseTime**。
// 本模式只读 uid/mail/status/role/sso_state 五列，全部是字符串与整数，
// 不读取任何 DATETIME 列，因此不存在「扫描进 time.Time 失败」的陷阱。
// 强制要求反而会让校方按常规习惯写的 DSN 被无故拒绝。
//
// 错误信息绝不回显 DSN（其中含数据库密码）；驱动自身的报错也不含 DSN 内容。
func validateExtDBDSN(cfg *Config) error {
	dsnCfg, err := mysql.ParseDSN(cfg.ExtDBDSN)
	if err != nil {
		return fmt.Errorf("EXT_DB_DSN 格式非法（%v）；正确示例：user:pass@tcp(host:3306)/portal8?timeout=5s", err)
	}
	if dsnCfg.DBName == "" {
		return fmt.Errorf("EXT_DB_DSN 必须指定数据库名（例如 /portal8）")
	}
	if dsnCfg.Loc != nil {
		cfg.ExtDBLoc = dsnCfg.Loc.String()
	} else {
		cfg.ExtDBLoc = "UTC"
	}
	return nil
}

// validateHTTPURL 校验 URL 必须是 http/https 绝对地址，且主机名非空。
// 相比仅检查前缀，这里用 url.Parse 彻底拒绝 "http://" 这类残缺值。
func validateHTTPURL(name, val string) error {
	u, err := url.Parse(val)
	if err != nil {
		return fmt.Errorf("%s 不是合法的 URL: %v", name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s 必须以 http:// 或 https:// 开头", name)
	}
	if u.Host == "" {
		return fmt.Errorf("%s 缺少主机名", name)
	}
	return nil
}

// isValidLogLevel 判断日志级别是否在允许范围内。
func isValidLogLevel(lv string) bool {
	switch lv {
	case "debug", "info", "warn", "error":
		return true
	default:
		return false
	}
}

// normalizePath 保证路径以 / 开头，并去掉尾部斜杠（根路径 "/" 除外）。
func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

// summary 返回脱敏后的关键配置摘要，供启动日志核对"是否填对了学校"。
// 绝不输出任何 secret 与 MYSQL_DSN（含数据库密码），corpid 仅显示前后各 4 位。
func (c *Config) summary() []any {
	fields := []any{
		"school", c.SchoolName,
		"service_url", c.serviceURL(),
		"cas_login", c.CASBaseURL + c.CASLoginPath,
		"cas_validate", c.CASBaseURL + c.CASValidatePath,
		"resolver", c.MailResolver,
		"userid_template", c.WecomUserIDTemplate,
		"mail_field", c.WecomMailField,
		"fallback_url", c.FallbackURL,
		"wxwork_corpid", maskID(c.WecomCorpID),
		"exmail_corpid", maskID(c.ExmailCorpID),
		"http_timeout", c.HTTPTimeout.String(),
		"token_cache_skew", c.TokenCacheSkew.String(),
		"log_level", c.LogLevel,
	}
	if c.MailResolver == "wecom_oauth" {
		fields = append(fields,
			"wxwork_agentid", c.WecomAgentID,
			"wxwork_send_auth_message", c.WecomSendAuthMessage,
			"wecom_callback", c.WecomCallbackPath,
			"mysql", "configured", // 只标记已配置，绝不回显 DSN
			"state_ttl", c.WecomStateTTL.String(),
			"mapping_ttl", c.WecomMappingTTL.String(),
		)
		if len(c.WecomMailAllowDomains) > 0 {
			fields = append(fields, "mail_allow_domains", strings.Join(c.WecomMailAllowDomains, ","))
		}
	}
	if c.MailResolver == "external_db" {
		fields = append(fields,
			"wxwork_agentid", c.WecomAgentID,
			"wxwork_send_auth_message", c.WecomSendAuthMessage,
			"wecom_callback", c.WecomCallbackPath,
			"ext_db", "configured", // 只标记已配置，绝不回显 DSN（含密码）
			"ext_user_table", c.ExtUserTable,
			"ext_sso_table", c.ExtSSOTable,
			"ext_allowed_status", intListString(c.ExtAllowedStatuses),
			"ext_mail_max_len", c.ExtMailMaxLen,
			"ext_track_last_check", c.ExtTrackLastCheck,
			"state_ttl", c.WecomStateTTL.String(),
		)
		// 域名白名单在 external_db 下必填，直接输出便于核对是否填对学校域名。
		fields = append(fields, "ext_mail_allow_domains", strings.Join(c.ExtMailAllowDomains, ","))
		if len(c.ExtRoleDomainMap) > 0 {
			fields = append(fields, "ext_role_domain_map", roleDomainMapString(c.ExtRoleDomainMap))
		}
		if c.ErrorPageURL != "" {
			fields = append(fields, "error_page_url", c.ErrorPageURL)
		}
	}
	return fields
}

// intListString 把整数列表拼成逗号分隔字符串（仅用于日志摘要）。
func intListString(v []int) string {
	parts := make([]string, 0, len(v))
	for _, n := range v {
		parts = append(parts, strconv.Itoa(n))
	}
	return strings.Join(parts, ",")
}

// roleDomainMapString 把身份-域名映射拼成可读字符串（仅用于日志摘要）。
func roleDomainMapString(m map[int][]string) string {
	parts := make([]string, 0, len(m))
	for role, domains := range m {
		parts = append(parts, strconv.Itoa(role)+"="+strings.Join(domains, "|"))
	}
	return strings.Join(parts, ",")
}

// parseList 解析逗号分隔的列表（域名白名单等），去空白、去空项、去重（保留顺序）。
func parseList(s string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(s, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

// maskID 对 corpid 做脱敏，仅保留前后各 4 位，避免完整标识出现在日志中。
func maskID(s string) string {
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return def
}

// parseBool 解析布尔环境变量。仅接受 true/false（大小写不敏感），
// 其他值一律按 false 处理——开关类配置宁可不开，不可误开。
func parseBool(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "true")
}

// parseIntList 解析逗号分隔的非负整数列表，去空白、去空项、去重（保留顺序）。
func parseIntList(s string) ([]int, error) {
	var out []int
	seen := make(map[int]bool)
	for _, part := range strings.Split(s, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		n, err := strconv.Atoi(item)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("非法整数 %q", item)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("列表为空")
	}
	return out, nil
}

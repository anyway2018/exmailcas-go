package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// setValidConfig 注入一套通用（非任何真实学校）的合法必填配置，
// 并清空可选变量以避免宿主机环境变量干扰测试。
func setValidConfig(t *testing.T) {
	t.Helper()
	required := map[string]string{
		"PUBLIC_BASE_URL":       "https://mailcas.example.edu.cn",
		"CAS_BASE_URL":          "https://auth.example.edu.cn",
		"FALLBACK_URL":          "https://mail.example.edu.cn/",
		"WXWORK_CORPID":         "ww_example",
		"WXWORK_CONTACT_SECRET": "contact_secret_example",
		"EXMAIL_CORPID":         "ww_example",
		"EXMAIL_LOGIN_SECRET":   "login_secret_example",
		// 默认来源已改为 wecom_oauth（方案 C），其必填项一并注入
		"MYSQL_DSN":      "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=true",
		"WXWORK_AGENTID": "1000002",
	}
	for k, v := range required {
		t.Setenv(k, v)
	}
	for _, k := range []string{
		"SCHOOL_NAME", "LISTEN_ADDR", "LOGIN_PATH", "CAS_LOGIN_PATH",
		"CAS_VALIDATE_PATH", "MAIL_RESOLVER", "WXWORK_USERID_TEMPLATE",
		"WXWORK_MAIL_FIELD", "HTTP_TIMEOUT_SEC", "TOKEN_CACHE_SKEW_SEC", "LOG_LEVEL",
		"WXWORK_CALLBACK_PATH", "WXWORK_STATE_TTL_SEC",
		"WXWORK_MAPPING_TTL_DAYS", "WXWORK_MAIL_ALLOW_DOMAINS", "WXWORK_API_BASE",
		"WXWORK_AUTHORIZE_BASE",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadConfigValid(t *testing.T) {
	setValidConfig(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("期望加载成功，实际失败: %v", err)
	}
	if cfg.LoginPath != "/login" || cfg.CASLoginPath != "/login" || cfg.CASValidatePath != "/serviceValidate" {
		t.Fatalf("默认路径不符: %+v", cfg)
	}
	if cfg.MailResolver != "wecom_oauth" || cfg.WecomMailField != "biz_mail" || cfg.WecomUserIDTemplate != "{uid}" {
		t.Fatalf("默认映射配置不符（默认来源应为 wecom_oauth）: %+v", cfg)
	}
	if cfg.serviceURL() != "https://mailcas.example.edu.cn/login" {
		t.Fatalf("serviceURL 不符: %s", cfg.serviceURL())
	}
}

// TestLoadConfigNoSchoolDefaults 验证「代码中不含任何学校专属默认值」。
//
// 关键：必须**清空**相关环境变量后再断言，才能真正验证 fail-fast。
// 旧版先注入 example.edu.cn 再断言这些「刚注入的值」不含 nfu.edu.cn，
// 属于恒真断言——即使 config.go 硬编码了学校默认值也测不出来。
func TestLoadConfigNoSchoolDefaults(t *testing.T) {
	// 不调用 setValidConfig：完全清空，模拟「学校什么都没配」的场景
	for _, k := range []string{
		"PUBLIC_BASE_URL", "CAS_BASE_URL", "FALLBACK_URL",
		"WXWORK_CORPID", "WXWORK_CONTACT_SECRET", "EXMAIL_CORPID", "EXMAIL_LOGIN_SECRET",
		"SCHOOL_NAME", "LISTEN_ADDR", "LOGIN_PATH", "CAS_LOGIN_PATH",
		"CAS_VALIDATE_PATH", "MAIL_RESOLVER", "WXWORK_USERID_TEMPLATE",
		"WXWORK_MAIL_FIELD", "HTTP_TIMEOUT_SEC", "TOKEN_CACHE_SKEW_SEC", "LOG_LEVEL",
	} {
		t.Setenv(k, "")
	}

	// 任何一项缺失都必须拒绝启动，而不是回落到某个内置的默认学校地址
	cfg, err := loadConfig()
	if err == nil {
		t.Fatalf("必填项全为空时应拒绝启动，却加载成功: %+v", cfg)
	}

	// 逐项缺失也都必须报错（防止某一项被硬编码默认值兜底）
	for _, key := range []string{"PUBLIC_BASE_URL", "CAS_BASE_URL", "FALLBACK_URL"} {
		t.Run("missing_"+key, func(t *testing.T) {
			for _, k := range []string{
				"PUBLIC_BASE_URL", "CAS_BASE_URL", "FALLBACK_URL",
				"WXWORK_CORPID", "WXWORK_CONTACT_SECRET", "EXMAIL_CORPID", "EXMAIL_LOGIN_SECRET",
			} {
				t.Setenv(k, "")
			}
			// 只补齐除 key 之外的必填项
			fill := map[string]string{
				"PUBLIC_BASE_URL":       "https://a.example.edu.cn",
				"CAS_BASE_URL":          "https://cas.example.edu.cn",
				"FALLBACK_URL":          "https://mail.example.edu.cn/",
				"WXWORK_CORPID":         "ww1",
				"WXWORK_CONTACT_SECRET": "s1",
				"EXMAIL_CORPID":         "ww2",
				"EXMAIL_LOGIN_SECRET":   "s2",
			}
			for k, v := range fill {
				if k != key {
					t.Setenv(k, v)
				}
			}
			if _, err := loadConfig(); err == nil {
				t.Fatalf("缺少 %s 时应拒绝启动（不得回落默认值）", key)
			}
		})
	}
}

// TestConfigSummaryNoSecret 验证启动日志摘要绝不输出任何 secret。
func TestConfigSummaryNoSecret(t *testing.T) {
	const wecomSecret = "WXWORK_SECRET_SHOULD_NOT_LEAK"
	const exmailSecret = "EXMAIL_SECRET_SHOULD_NOT_LEAK"

	cfg := &Config{
		SchoolName:          "example",
		PublicBaseURL:       "https://mailcas.example.edu.cn",
		LoginPath:           "/login",
		CASBaseURL:          "https://auth.example.edu.cn",
		CASLoginPath:        "/login",
		CASValidatePath:     "/serviceValidate",
		MailResolver:        "wecom",
		WecomCorpID:         "ww1234567890abcdef",
		WecomSecret:         wecomSecret,
		WecomUserIDTemplate: "{uid}",
		WecomMailField:      "biz_mail",
		ExmailCorpID:        "wwabcdef1234567890",
		ExmailSecret:        exmailSecret,
		FallbackURL:         "https://mail.example.edu.cn/",
		HTTPTimeout:         10 * time.Second,
		TokenCacheSkew:      200 * time.Second,
		LogLevel:            "info",
	}

	// summary() 返回 []any，拼接成日志文本后检查
	parts := cfg.summary()
	var sb strings.Builder
	for i, p := range parts {
		if i > 0 {
			sb.WriteString(" ")
		}
		sb.WriteString(fmt.Sprint(p))
	}
	text := sb.String()

	if strings.Contains(text, wecomSecret) {
		t.Fatalf("配置摘要泄露了企业微信 secret: %s", text)
	}
	if strings.Contains(text, exmailSecret) {
		t.Fatalf("配置摘要泄露了企业邮 secret: %s", text)
	}
	// corpid 必须被脱敏，不得出现完整值
	if strings.Contains(text, cfg.WecomCorpID) {
		t.Fatalf("配置摘要泄露了完整 corpid: %s", text)
	}
	// 但关键排障字段应保留
	for _, want := range []string{"mailcas.example.edu.cn", "auth.example.edu.cn", "biz_mail"} {
		if !strings.Contains(text, want) {
			t.Errorf("配置摘要缺少关键字段 %q: %s", want, text)
		}
	}
}

func TestLoadConfigMissingRequired(t *testing.T) {
	for _, key := range []string{
		"PUBLIC_BASE_URL", "CAS_BASE_URL", "FALLBACK_URL",
		"WXWORK_CORPID", "WXWORK_CONTACT_SECRET", "EXMAIL_CORPID", "EXMAIL_LOGIN_SECRET",
	} {
		t.Run(key, func(t *testing.T) {
			setValidConfig(t)
			t.Setenv(key, "")
			if _, err := loadConfig(); err == nil {
				t.Fatalf("缺少 %s 应启动失败", key)
			}
		})
	}
}

func TestLoadConfigInvalidValues(t *testing.T) {
	cases := []struct {
		name, key, val string
	}{
		{"URL 无协议", "PUBLIC_BASE_URL", "mailcas.example.edu.cn"},
		{"URL 缺主机", "PUBLIC_BASE_URL", "https://"},
		{"CAS 无协议", "CAS_BASE_URL", "auth.example.edu.cn"},
		{"兜底无协议", "FALLBACK_URL", "mail.example.edu.cn"},
		{"路径无斜杠", "LOGIN_PATH", "login"},
		{"未知映射来源", "MAIL_RESOLVER", "ldap"},
		{"未知邮箱字段", "WXWORK_MAIL_FIELD", "mail"},
		{"模板缺占位符", "WXWORK_USERID_TEMPLATE", "stu001"},
		{"未知日志级别", "LOG_LEVEL", "trace"},
		{"超时非法", "HTTP_TIMEOUT_SEC", "0"},
		{"超时非数字", "HTTP_TIMEOUT_SEC", "abc"},
		{"skew 负数", "TOKEN_CACHE_SKEW_SEC", "-1"},
		{"DSN 缺 parseTime", "MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas"},
		{"DSN 显式关 parseTime", "MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=false"},
		{"DSN 格式非法", "MYSQL_DSN", "not-a-dsn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setValidConfig(t)
			// 邮箱字段白名单仅在 wecom（通讯录）模式下校验；
			// 默认来源已是 wecom_oauth，需显式切回 wecom 才能触发该项校验。
			if tc.key == "WXWORK_MAIL_FIELD" {
				t.Setenv("MAIL_RESOLVER", "wecom")
			}
			t.Setenv(tc.key, tc.val)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("%s=%q 应校验失败", tc.key, tc.val)
			}
		})
	}
}

func TestLoadConfigReservedPath(t *testing.T) {
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		t.Run(p, func(t *testing.T) {
			setValidConfig(t)
			t.Setenv("LOGIN_PATH", p)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("LOGIN_PATH=%s 与内建端点冲突，应校验失败", p)
			}
		})
		t.Run("callback"+p, func(t *testing.T) {
			setValidConfig(t)
			t.Setenv("WXWORK_CALLBACK_PATH", p)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("WXWORK_CALLBACK_PATH=%s 与内建端点冲突，应校验失败", p)
			}
		})
	}
}

// TestLoadConfigDSNParseTimeRequired 验证 MYSQL_DSN 必须带 parseTime=true。
//
// 背景：映射表 updated_at 是 DATETIME，驱动默认返回 []byte，Lookup 扫描进
// time.Time 必然报错——所有登录都会失败并兜底，而日志只有一句
// 「查询邮箱映射失败」。必须在启动阶段 fail fast，而不是留给学校去猜。
func TestLoadConfigDSNParseTimeRequired(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MYSQL_DSN", "user:SuperSecretPassw0rd@tcp(127.0.0.1:3306)/mailcas")
	_, err := loadConfig()
	if err == nil {
		t.Fatal("缺少 parseTime=true 的 DSN 应拒绝启动")
	}
	if !strings.Contains(err.Error(), "parseTime=true") {
		t.Errorf("错误信息应明确指出需要 parseTime=true，实际: %v", err)
	}
	if strings.Contains(err.Error(), "SuperSecretPassw0rd") {
		t.Fatalf("错误信息泄露了数据库密码: %v", err)
	}

	// 非法 DSN 同样拒绝启动，且同样不得回显密码
	t.Setenv("MYSQL_DSN", "user:SuperSecretPassw0rd@tcp(127.0.0.1:3306)")
	if _, err := loadConfig(); err == nil {
		t.Fatal("非法 DSN 应拒绝启动")
	} else if strings.Contains(err.Error(), "SuperSecretPassw0rd") {
		t.Fatalf("错误信息泄露了数据库密码: %v", err)
	}

	// 合法 DSN 通过，并记录时区供启动告警使用
	t.Setenv("MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=true&loc=Local")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("合法 DSN 应通过校验: %v", err)
	}
	if cfg.MySQLLoc != "Local" {
		t.Fatalf("应记录 DSN 时区 Local，实际 %q", cfg.MySQLLoc)
	}
}

func TestConfigurablePaths(t *testing.T) {
	setValidConfig(t)
	t.Setenv("LOGIN_PATH", "/sso")
	t.Setenv("CAS_LOGIN_PATH", "/cas/login")
	t.Setenv("CAS_VALIDATE_PATH", "/cas/serviceValidate")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.serviceURL() != "https://mailcas.example.edu.cn/sso" {
		t.Fatalf("serviceURL 未跟随 LOGIN_PATH: %s", cfg.serviceURL())
	}
	want := "https://auth.example.edu.cn/cas/login?service=https%3A%2F%2Fmailcas.example.edu.cn%2Fsso"
	if got := cfg.casLoginRedirect(); got != want {
		t.Fatalf("casLoginRedirect 不符: got=%s want=%s", got, want)
	}
}

func TestNormalizePath(t *testing.T) {
	cases := map[string]string{
		"":            "/",
		"/":           "/",
		"login":       "/login",
		"/login/":     "/login",
		"/cas/login/": "/cas/login",
	}
	for in, want := range cases {
		if got := normalizePath(in); got != want {
			t.Errorf("normalizePath(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestMaskID(t *testing.T) {
	if got := maskID("short"); got != "****" {
		t.Fatalf("短 id 应整体脱敏，实际 %q", got)
	}
	got := maskID("ww0123456789abcdef")
	if got != "ww01"+"****"+"cdef" {
		t.Fatalf("长 id 脱敏不符: %q", got)
	}
}

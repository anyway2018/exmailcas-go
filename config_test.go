package main

import (
	"strings"
	"testing"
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
	}
	for k, v := range required {
		t.Setenv(k, v)
	}
	for _, k := range []string{
		"SCHOOL_NAME", "LISTEN_ADDR", "LOGIN_PATH", "CAS_LOGIN_PATH",
		"CAS_VALIDATE_PATH", "MAIL_RESOLVER", "WXWORK_USERID_TEMPLATE",
		"WXWORK_MAIL_FIELD", "HTTP_TIMEOUT_SEC", "TOKEN_CACHE_SKEW_SEC", "LOG_LEVEL",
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
	if cfg.MailResolver != "wecom" || cfg.WecomMailField != "biz_mail" || cfg.WecomUserIDTemplate != "{uid}" {
		t.Fatalf("默认映射配置不符: %+v", cfg)
	}
	if cfg.serviceURL() != "https://mailcas.example.edu.cn/login" {
		t.Fatalf("serviceURL 不符: %s", cfg.serviceURL())
	}
}

func TestLoadConfigNoSchoolDefaults(t *testing.T) {
	setValidConfig(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	// 代码中不得残留任何学校专属默认值
	for _, field := range []string{cfg.CASBaseURL, cfg.FallbackURL, cfg.PublicBaseURL} {
		if strings.Contains(field, "nfu.edu.cn") {
			t.Fatalf("检测到学校专属默认值: %s", field)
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setValidConfig(t)
			t.Setenv(tc.key, tc.val)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("%s=%q 应校验失败", tc.key, tc.val)
			}
		})
	}
}

func TestLoadConfigReservedPath(t *testing.T) {
	for _, p := range []string{"/healthz", "/metrics"} {
		t.Run(p, func(t *testing.T) {
			setValidConfig(t)
			t.Setenv("LOGIN_PATH", p)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("LOGIN_PATH=%s 与内建端点冲突，应校验失败", p)
			}
		})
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

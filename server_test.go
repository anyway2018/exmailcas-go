package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestNewServerWecomDeprecationWarning 验证显式选用已失效的通讯录模式时，
// 启动日志必须输出弃用告警并指引迁移到 wecom_oauth（方案 C）。
// 背景：敏感字段（biz_mail/email 等）一律需成员 OAuth2 授权，
// 2022-06-20 之前创建的存量应用实测同样无法通过 user/get 取到邮箱。
func TestNewServerWecomDeprecationWarning(t *testing.T) {
	cfg := &Config{
		MailResolver:        "wecom",
		WecomCorpID:         "ww_example",
		WecomSecret:         "secret_example",
		WecomUserIDTemplate: "{uid}",
		WecomMailField:      "biz_mail",
		HTTPTimeout:         5 * time.Second,
		TokenCacheSkew:      200 * time.Second,
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	srv, err := newServer(cfg, logger)
	if err != nil {
		t.Fatalf("wecom 模式应仍可装配（仅告警不拒启动）: %v", err)
	}
	if srv.mapping != nil {
		t.Fatal("wecom 模式不应打开任何数据库连接")
	}
	out := buf.String()
	for _, want := range []string{"已失效", "wecom_oauth", "2022-06-20"} {
		if !strings.Contains(out, want) {
			t.Errorf("弃用告警应包含关键词 %q，实际日志: %s", want, out)
		}
	}
}

// TestLoadConfigWecomExplicitCompat 验证显式 MAIL_RESOLVER=wecom 仍可加载
// （历史兼容：不强制 MySQL/agentid），但默认值已是 wecom_oauth。
func TestLoadConfigWecomExplicitCompat(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MAIL_RESOLVER", "wecom")
	t.Setenv("MYSQL_DSN", "")
	t.Setenv("WXWORK_AGENTID", "0")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("显式 wecom 模式应仍可加载（兼容）: %v", err)
	}
	if cfg.MailResolver != "wecom" {
		t.Fatalf("显式配置未被尊重: %+v", cfg)
	}
}

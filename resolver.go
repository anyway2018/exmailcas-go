package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
)

// MailInfo 是映射结果：邮箱登录账号 + 账号状态（仅用于日志/审计）。
type MailInfo struct {
	Mail   string // 传给企业邮 get_login_url 的登录账号，如 user@example.edu.cn
	Status int    // 上游返回的账号状态，供日志审计，0 表示未知
}

// MailResolver 把 CAS 校验得到的身份标识（通常是工号）解析为邮箱登录账号。
// 不同学校的数据源可能不同（企业微信通讯录 / OAuth2 成员授权 / 自建接口 / 数据库等），
// 只需实现本接口并在 newMailResolver 中注册，主流程 handler 无需改动。
//
// 需要浏览器交互授权的实现（如 wecomOAuthResolver）额外实现 authorizationResolver
// 可选接口（见 wecom_oauth.go），主流程据此完成「302 授权页 -> 回调」闭环。
type MailResolver interface {
	Resolve(ctx context.Context, identity string) (MailInfo, error)
}

// newMailResolver 按配置选择映射实现。
// store 仅 wecom_oauth 模式需要（由 newServer 先行初始化并持有，供优雅关闭）；
// 其他模式传 nil。未来新增数据源时，在此增加 case 即可。
func newMailResolver(cfg *Config, client *http.Client, store mappingStore, logger *slog.Logger) (MailResolver, error) {
	switch cfg.MailResolver {
	case "wecom":
		return &wecomResolver{
			client:    client,
			cfg:       cfg,
			cache:     &tokenCache{},
			apiBase:   defaultWecomAPIBase,
			userIDTpl: cfg.WecomUserIDTemplate,
			mailField: cfg.WecomMailField,
		}, nil
	case "wecom_oauth":
		if store == nil {
			return nil, fmt.Errorf("MAIL_RESOLVER=wecom_oauth 需要 MySQL 映射存储（MYSQL_DSN）")
		}
		return &wecomOAuthResolver{
			client:        client,
			cfg:           cfg,
			cache:         &tokenCache{},
			store:         store,
			states:        newOAuthStateStore(cfg.WecomStateTTL, 10000),
			apiBase:       cfg.WecomAPIBase,
			authorizeBase: cfg.WecomAuthorizeBase,
			logger:        logger,
		}, nil
	default:
		return nil, fmt.Errorf("未注册的映射来源: %s", cfg.MailResolver)
	}
}

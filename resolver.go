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

// loginFailurePresenter 是 MailResolver 的**可选**扩展接口：
// 把「换取企业邮登录链接失败」转换为用户可读的业务错误。
//
// 为什么需要：默认实现对所有失败一律 302 到 FALLBACK_URL，用户只看到邮箱登录页、
// 只能反复重试。但「人员库里的邮箱在企业邮侧不存在」属确定性数据问题，
// 用户需要知道该找信息化部门，而不是无限重试。
//
// 返回 nil 表示「不打扰用户」，仍走兜底（网络抖动、限流等用户无法处理的情况）。
type loginFailurePresenter interface {
	PresentLoginFailure(loginErr error) error
}

// authMessageNotifier 是 MailResolver 的**可选**扩展接口：
// 需要授权且当前不是企业微信客户端时，把带一次性 state 的授权链接
// 通过企微应用消息推送给本人，避免外部浏览器直接跳授权页只看到
// 「请在企业微信客户端打开链接」。wecom_oauth 与 external_db 均实现
// （共用 oauthAPI.NotifyAuthorization）；失败时主流程退回 302 授权页。
type authMessageNotifier interface {
	NotifyAuthorization(ctx context.Context, uid, authURL string) error
}

// newMailResolver 按配置选择映射实现。
// store 仅 wecom_oauth 模式需要、extStore 仅 external_db 模式需要
// （均由 newServer 先行初始化并持有，供优雅关闭）；其他模式传 nil。
// 未来新增数据源时，在此增加 case 即可。
func newMailResolver(cfg *Config, client *http.Client, store mappingStore, extStore externalStore, logger *slog.Logger) (MailResolver, error) {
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
		return newWecomOAuthResolver(client, cfg, store, logger), nil
	case "external_db":
		if extStore == nil {
			return nil, fmt.Errorf("MAIL_RESOLVER=external_db 需要中间库存储（EXT_DB_DSN）")
		}
		return newExternalDBResolver(client, cfg, extStore, logger), nil
	default:
		return nil, fmt.Errorf("未注册的映射来源: %s", cfg.MailResolver)
	}
}

package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// defaultWecomAPIBase 为企业微信通讯录 API 的默认基址。
// 作为常量而非可变全局变量，测试通过 wecomResolver.apiBase 字段注入 httptest 地址，
// 避免包级可变状态在并发/并行测试下产生数据竞争。
const defaultWecomAPIBase = "https://qyapi.weixin.qq.com/cgi-bin"

type wecomTokenResp struct {
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

type wecomUserResp struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
	UserID  string `json:"userid"`
	Name    string `json:"name"`
	BizMail string `json:"biz_mail"` // 企业邮箱字段（腾讯企业邮账号）
	Email   string `json:"email"`    // 成员自定义邮箱字段
	Status  int    `json:"status"`   // 1=已激活 2=已禁用 4=未激活 5=退出企业
}

// wecomResolver 通过企业微信通讯录 API 把 CAS 工号解析为邮箱账号。
//
// ⚠ 已失效，仅保留历史兼容：企业微信敏感字段（biz_mail/email 等）一律需成员
// OAuth2 授权（snsapi_privateinfo，方案 C）。早期官方公告曾豁免 2022-06-20 前
// 创建的存量自建应用，但实测（2026-12）存量应用同样无法通过 user/get 取到邮箱。
// 新部署请使用 wecomOAuthResolver（MAIL_RESOLVER=wecom_oauth）。
type wecomResolver struct {
	client    *http.Client
	cfg       *Config
	cache     *tokenCache
	apiBase   string // 通讯录 API 基址，默认 defaultWecomAPIBase，测试可注入 httptest
	userIDTpl string
	mailField string
}

// Resolve 实现 MailResolver 接口。
func (r *wecomResolver) Resolve(ctx context.Context, identity string) (MailInfo, error) {
	userID := strings.ReplaceAll(r.userIDTpl, "{uid}", identity)
	mail, status, err := r.lookupMail(ctx, userID)
	if err != nil {
		return MailInfo{}, err
	}
	return MailInfo{Mail: mail, Status: status}, nil
}

// lookupMail 按 userid 查询成员邮箱，遇 token 失效自动刷新重试一次。
func (r *wecomResolver) lookupMail(ctx context.Context, userID string) (string, int, error) {
	var stale string // 上一轮被上游拒绝的 token；非空表示要求换取「不同于它」的新 token
	var lastErr error
	retried := false

	for attempt := 0; attempt < 2; attempt++ {
		token, err := r.accessToken(ctx, stale)
		if err != nil {
			return "", 0, err
		}
		u := buildURL(r.apiBase, "/user/get", map[string]string{
			"access_token": token,
			"userid":       userID,
		})
		var resp wecomUserResp
		if err := getJSON(ctx, r.client, u, &resp); err != nil {
			return "", 0, fmt.Errorf("企业微信 user/get: %w", err)
		}
		if resp.ErrCode == 0 {
			mail := resp.BizMail
			if r.mailField == "email" {
				mail = resp.Email
			}
			if strings.TrimSpace(mail) == "" {
				// 敏感字段（邮箱/企业邮箱等）一律需成员 OAuth2 授权，通讯录 user/get
				// 不再直接返回——与应用创建时间无关：早期公告豁免的 2022-06-20 前
				// 存量应用，实测同样取不到。此时成员资料页有企业邮箱也一样为空。
				return "", resp.ErrCode, fmt.Errorf(
					"企业微信 user/get 未返回 %s 字段（errcode=0）：邮箱/企业邮箱等敏感字段一律需成员 OAuth2 授权（snsapi_privateinfo），通讯录接口不再直接返回（含 2022-06-20 之前创建的存量应用，实测同样取不到）；请改用 MAIL_RESOLVER=wecom_oauth（方案 C：成员授权 + MySQL 映射），详见 https://developer.work.weixin.qq.com/document/path/90196",
					r.mailField)
			}
			return mail, resp.Status, nil
		}

		lastErr = fmt.Errorf("企业微信 user/get 失败 errcode=%d errmsg=%s（%s）",
			resp.ErrCode, resp.ErrMsg, wecomErrHint(resp.ErrCode))

		// token 无效/过期：记下被拒绝的 token，下一轮要求换取不同的新 token。
		// 并发场景下其他 goroutine 可能已经刷新过，accessToken 会据此复用而不重复打上游。
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			stale = token
			retried = true
			continue
		}
		break
	}

	// 走到这里只可能是 attempt=1 仍失败（或首次即非 token 类错误）。
	// 明确告知运维「已重试过」，避免误以为系统还会继续重试。
	if retried {
		return "", 0, fmt.Errorf("%w；已自动刷新 token 重试 1 次仍失败", lastErr)
	}
	return "", 0, lastErr
}

// accessToken 获取并缓存企业微信通讯录 access_token。
// stale 非空表示调用方手里的 token 已被上游拒绝，需要换取「不同于 stale」的新 token；
// 为空表示走常规路径，有缓存即用。
//
// 通过 lockRefresh 串行化上游 gettoken，配合二次 get 检查收敛并发刷新，
// 避免 token 失效瞬间高并发请求各自刷 token 造成惊群与限流。
//
// 关键：stale 路径同样必须参与二次检查。旧实现在 force=true 时跳过两次 get，
// 导致 N 个并发请求同时收到 42001 后全部强制刷新，lockRefresh 只串行化不收敛，
// 最终打出 N 次真实 gettoken（实测 20 并发 → 20 次）。现在改为比较 token 是否
// 已变化：首个 goroutine 刷新写入新 token 后，其余 goroutine 发现缓存里的 token
// 已不等于自己的 stale，直接复用，收敛为 1 次上游调用。
func (r *wecomResolver) accessToken(ctx context.Context, stale string) (string, error) {
	if stale == "" {
		if t := r.cache.get(); t != "" {
			return t, nil
		}
	}

	unlock := r.cache.lockRefresh()
	defer unlock()

	// 等待刷新锁期间，其他 goroutine 可能已写入新 token：
	// 常规路径直接复用；stale 路径仅当缓存 token 已不同于 stale 时复用，
	// 否则说明还没人刷新成功，本 goroutine 必须去打上游。
	if t := r.cache.get(); t != "" && t != stale {
		return t, nil
	}

	u := buildURL(r.apiBase, "/gettoken", map[string]string{
		"corpid":     r.cfg.WecomCorpID,
		"corpsecret": r.cfg.WecomSecret,
	})
	var resp wecomTokenResp
	if err := getJSON(ctx, r.client, u, &resp); err != nil {
		return "", fmt.Errorf("企业微信 gettoken: %w", err)
	}
	if resp.ErrCode != 0 || resp.AccessToken == "" {
		// 只记录 errcode，不记录 secret / token
		return "", fmt.Errorf("企业微信 gettoken 失败 errcode=%d errmsg=%s（%s）", resp.ErrCode, resp.ErrMsg, wecomErrHint(resp.ErrCode))
	}
	ttl := time.Duration(resp.ExpiresIn)*time.Second - r.cfg.TokenCacheSkew
	if ttl < 60*time.Second {
		ttl = 60 * time.Second
	}
	r.cache.set(resp.AccessToken, ttl)
	return resp.AccessToken, nil
}

// isTokenExpired 判断是否为 access_token 失效/过期相关错误码。
func isTokenExpired(errcode int) bool {
	switch errcode {
	case 40001, 40014, 42001:
		return true
	default:
		return false
	}
}

// wecomErrHint 把常见企业微信错误码翻译成可操作的排查提示，
// 直接写入日志，帮助运维快速定位（尤其是不熟悉企业微信后台的学校老师）。
func wecomErrHint(errcode int) string {
	switch errcode {
	case 60020:
		return "服务器出口 IP 未加入企业微信「企业可信 IP」白名单，请到对应应用/通讯录同步的「企业可信 IP」中配置该 IP"
	case 48009:
		return "当前 secret 无通讯录读取权限：通讯录同步 secret 从新增 IP 读通讯录已被企业微信禁用；请改用「自建应用」secret。注意：biz_mail 等敏感字段一律需成员 OAuth2 授权（新老应用均如此），建议改用 MAIL_RESOLVER=wecom_oauth（方案 C）"
	case 60111:
		return "userid 不存在：请检查 WXWORK_USERID_TEMPLATE 映射是否正确、该成员是否在应用可见范围内"
	case 40001, 40014, 42001:
		return "access_token 无效或过期"
	case 40003:
		return "无效的 userid，请检查映射模板拼接结果"
	case 40029:
		return "无效的 code：code 已过期（5 分钟）或已被使用，或 redirect_uri 域名不在应用可信域名内"
	default:
		return "详见企业微信错误码文档 https://open.work.weixin.qq.com/devtool/query"
	}
}

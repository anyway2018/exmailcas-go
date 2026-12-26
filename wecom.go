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
// 适用前提：CAS 工号与企业微信 userid 可按 WXWORK_USERID_TEMPLATE 对应。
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
	for attempt := 0; attempt < 2; attempt++ {
		token, err := r.accessToken(ctx, attempt > 0)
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
		// token 无效/过期：清缓存并重试一次
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			r.cache.invalidate()
			continue
		}
		if resp.ErrCode != 0 {
			return "", resp.ErrCode, fmt.Errorf("企业微信 user/get 失败 errcode=%d errmsg=%s（%s）", resp.ErrCode, resp.ErrMsg, wecomErrHint(resp.ErrCode))
		}
		mail := resp.BizMail
		if r.mailField == "email" {
			mail = resp.Email
		}
		if strings.TrimSpace(mail) == "" {
			return "", resp.ErrCode, fmt.Errorf("成员 %s 未设置 %s 字段", userID, r.mailField)
		}
		return mail, resp.Status, nil
	}
	return "", 0, fmt.Errorf("企业微信 user/get 重试后仍失败")
}

// accessToken 获取并缓存企业微信通讯录 access_token。
// force=true 表示跳过缓存强制刷新（用于 token 失效后的重试）。
// 通过 lockRefresh 串行化上游 gettoken，配合二次 get 检查收敛并发刷新，
// 避免 token 失效瞬间高并发请求各自刷 token 造成惊群与限流。
func (r *wecomResolver) accessToken(ctx context.Context, force bool) (string, error) {
	if !force {
		if t := r.cache.get(); t != "" {
			return t, nil
		}
	}

	unlock := r.cache.lockRefresh()
	defer unlock()

	// 等待刷新锁期间，其他 goroutine 可能已写入新 token，二次检查直接复用
	if !force {
		if t := r.cache.get(); t != "" {
			return t, nil
		}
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
		return "当前 secret 无通讯录读取权限：通讯录同步 secret 从新增 IP 读通讯录已被企业微信禁用，请改用「自建应用」的 secret 并配置企业可信 IP"
	case 60111:
		return "userid 不存在：请检查 WXWORK_USERID_TEMPLATE 映射是否正确、该成员是否在应用可见范围内"
	case 40001, 40014, 42001:
		return "access_token 无效或过期，将自动刷新重试"
	case 40003:
		return "无效的 userid，请检查映射模板拼接结果"
	default:
		return "详见企业微信错误码文档 https://open.work.weixin.qq.com/devtool/query"
	}
}

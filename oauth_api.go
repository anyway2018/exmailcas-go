package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// oauthAPI 封装企业微信 OAuth2 授权链路中**与存储无关**的部分：
// 取 token、code 换身份、ticket 换敏感字段、构造授权页 URL。
//
// 为什么抽出来：wecom_oauth（自建映射表）与 external_db（校方中间库）两个来源层
// 都需要「扫码取 biz_mail」这同一套链路，差别只在拿到邮箱后落到哪里。
// 复制一份会导致安全逻辑（token 缓存、身份绑定校验）出现两份实现，
// 日后修一处漏一处。抽成共享结构后，两条路径共用同一套经过验证的实现。
//
// 本结构体不含任何存储字段，也不含 state 存储——state 绑定的是 CAS 账号，
// 由各来源层自己持有（两者的 state 生命周期与存储语义不同）。
type oauthAPI struct {
	client        *http.Client
	cfg           *Config
	cache         *tokenCache // 企微应用 token 独立缓存（与通讯录/企业邮 token 不混用）
	apiBase       string      // 默认 defaultWecomAPIBase（含 /cgi-bin），测试可注入 httptest
	authorizeBase string      // 默认 defaultWecomAuthorizeBase，测试可注入 httptest
	logger        *slog.Logger
	notify        *authNotifyLimiter // 授权卡片推送冷却（见 wecom_notify.go）
}

// expectedUserID 按 WXWORK_USERID_TEMPLATE 把 CAS 工号渲染为企微 userid。
//
// ★ 注意：这是**企微身份校验键**，不是中间库查询键。
// 中间库查询键始终是 CAS uid（user 表主键）。两者必须分开——
// 模板非 {uid} 时（例如带前缀 stu{uid}），若混用会把邮箱写到错误的行上。
func (a *oauthAPI) expectedUserID(uid string) string {
	return strings.ReplaceAll(a.cfg.WecomUserIDTemplate, "{uid}", uid)
}

// accessToken 获取并缓存企微应用 access_token（gettoken）。
// stale 语义：非空表示要求换取「不同于 stale」的新 token。
func (a *oauthAPI) accessToken(ctx context.Context, stale string) (string, error) {
	if stale == "" {
		if t := a.cache.get(); t != "" {
			return t, nil
		}
	}
	unlock := a.cache.lockRefresh()
	defer unlock()
	if t := a.cache.get(); t != "" && t != stale {
		return t, nil
	}

	u := buildURL(a.apiBase, "/gettoken", map[string]string{
		"corpid":     a.cfg.WecomCorpID,
		"corpsecret": a.cfg.WecomSecret,
	})
	var resp wecomOAuthTokenResp
	if err := getJSON(ctx, a.client, u, &resp); err != nil {
		return "", fmt.Errorf("企微 gettoken: %w", err)
	}
	if resp.ErrCode != 0 || resp.AccessToken == "" {
		return "", &wecomOAuthAPIError{Op: "gettoken", ErrCode: resp.ErrCode, ErrMsg: resp.ErrMsg}
	}
	ttl := time.Duration(resp.ExpiresIn)*time.Second - a.cfg.TokenCacheSkew
	if ttl < 60*time.Second {
		ttl = 60 * time.Second
	}
	a.cache.set(resp.AccessToken, ttl)
	return resp.AccessToken, nil
}

// exchangeCode 用回调 code 换 userid + user_ticket（auth/getuserinfo）。
// code 一次性、5 分钟有效；token 失效自动刷新重试一次。
func (a *oauthAPI) exchangeCode(ctx context.Context, code string) (userid, userTicket string, err error) {
	var stale string
	for attempt := 0; attempt < 2; attempt++ {
		token, err := a.accessToken(ctx, stale)
		if err != nil {
			return "", "", err
		}
		u := buildURL(a.apiBase, "/auth/getuserinfo", map[string]string{
			"access_token": token,
			"code":         code,
		})
		var resp wecomUserInfoResp
		if err := getJSON(ctx, a.client, u, &resp); err != nil {
			return "", "", fmt.Errorf("企微 getuserinfo: %w", err)
		}
		if resp.ErrCode == 0 {
			return resp.UserID, resp.UserTicket, nil
		}
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			stale = token
			continue
		}
		return "", "", &wecomOAuthAPIError{Op: "getuserinfo", ErrCode: resp.ErrCode, ErrMsg: resp.ErrMsg}
	}
	return "", "", fmt.Errorf("企微 getuserinfo: token 刷新重试后仍失败")
}

// userDetail 用 user_ticket 换成员敏感字段（auth/getuserdetail），只取 biz_mail。
// biz_mail 为空不在此报错，由调用方按「未开通企业邮箱」处理。
func (a *oauthAPI) userDetail(ctx context.Context, ticket string) (bizMail string, err error) {
	var stale string
	for attempt := 0; attempt < 2; attempt++ {
		token, err := a.accessToken(ctx, stale)
		if err != nil {
			return "", err
		}
		u := buildURL(a.apiBase, "/auth/getuserdetail", map[string]string{
			"access_token": token,
		})
		var resp wecomUserDetailResp
		if err := postJSON(ctx, a.client, u, map[string]string{"user_ticket": ticket}, &resp); err != nil {
			return "", fmt.Errorf("企微 getuserdetail: %w", err)
		}
		if resp.ErrCode == 0 {
			return resp.BizMail, nil
		}
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			stale = token
			continue
		}
		return "", &wecomOAuthAPIError{Op: "getuserdetail", ErrCode: resp.ErrCode, ErrMsg: resp.ErrMsg}
	}
	return "", fmt.Errorf("企微 getuserdetail: token 刷新重试后仍失败")
}

// authorizeURL 构造企微 OAuth2 授权页地址。
//
// 要点（缺一即授权失败）：
//   - scope 必须 snsapi_privateinfo，且该 scope 下 agentid 必填；
//   - redirect_uri 整体 URL 编码（buildURL 的 q.Encode 已保证）；
//   - 末尾 #wechat_redirect 是**字面 fragment**，绝不能参与 URL 编码，
//     否则 PC 企业微信内会报「请在企业微信客户端打开链接」；
//   - state 为一次性随机值，回调时校验，防 CSRF / 授权注入。
func (a *oauthAPI) authorizeURL(redirectURI, state string) string {
	u := buildURL(a.authorizeBase, "/connect/oauth2/authorize", map[string]string{
		"appid":         a.cfg.WecomCorpID,
		"redirect_uri":  redirectURI,
		"response_type": "code",
		"scope":         "snsapi_privateinfo",
		"agentid":       strconv.Itoa(a.cfg.WecomAgentID),
		"state":         state,
	})
	return u + "#wechat_redirect"
}

// consumeStateAndFetch 消费 state（一次性）后完成取邮箱链路。
//
// states 归调用方所有（wecom_oauth 与 external_db 的 state 语义不同），
// 因此作为参数传入；本方法负责把「state -> uid」与
// 「code -> userid+ticket -> biz_mail」串起来并做身份绑定校验。
//
// 返回值 uid 为 state 绑定的 CAS 账号：只要 state 校验通过就会返回（即使后续
// 步骤失败），便于日志定位是「谁的授权失败了」。
//
// 安全约束（缺一不可）：
//  1. state 一次性消费，防 CSRF / 授权注入 / 重放；
//  2. 企微返回的 userid 必须与 state 绑定的 CAS 账号（按模板渲染）一致，
//     防止把他人 biz_mail 绑到当前会话（会话混淆/越权）；
//  3. user_ticket 官方有效期 1800 秒，本实现不落盘、不缓存、不延迟使用；
//  4. 全程错误信息不含 code / ticket / token / 完整邮箱。
//
// 本方法**不做**邮箱格式/域名校验，也不落库——这两件事各来源层语义不同，
// 由调用方自行完成（wecom_oauth 校验后写自建表，external_db 校验后回写校方库）。
func (a *oauthAPI) consumeStateAndFetch(ctx context.Context, states *oauthStateStore, state, code string) (uid, bizMail string, err error) {
	if state == "" || code == "" {
		return "", "", errStateInvalid
	}
	uid, ok := states.consume(state)
	if !ok {
		return "", "", errStateInvalid
	}

	// 卡片（或授权页）已被消费：清除推送冷却记录，若本次授权后续失败
	// （如未开通企业邮箱），用户重新登录时能收到一张新的授权卡片。
	if a.notify != nil {
		a.notify.forget(a.expectedUserID(uid))
	}

	userid, ticket, err := a.exchangeCode(ctx, code)
	if err != nil {
		return uid, "", err
	}
	if userid == "" {
		return uid, "", fmt.Errorf("企业微信未返回 userid：成员可能不在应用可见范围内")
	}
	if !strings.EqualFold(userid, a.expectedUserID(uid)) {
		return uid, "", errIdentityMismatch
	}
	if ticket == "" {
		return uid, "", fmt.Errorf("未拿到 user_ticket：请确认 scope=snsapi_privateinfo 且 agentid 配置正确")
	}

	bizMail, err = a.userDetail(ctx, ticket)
	if err != nil {
		return uid, "", err
	}
	return uid, strings.TrimSpace(bizMail), nil
}

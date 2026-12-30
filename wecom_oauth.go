package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultWecomAuthorizeBase 是企微 OAuth2 授权页基址（与 API 基址不同域）。
const defaultWecomAuthorizeBase = "https://open.weixin.qq.com"

// 授权流程的哨兵错误，供 handler 区分日志/指标语义。
var (
	// errNeedAuthorization 表示映射未命中（或已过期/已失效），需把浏览器
	// 重定向到企微授权页。这不是失败，而是方案 C 的第②层「静默授权」。
	errNeedAuthorization = errors.New("邮箱映射需要企业微信授权")
	// errStateInvalid：state 缺失/过期/已被消费（重放）。
	errStateInvalid = errors.New("授权 state 无效或已过期（可能为重放请求）")
	// errIdentityMismatch：企微授权返回的 userid 与当前 CAS 登录账号不匹配。
	// 必须拒绝，否则会把别人的 biz_mail 绑到当前会话（会话混淆/越权）。
	errIdentityMismatch = errors.New("企业微信授权账号与 CAS 登录账号不匹配")
	// errBizMailEmpty：成员未开通企业邮箱，或管理员未勾选敏感字段/成员未同意。
	errBizMailEmpty = errors.New("该账号未开通企业邮箱（biz_mail 为空）")
	// errBizMailInvalid：biz_mail 格式非法或域名不在白名单内。
	errBizMailInvalid = errors.New("biz_mail 格式非法或域名不在白名单内")
)

// authorizationResolver 是 MailResolver 的**可选**扩展接口：
// 需要浏览器交互授权（OAuth2）的来源层实现它，主流程据此完成
// 「302 授权页 -> 回调换邮箱 -> 继续登录」的闭环。
// 不需要交互的来源（如通讯录 wecomResolver）不实现，主流程行为不变。
type authorizationResolver interface {
	// AuthorizationRedirect 为 uid 签发一次性 state 并返回企微授权页完整 URL。
	AuthorizationRedirect(ctx context.Context, uid string) (string, error)
	// CompleteAuthorization 处理 OAuth 回调：校验 state 与身份绑定，
	// code -> userid+ticket -> biz_mail，落库后返回 CAS uid 与邮箱映射。
	CompleteAuthorization(ctx context.Context, r *http.Request) (string, MailInfo, error)
	// InvalidateMapping 在目标侧 get_login_url 失败后按错误码分类自愈：
	// 仅账号类业务错误才失效映射（返回 true），网络/限流/token 类错误不清。
	InvalidateMapping(ctx context.Context, uid string, loginErr error) bool
}

// wecomOAuthResolver 是方案 C（snsapi_privateinfo 手工授权）的来源层实现：
//
//	查 MySQL 映射 -> 命中直接返回 biz_mail（无感）
//	             -> 未命中返回 errNeedAuthorization，主流程 302 授权页
//	回调内同步完成 code -> userid+user_ticket -> biz_mail -> 落库
//
// 通讯录 wecomResolver 已取不到邮箱等敏感字段（新老应用一律需成员授权，
// 2022-06-20 前的存量应用实测同样不行），本实现是当前唯一可行的企微邮箱来源：
// 新建自建应用即可用，但每个成员首次需点一次「同意」（双授权原则：
// 管理员勾选邮箱敏感字段 + 成员本人确认，两者都满足才返回 biz_mail）。
type wecomOAuthResolver struct {
	client        *http.Client
	cfg           *Config
	cache         *tokenCache // 企微应用 token 独立缓存（与通讯录/企业邮 token 不混用）
	store         mappingStore
	states        *oauthStateStore
	apiBase       string // 默认 defaultWecomAPIBase（含 /cgi-bin），测试可注入 httptest
	authorizeBase string // 默认 defaultWecomAuthorizeBase，测试可注入 httptest
	logger        *slog.Logger
}

// expectedUserID 按 WXWORK_USERID_TEMPLATE 把 CAS 工号渲染为企微 userid。
// 方案 C 的前提是二者一致（默认模板 {uid}）；模板非平凡时以渲染值为准。
func (r *wecomOAuthResolver) expectedUserID(uid string) string {
	return strings.ReplaceAll(r.cfg.WecomUserIDTemplate, "{uid}", uid)
}

// Resolve 实现 MailResolver 接口：查映射表，命中返回，未命中要求授权。
//
// 存储查询失败（MySQL 抖动）返回普通错误走兜底，**不**触发重新授权——
// 数据库故障时 forcing 全员重新授权会把故障放大成授权风暴。
func (r *wecomOAuthResolver) Resolve(ctx context.Context, identity string) (MailInfo, error) {
	userID := r.expectedUserID(identity)
	m, ok, err := r.store.Lookup(ctx, userID)
	if err != nil {
		return MailInfo{}, err
	}
	if ok {
		// 可选新鲜度检查：WXWORK_MAPPING_TTL_DAYS>0 时，超龄映射重新授权，
		// 兜住「邮箱变更/离职/转岗」这类静默失效（默认 0 = 不过期，靠自愈机制）。
		if r.cfg.WecomMappingTTL <= 0 || time.Since(m.UpdatedAt) < r.cfg.WecomMappingTTL {
			return MailInfo{Mail: m.Mail, Status: 1}, nil
		}
	}
	return MailInfo{}, errNeedAuthorization
}

// AuthorizationRedirect 实现 authorizationResolver：签发 state 并构造授权页 URL。
func (r *wecomOAuthResolver) AuthorizationRedirect(_ context.Context, uid string) (string, error) {
	state, err := r.states.issue(uid)
	if err != nil {
		return "", err
	}
	redirectURI := r.cfg.PublicBaseURL + r.cfg.WecomCallbackPath
	return r.authorizeURL(redirectURI, state), nil
}

// CompleteAuthorization 实现 authorizationResolver：在一次请求内同步完成
// state 校验 -> code 换身份 -> ticket 换详情 -> 校验落库。
//
// 安全约束（缺一不可）：
//  1. state 一次性消费，防 CSRF / 授权注入 / 重放；
//  2. 企微返回的 userid 必须与 state 绑定的 CAS 账号（按模板渲染）一致，
//     防止把他人 biz_mail 绑到当前会话；
//  3. user_ticket 官方有效期 1800 秒，但本实现不落盘、不缓存、不延迟使用；
//  4. biz_mail 落库前做格式与域名白名单校验，防个人邮箱/异常值入库；
//  5. 全程错误信息不含 code / ticket / token / 完整邮箱。
func (r *wecomOAuthResolver) CompleteAuthorization(ctx context.Context, req *http.Request) (string, MailInfo, error) {
	q := req.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	if state == "" || code == "" {
		return "", MailInfo{}, errStateInvalid
	}
	uid, ok := r.states.consume(state)
	if !ok {
		return "", MailInfo{}, errStateInvalid
	}

	userid, ticket, err := r.exchangeCode(ctx, code)
	if err != nil {
		return uid, MailInfo{}, err
	}
	if userid == "" {
		return uid, MailInfo{}, fmt.Errorf("企业微信未返回 userid：成员可能不在应用可见范围内")
	}
	if !strings.EqualFold(userid, r.expectedUserID(uid)) {
		return uid, MailInfo{}, errIdentityMismatch
	}
	if ticket == "" {
		return uid, MailInfo{}, fmt.Errorf("未拿到 user_ticket：请确认 scope=snsapi_privateinfo 且 agentid 配置正确")
	}

	bizMail, err := r.userDetail(ctx, ticket)
	if err != nil {
		return uid, MailInfo{}, err
	}
	bizMail = strings.TrimSpace(bizMail)
	if bizMail == "" {
		return uid, MailInfo{}, errBizMailEmpty
	}
	if !validBizMail(bizMail, r.cfg.WecomMailAllowDomains) {
		return uid, MailInfo{}, errBizMailInvalid
	}

	// 以模板渲染的 userid 为键落库，与 Resolve 的查询键保持一致。
	if err := r.store.Upsert(ctx, r.expectedUserID(uid), bizMail); err != nil {
		return uid, MailInfo{}, err
	}
	return uid, MailInfo{Mail: bizMail, Status: 1}, nil
}

// InvalidateMapping 实现 authorizationResolver：目标侧登录失败后的分类自愈。
//
// 开发说明文档 V1.0 的「get_login_url 报错即清缓存重授权」过于粗粒度：
// 网络抖动/限流/CorpSecret 被重置都会报错，误清映射等于强制全员重新授权。
// 这里只对「账号类业务错误」失效映射；以下情况不清：
//   - 非业务错误（网络超时/连接失败等，错误不是 *exmailAPIError）；
//   - 全局/瞬时错误码：系统繁忙、token/secret 类、无权限、可信 IP、频率限制。
func (r *wecomOAuthResolver) InvalidateMapping(ctx context.Context, uid string, loginErr error) bool {
	var apiErr *exmailAPIError
	if !errors.As(loginErr, &apiErr) {
		return false
	}
	if isTransientExmailErr(apiErr.ErrCode) {
		return false
	}
	if err := r.store.Invalidate(ctx, r.expectedUserID(uid)); err != nil {
		if r.logger != nil {
			r.logger.Warn("自愈失效映射写入失败", "uid", uid, "err", err)
		}
		return false
	}
	return true
}

// isTransientExmailErr 判断企业邮错误码是否属于「全局/瞬时」类（不应清映射）。
// 其余业务错误（如账号不存在/未授权）视为映射可能失效，触发自愈。
func isTransientExmailErr(errcode int) bool {
	switch errcode {
	case -1, // 系统繁忙
		40001, 40014, 42001, // secret/token 无效或过期（目标层已自动刷新重试）
		60011,        // 无接口权限
		60020,        // 出口 IP 不在可信白名单
		45009, 45033: // 接口频率/并发限制
		return true
	default:
		return false
	}
}

// validBizMail 校验 biz_mail 可入库：长度、单一 @、无空白、域名白名单（可选）。
// 白名单为空时只做基本格式校验（启动时会告警提示配置学校域名）。
func validBizMail(mail string, allowDomains []string) bool {
	if len(mail) > 128 || strings.Count(mail, "@") != 1 {
		return false
	}
	if strings.ContainsAny(mail, " \t\r\n") {
		return false
	}
	local, domain, _ := strings.Cut(mail, "@")
	if local == "" || domain == "" {
		return false
	}
	if len(allowDomains) == 0 {
		return true
	}
	domain = strings.ToLower(domain)
	for _, allow := range allowDomains {
		allow = strings.ToLower(strings.TrimSpace(allow))
		if allow == "" {
			continue
		}
		if domain == allow || strings.HasSuffix(domain, "."+allow) {
			return true
		}
	}
	return false
}

// ----------------------------------------------------------------------------
// 企微 OAuth2 接口调用
// ----------------------------------------------------------------------------

type wecomOAuthTokenResp struct {
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

type wecomUserInfoResp struct {
	ErrCode    int    `json:"errcode"`
	ErrMsg     string `json:"errmsg"`
	UserID     string `json:"userid"`
	UserTicket string `json:"user_ticket"`
}

type wecomUserDetailResp struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
	BizMail string `json:"biz_mail"` // 企业邮箱。注意：email 字段是个人邮箱，切勿取错
}

// wecomOAuthAPIError 是企微 OAuth 接口的业务错误（errcode != 0）。
// 错误信息附 wecomErrHint 排查提示，不含 code / ticket / token。
type wecomOAuthAPIError struct {
	Op      string
	ErrCode int
	ErrMsg  string
}

func (e *wecomOAuthAPIError) Error() string {
	return fmt.Sprintf("企业微信 %s 失败 errcode=%d errmsg=%s（%s）",
		e.Op, e.ErrCode, e.ErrMsg, wecomErrHint(e.ErrCode))
}

// accessToken 获取并缓存企微应用 access_token（gettoken）。
// stale 语义与通讯录版一致：非空表示要求换取「不同于 stale」的新 token。
func (r *wecomOAuthResolver) accessToken(ctx context.Context, stale string) (string, error) {
	if stale == "" {
		if t := r.cache.get(); t != "" {
			return t, nil
		}
	}
	unlock := r.cache.lockRefresh()
	defer unlock()
	if t := r.cache.get(); t != "" && t != stale {
		return t, nil
	}

	u := buildURL(r.apiBase, "/gettoken", map[string]string{
		"corpid":     r.cfg.WecomCorpID,
		"corpsecret": r.cfg.WecomSecret,
	})
	var resp wecomOAuthTokenResp
	if err := getJSON(ctx, r.client, u, &resp); err != nil {
		return "", fmt.Errorf("企微 gettoken: %w", err)
	}
	if resp.ErrCode != 0 || resp.AccessToken == "" {
		return "", &wecomOAuthAPIError{Op: "gettoken", ErrCode: resp.ErrCode, ErrMsg: resp.ErrMsg}
	}
	ttl := time.Duration(resp.ExpiresIn)*time.Second - r.cfg.TokenCacheSkew
	if ttl < 60*time.Second {
		ttl = 60 * time.Second
	}
	r.cache.set(resp.AccessToken, ttl)
	return resp.AccessToken, nil
}

// exchangeCode 用回调 code 换 userid + user_ticket（auth/getuserinfo）。
// code 一次性、5 分钟有效；token 失效自动刷新重试一次。
func (r *wecomOAuthResolver) exchangeCode(ctx context.Context, code string) (userid, userTicket string, err error) {
	var stale string
	for attempt := 0; attempt < 2; attempt++ {
		token, err := r.accessToken(ctx, stale)
		if err != nil {
			return "", "", err
		}
		u := buildURL(r.apiBase, "/auth/getuserinfo", map[string]string{
			"access_token": token,
			"code":         code,
		})
		var resp wecomUserInfoResp
		if err := getJSON(ctx, r.client, u, &resp); err != nil {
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
// biz_mail 为空不在此报错，由 CompleteAuthorization 按「未开通企业邮箱」降级。
func (r *wecomOAuthResolver) userDetail(ctx context.Context, ticket string) (bizMail string, err error) {
	var stale string
	for attempt := 0; attempt < 2; attempt++ {
		token, err := r.accessToken(ctx, stale)
		if err != nil {
			return "", err
		}
		u := buildURL(r.apiBase, "/auth/getuserdetail", map[string]string{
			"access_token": token,
		})
		var resp wecomUserDetailResp
		if err := postJSON(ctx, r.client, u, map[string]string{"user_ticket": ticket}, &resp); err != nil {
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
func (r *wecomOAuthResolver) authorizeURL(redirectURI, state string) string {
	u := buildURL(r.authorizeBase, "/connect/oauth2/authorize", map[string]string{
		"appid":         r.cfg.WecomCorpID,
		"redirect_uri":  redirectURI,
		"response_type": "code",
		"scope":         "snsapi_privateinfo",
		"agentid":       strconv.Itoa(r.cfg.WecomAgentID),
		"state":         state,
	})
	return u + "#wechat_redirect"
}

// ----------------------------------------------------------------------------
// OAuth state 存储（进程内，一次性、短 TTL）
// ----------------------------------------------------------------------------

// oauthStateStore 保存「state -> CAS uid」的短时效绑定。
//
// 为什么必须绑定 uid：回调只带 code+state，若不绑定，攻击者可把自己账号的
// 授权回调塞给受害者的浏览器（授权注入），或拿他人 biz_mail 登录。
// consume 一次性删除，天然防重放。
//
// 部署约束：state 在进程内存，**多实例部署需会话保持**（同一用户的
// /login 与 /wecom/callback 必须落到同一实例），否则回调找不到 state。
// 单实例部署（本项目默认形态）无此问题。
type oauthStateStore struct {
	mu         sync.Mutex
	entries    map[string]oauthStateEntry
	ttl        time.Duration
	maxEntries int
}

type oauthStateEntry struct {
	uid     string
	expires time.Time
}

func newOAuthStateStore(ttl time.Duration, maxEntries int) *oauthStateStore {
	return &oauthStateStore{
		entries:    make(map[string]oauthStateEntry),
		ttl:        ttl,
		maxEntries: maxEntries,
	}
}

// issue 为 uid 签发随机 state（128 位熵），并顺带清理过期项。
// 达到容量上限仍无空位时拒绝签发（返回错误走兜底），保护内存不被刷爆。
func (s *oauthStateStore) issue(uid string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成授权 state 失败: %w", err)
	}
	state := hex.EncodeToString(b)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, e := range s.entries {
		if now.After(e.expires) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= s.maxEntries {
		return "", fmt.Errorf("授权 state 存储已满（%d），请稍后重试", s.maxEntries)
	}
	s.entries[state] = oauthStateEntry{uid: uid, expires: now.Add(s.ttl)}
	return state, nil
}

// consume 一次性消费 state：存在且未过期则删除并返回绑定的 uid。
func (s *oauthStateStore) consume(state string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[state]
	if !ok {
		return "", false
	}
	delete(s.entries, state)
	if time.Now().After(e.expires) {
		return "", false
	}
	return e.uid, true
}

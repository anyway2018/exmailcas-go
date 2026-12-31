package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// defaultWecomAuthorizeBase 是企微 OAuth2 授权页基址（与 API 基址不同域）。
const defaultWecomAuthorizeBase = "https://open.weixin.qq.com"

// 授权流程的哨兵错误，供 handler 区分日志/指标语义。
var (
	// errNeedAuthorization 表示需要把浏览器重定向到企微授权页。
	// 这不是失败，而是「静默授权」分支。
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
	// MarkLoginSuccess 在成功换取登录链接后记录一次成功（可选实现）。
	// 失败只记日志，绝不影响已经成功的跳转。
	MarkLoginSuccess(ctx context.Context, uid string)
}

// wecomOAuthResolver 是方案 C（snsapi_privateinfo 手工授权 + 自建映射表）的来源层实现：
//
//	查 MySQL 映射 -> 命中直接返回 biz_mail（无感）
//	             -> 未命中返回 errNeedAuthorization，主流程 302 授权页
//	回调内同步完成 code -> userid+user_ticket -> biz_mail -> 落库
//
// 通讯录 wecomResolver 已取不到邮箱等敏感字段（新老应用一律需成员授权，
// 2022-06-20 前的存量应用实测同样不行），本实现是当前唯一可行的企微邮箱来源：
// 新建自建应用即可用，但每个成员首次需点一次「同意」（双授权原则：
// 管理员勾选邮箱敏感字段 + 成员本人确认，两者都满足才返回 biz_mail）。
//
// 若学校提供现成中间库，请改用 MAIL_RESOLVER=external_db（见 external_resolver.go）。
type wecomOAuthResolver struct {
	*oauthAPI
	store  mappingStore
	states *oauthStateStore
}

// newWecomOAuthResolver 构造方案 C 来源层。
func newWecomOAuthResolver(client *http.Client, cfg *Config, store mappingStore, logger *slog.Logger) *wecomOAuthResolver {
	return &wecomOAuthResolver{
		oauthAPI: &oauthAPI{
			client:        client,
			cfg:           cfg,
			cache:         &tokenCache{},
			apiBase:       cfg.WecomAPIBase,
			authorizeBase: cfg.WecomAuthorizeBase,
			logger:        logger,
			notify:        newAuthNotifyLimiter(authNotifyCooldown),
		},
		store:  store,
		states: newOAuthStateStore(cfg.WecomStateTTL, 10000),
	}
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
// 安全约束见 oauthAPI.consumeStateAndFetch；本方法额外负责：
// biz_mail 落库前做格式与域名白名单校验，防个人邮箱/异常值入库。
func (r *wecomOAuthResolver) CompleteAuthorization(ctx context.Context, req *http.Request) (string, MailInfo, error) {
	q := req.URL.Query()
	uid, bizMail, err := r.consumeStateAndFetch(ctx, r.states, q.Get("state"), q.Get("code"))
	if err != nil {
		return uid, MailInfo{}, err
	}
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
	if !isAccountClassExmailErr(loginErr) {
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

// MarkLoginSuccess 方案 C 无需额外记录（映射表已有 updated_at）。
func (r *wecomOAuthResolver) MarkLoginSuccess(context.Context, string) {}

// isAccountClassExmailErr 判断企业邮错误是否属于「账号类业务错误」。
//
// 只有这类错误才说明映射里的邮箱本身失效了，可以触发自愈重新授权；
// 全局/瞬时错误（系统繁忙、token/secret、无权限、可信 IP、限流）不清映射，
// 否则一次网络抖动就会放大成全员授权风暴。
func isAccountClassExmailErr(loginErr error) bool {
	var apiErr *exmailAPIError
	if !errors.As(loginErr, &apiErr) {
		return false
	}
	return !isTransientExmailErr(apiErr.ErrCode)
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
//
// 注意：本函数用于 wecom_oauth（自建映射表）模式，域名匹配为「等于或子域后缀」。
// external_db（校方中间库）模式使用 validExternalMail，要求精确匹配，
// 因为客户明确只允许两个固定域名。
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
// 企微 OAuth2 接口响应类型（由 oauth_api.go 使用）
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

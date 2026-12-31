package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件实现「非企业微信客户端访问、且中间库邮箱为空」时的体验优化：
// 不直接把浏览器 302 到企微 OAuth 授权页（外部浏览器会显示
// 「请在企业微信客户端打开链接」），而是通过企微「发送应用消息」接口
// 把带一次性 state 的授权链接以文本卡片推送给本人的企业微信，
// 浏览器侧展示可读指引页；成员在企微里点卡片即可完成授权。
//
// 失败兜底：消息发送失败（成员不在可见范围、接口限流、网络抖动等）时
// 退回原来的 302 行为，不改变既有登录链路。

// authNotifyCooldown 是同一成员两次推送成功之间的最小间隔。
// state 有效期内重复点登录入口不重复发消息，避免触发应用消息频率限制；
// 冷却期内再次进入直接复用已发送的卡片（链接仍有效），页面照常提示「已发送」。
const authNotifyCooldown = 60 * time.Second

// 指引页等待与自动进入邮箱（见 handleAuthMessageSent / handleLogin）：
//
// 外部浏览器展示指引页后，成员在企微里点卡片同意授权，授权结果落库发生在
// 企微内置浏览器里——两个浏览器互不相通，原门户页不会自己变化。因此指引页
// 每 authWaitRefreshSeconds 秒自动刷新回登录入口：mail 已有值时即直接进入邮箱。
//
// 为避免刷新触发重复推送，推送成功后在浏览器写一个短命 cookie 记录「等待中」：
//   - 有效期内刷新：只重绘指引页，不签发新 state、不再发卡片；
//   - 卡片过期且未达次数上限：自动补发一张新卡片（最多 authWaitMaxRenew 张）；
//   - 达到上限：展示「授权链接已过期」，停止自动刷新与推送，避免无人值守的页面
//     长时间反复给用户发应用消息。
const (
	authWaitRefreshSeconds = 5
	authWaitMaxRenew       = 3
	authWaitCookieName     = "mailcas_auth_wait"
)

// authWaitState 是等待 cookie 的解析结果。
// value 格式：v1.<卡片失效 unix 秒>.<本链路已推送卡片数>.<uid 摘要>
type authWaitState struct {
	Expires time.Time
	Count   int
	UIDHash string
}

// authWaitUIDHash 把 CAS uid 归一为一个短摘要，用于把等待状态绑定到本人：
// 同一浏览器换人登录时不会误用上一位用户的等待状态。
// 不需要密钥——cookie 只影响「是否重复发卡片」的体验，伪造它无法绕过任何校验。
func authWaitUIDHash(uid string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(uid)))
	return hex.EncodeToString(sum[:8])
}

func encodeAuthWaitValue(exp time.Time, count int, uidHash string) string {
	return fmt.Sprintf("v1.%d.%d.%s", exp.Unix(), count, uidHash)
}

func parseAuthWaitValue(v string) (authWaitState, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return authWaitState{}, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || exp <= 0 {
		return authWaitState{}, false
	}
	count, err := strconv.Atoi(parts[2])
	if err != nil || count < 1 || count > authWaitMaxRenew {
		return authWaitState{}, false
	}
	if len(parts[3]) != 16 {
		return authWaitState{}, false
	}
	return authWaitState{Expires: time.Unix(exp, 0), Count: count, UIDHash: parts[3]}, true
}

// loginPath 返回登录入口路径；配置缺失时退回 "/login"（仅测试场景会用到）。
func (s *server) loginPath() string {
	if s.cfg != nil {
		if p := strings.TrimSpace(s.cfg.LoginPath); p != "" {
			return p
		}
	}
	return "/login"
}

// authWaitCookieTTL 决定浏览器保留等待 cookie 的最长时间：
// 必须长于卡片有效期，续发时才能读到上一次的计数；是否仍在有效期内看 value 里的 exp。
func (s *server) authWaitCookieTTL() time.Duration {
	ttl := 5 * time.Minute
	if s.cfg != nil && s.cfg.WecomStateTTL > 0 {
		ttl = s.cfg.WecomStateTTL
	}
	return ttl
}

func (s *server) authWaitCookieSecure() bool {
	return s.cfg != nil && strings.HasPrefix(strings.ToLower(s.cfg.PublicBaseURL), "https://")
}

// setAuthWaitCookie 在推送卡片成功后写入等待状态 cookie。
func (s *server) setAuthWaitCookie(w http.ResponseWriter, uid string, exp time.Time, count int) {
	maxAge := int(s.authWaitCookieTTL().Seconds()) * (authWaitMaxRenew + 1)
	http.SetCookie(w, &http.Cookie{
		Name:     authWaitCookieName,
		Value:    encodeAuthWaitValue(exp, count, authWaitUIDHash(uid)),
		Path:     s.loginPath(),
		HttpOnly: true,
		Secure:   s.authWaitCookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

// authWaitState 读取并校验本浏览器的等待状态；不合法或 uid 不匹配都视为无状态。
func (s *server) authWaitState(r *http.Request, uid string) (authWaitState, bool) {
	c, err := r.Cookie(authWaitCookieName)
	if err != nil {
		return authWaitState{}, false
	}
	st, ok := parseAuthWaitValue(c.Value)
	if !ok || st.UIDHash != authWaitUIDHash(uid) {
		return authWaitState{}, false
	}
	return st, true
}

// clearAuthWaitCookie 清除等待状态。仅当请求确实带着该 cookie 时才输出 Set-Cookie，
// 不给普通登录响应增加无谓的头。
func (s *server) clearAuthWaitCookie(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		return
	}
	if _, err := r.Cookie(authWaitCookieName); err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     authWaitCookieName,
		Value:    "",
		Path:     s.loginPath(),
		HttpOnly: true,
		Secure:   s.authWaitCookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// authNotifyLimiter 记录每个成员最近一次成功推送的时间（进程内）。
//
// 多实例部署各自计数即可：重复推送只是多一条消息，不影响正确性。
type authNotifyLimiter struct {
	mu       sync.Mutex
	cooldown time.Duration
	last     map[string]time.Time
}

func newAuthNotifyLimiter(cooldown time.Duration) *authNotifyLimiter {
	return &authNotifyLimiter{cooldown: cooldown, last: make(map[string]time.Time)}
}

// recent 判断该成员在冷却期内是否已成功推送过（是则无需重复发送）。
func (l *authNotifyLimiter) recent(userid string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.last[userid]
	if !ok {
		return false
	}
	return now.Sub(t) < l.cooldown
}

// record 记录一次成功推送，并顺带清理过期项（防止长期运行内存增长）。
func (l *authNotifyLimiter) record(userid string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.last) > 1024 {
		for k, t := range l.last {
			if now.Sub(t) >= l.cooldown {
				delete(l.last, k)
			}
		}
	}
	l.last[userid] = now
}

// forget 清除该成员的冷却记录：授权回调已消费掉卡片里的 state 后，
// 若本次授权失败（如未开通企业邮箱）用户重新登录，必须能收到新的卡片，
// 否则旧卡片链接已失效、新卡片又被冷却抑制，用户将无卡可点。
func (l *authNotifyLimiter) forget(userid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, userid)
}

// isWecomClientUserAgent 判断请求是否来自企业微信内置浏览器。
//
// 企微 PC / 手机内置浏览器的 UA 均含 "wxwork/<版本>"（如
// "Mozilla/5.0 (...) wxwork/4.1.10 MicroMessenger/7.0.1"）。
// 含 "wecom" 一并识别，兼容新版本客户端可能调整的标识。
// 注意：普通微信 UA 含 "MicroMessenger" 但不含 wxwork，不能据此放行——
// OAuth2 授权页只支持企业微信客户端。
func isWecomClientUserAgent(ua string) bool {
	ua = strings.ToLower(ua)
	return strings.Contains(ua, "wxwork") || strings.Contains(ua, "wecom")
}

// authNotifyMinutes 把 state 有效期换算成「不少于 1 的整分钟数」，用于文案。
func authNotifyMinutes(ttl time.Duration) int {
	m := int((ttl + time.Minute - 1) / time.Minute)
	if m < 1 {
		m = 1
	}
	return m
}

// authNotifyCardDescription 构造企微文本卡片描述（支持 gray / normal 样式）。
// 学校名经 html.EscapeString 转义；文案不含任何个人信息。
func authNotifyCardDescription(school string, ttl time.Duration) string {
	head := ""
	if name := strings.TrimSpace(school); name != "" {
		head = `<div class="gray">` + html.EscapeString(name) + `</div>`
	}
	return fmt.Sprintf(
		`%s<div class="normal">点击本卡片并同意授权，即可自动进入企业邮箱。授权链接 %d 分钟内有效。</div>`,
		head, authNotifyMinutes(ttl))
}

// wecomSendMessageResp 是企微「发送应用消息」接口的响应。
type wecomSendMessageResp struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

// sendAuthMessage 通过企业微信「发送应用消息」接口给成员推送授权卡片。
//
//   - 复用同一自建应用的 access_token（oauthAPI.accessToken，与 OAuth 接口同一缓存）；
//   - token 失效（40001/40014/42001）时自动刷新重试一次，与 exchangeCode 等保持一致；
//   - 卡片链接即带一次性 state 的授权页 URL——成员在企微内置浏览器点开后直接到
//     授权页，无需再走 CAS（state 已绑定 CAS uid）；
//   - 错误信息只含 errcode/errmsg 与排查提示，不含 token；返回错误由调用方记日志
//     并退回 302，不展示给用户。
func (a *oauthAPI) sendAuthMessage(ctx context.Context, userid, authURL string) error {
	if userid == "" {
		return errors.New("企微应用消息推送缺少 userid")
	}
	if authURL == "" {
		return errors.New("企微应用消息推送缺少授权链接")
	}
	payload := map[string]any{
		"touser":  userid,
		"msgtype": "textcard",
		"agentid": a.cfg.WecomAgentID,
		"textcard": map[string]string{
			"title":       "登录企业邮箱需要授权",
			"description": authNotifyCardDescription(a.cfg.SchoolName, a.cfg.WecomStateTTL),
			"url":         authURL,
			"btntxt":      "去授权",
		},
	}
	var stale string
	for attempt := 0; attempt < 2; attempt++ {
		token, err := a.accessToken(ctx, stale)
		if err != nil {
			return err
		}
		u := buildURL(a.apiBase, "/message/send", map[string]string{"access_token": token})
		var resp wecomSendMessageResp
		if err := postJSON(ctx, a.client, u, payload, &resp); err != nil {
			return fmt.Errorf("企微 message/send: %w", err)
		}
		if resp.ErrCode == 0 {
			return nil
		}
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			stale = token
			continue
		}
		return &wecomOAuthAPIError{Op: "message/send", ErrCode: resp.ErrCode, ErrMsg: resp.ErrMsg}
	}
	return fmt.Errorf("企微 message/send: token 刷新重试后仍失败")
}

// NotifyAuthorization 实现 authMessageNotifier：给 CAS 账号本人推送授权卡片。
//
// userid 走 WXWORK_USERID_TEMPLATE 渲染（与 OAuth 身份校验键一致），
// 不是中间库 uid——模板带前缀（stu{uid}）时两者不同。
// 冷却期内已成功推送过则直接返回 nil（页面照常提示「已发送」），不重复打扰。
func (a *oauthAPI) NotifyAuthorization(ctx context.Context, uid, authURL string) error {
	userid := a.expectedUserID(strings.TrimSpace(uid))
	if userid == "" {
		return errors.New("企微应用消息推送缺少 userid")
	}
	now := time.Now()
	if a.notify != nil && a.notify.recent(userid, now) {
		return nil
	}
	if err := a.sendAuthMessage(ctx, userid, authURL); err != nil {
		return err
	}
	if a.notify != nil {
		a.notify.record(userid, now)
	}
	return nil
}

// shouldSendAuthMessage 判断本次「需要授权」是否应改为推送企微消息。
// 条件：配置开关开启，且请求不是来自企微内置浏览器（企微内直接跳授权页即可）。
func (s *server) shouldSendAuthMessage(r *http.Request) bool {
	return s.cfg.WecomSendAuthMessage && !isWecomClientUserAgent(r.UserAgent())
}

// handleAuthMessageSent 渲染「授权消息已发送」指引页。
// 仅在企微应用消息推送成功（或已处于等待有效期内）时返回；发送失败时调用方退回 302。
//
// 页面带 <meta http-equiv="refresh"> 自动刷新回登录入口：成员在企微里完成授权后，
// 原浏览器标签页会自动进入邮箱，不用手动刷新。
func (s *server) handleAuthMessageSent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	// 占位符顺序：① 刷新间隔秒数 ② 登录入口路径 ③ 学校名 ④ 授权有效期分钟数
	_, _ = fmt.Fprintf(w, authMessageSentHTML,
		authWaitRefreshSeconds,
		html.EscapeString(s.loginPath()),
		html.EscapeString(s.cfg.SchoolName),
		authNotifyMinutes(s.cfg.WecomStateTTL))
}

// handleAuthLinkExpired 渲染「授权链接已过期」页：等待链路自动补发次数已用尽，
// 本轮不再自动刷新/推送，由用户点击链接重新发起（重新走 /login 即会推新卡片）。
func (s *server) handleAuthLinkExpired(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, authLinkExpiredHTML,
		html.EscapeString(s.cfg.SchoolName),
		html.EscapeString(s.loginPath()))
}

// authMessageSentHTML 是内置的「授权消息已发送」指引页模板。
//
// 安全要点（与错误页一致）：
//   - 占位符（学校名、登录入口路径）全部经 html.EscapeString 转义；
//   - 无任何外部资源（字体/脚本/图片），不引入 CSP 风险；自动刷新用 meta refresh，不写 JS；
//   - 页面不含 uid、邮箱等任何个人信息；
//   - 不含授权链接本身（链接只出现在企微消息卡片里，避免被浏览器历史/代理记录）。
//
// 占位符顺序：① 自动刷新间隔秒数 ② 登录入口路径（同源相对路径）③ 学校名 ④ 分钟数
const authMessageSentHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<meta http-equiv="refresh" content="%d;url=%s">
<title>请在企业微信中完成授权</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;
margin:0;padding:24px;background:#f5f5f4;color:#2c2c2a;line-height:1.6}
.box{max-width:560px;margin:10vh auto;background:#fff;border:1px solid #d3d1c7;border-radius:12px;padding:32px}
h1{font-size:18px;font-weight:500;margin:0 0 8px}
.org{font-size:13px;color:#5f5e5a;margin:0 0 24px}
p{font-size:14px;margin:0 0 16px}
ol{font-size:14px;margin:0 0 16px;padding-left:20px}
li{margin:0 0 8px}
.tip{font-size:13px;color:#5f5e5a}
</style>
</head>
<body>
<div class="box">
<h1>授权消息已发送到你的企业微信</h1>
<p class="org">%s</p>
<p>你的账号尚未登记企业邮箱，需要本人授权一次以获取企业邮箱地址。</p>
<ol>
<li>打开手机或电脑的<b>企业微信</b>；</li>
<li>找到「<b>登录企业邮箱需要授权</b>」应用消息卡片，点击卡片；</li>
<li>在授权页点击「<b>同意</b>」，随后会自动进入邮箱。</li>
</ol>
<p class="tip">本页面会自动刷新，你在企业微信中点击「同意」后，这里也会自动进入邮箱，无需手动操作。授权链接 %d 分钟内有效，超时可回到登录入口重新发起。若未收到消息，请确认你在该企业微信应用的可见范围内，或联系信息化部门。</p>
</div>
</body>
</html>
`

// authLinkExpiredHTML 是等待链路自动补发次数用尽后的提示页（不再自动刷新）。
// 占位符：① 学校名 ② 登录入口路径。
const authLinkExpiredHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>授权链接已过期</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;
margin:0;padding:24px;background:#f5f5f4;color:#2c2c2a;line-height:1.6}
.box{max-width:560px;margin:10vh auto;background:#fff;border:1px solid #d3d1c7;border-radius:12px;padding:32px}
h1{font-size:18px;font-weight:500;margin:0 0 8px}
.org{font-size:13px;color:#5f5e5a;margin:0 0 24px}
p{font-size:14px;margin:0 0 16px}
a{color:#1d4ed8}
</style>
</head>
<body>
<div class="box">
<h1>授权链接已过期</h1>
<p class="org">%s</p>
<p>本次登录的授权链接已过期，且已多次自动重发仍未完成授权，为避免反复打扰已停止发送。</p>
<p><a href="%s">重新进入登录入口</a>，将为你重新发送一条授权消息。</p>
</div>
</body>
</html>
`

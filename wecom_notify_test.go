package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// ----------------------------------------------------------------------------
// 测试替身：CAS + 企微 OAuth + 企微应用消息发送 + 企业邮一体 mock
// ----------------------------------------------------------------------------

const (
	uaExternalBrowser = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	uaWecomPC         = "Mozilla/5.0 (Windows NT 10.0; WOW64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/53.0.2785.116 Safari/537.36 wxwork/4.1.10 MicroMessenger/7.0.1"
	uaWecomMobile     = "Mozilla/5.0 (Linux; Android 13; 22081212C) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/107.0.5304.141 Mobile Safari/537.36 wxwork/4.1.10 MicroMessenger/7.0.1"
)

type notifyCardRecord struct {
	Touser      string
	MsgType     string
	AgentID     int
	Title       string
	Description string
	URL         string
	BtnTxt      string
	Token       string
}

type notifyMockOpts struct {
	bizMail        string // getuserdetail 返回的 biz_mail
	sendErr        int    // 非 0：message/send 返回该 errcode
	tokenExpireOne bool   // 首次 message/send 返回 42001，验证自动刷新重试
}

type notifyMock struct {
	*httptest.Server
	mu          sync.Mutex
	sendCalls   int
	tokenCalls  int
	cards       []notifyCardRecord
	usedTokens  []string
	userinfoReq int
}

func newNotifyMock(t *testing.T, opts notifyMockOpts) *notifyMock {
	t.Helper()
	m := &notifyMock{}
	mux := http.NewServeMux()
	mux.HandleFunc("/serviceValidate", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ticket") == "ST-BAD" {
			_, _ = w.Write([]byte(`<serviceResponse><authenticationFailure code="INVALID_TICKET"/></serviceResponse>`))
			return
		}
		_, _ = w.Write([]byte(`<serviceResponse><authenticationSuccess><user>24548</user></authenticationSuccess></serviceResponse>`))
	})
	mux.HandleFunc("/cgi-bin/gettoken", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("corpid") {
		case "ww_wecom":
			m.mu.Lock()
			m.tokenCalls++
			n := m.tokenCalls
			m.mu.Unlock()
			fmt.Fprintf(w, `{"errcode":0,"access_token":"TOK%d","expires_in":7200}`, n)
		case "ww_exmail":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
		default:
			_, _ = w.Write([]byte(`{"errcode":40013,"errmsg":"invalid corpid"}`))
		}
	})
	mux.HandleFunc("/cgi-bin/message/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("message/send 应为 POST，实际 %s", r.Method)
		}
		var body struct {
			Touser   string `json:"touser"`
			MsgType  string `json:"msgtype"`
			AgentID  int    `json:"agentid"`
			TextCard struct {
				Title       string `json:"title"`
				Description string `json:"description"`
				URL         string `json:"url"`
				BtnTxt      string `json:"btntxt"`
			} `json:"textcard"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("message/send 请求体解析失败: %v", err)
		}
		m.mu.Lock()
		m.sendCalls++
		call := m.sendCalls
		token := r.URL.Query().Get("access_token")
		m.usedTokens = append(m.usedTokens, token)
		if call == 1 && opts.tokenExpireOne {
			m.mu.Unlock()
			_, _ = w.Write([]byte(`{"errcode":42001,"errmsg":"access_token expired"}`))
			return
		}
		if opts.sendErr != 0 {
			m.mu.Unlock()
			fmt.Fprintf(w, `{"errcode":%d,"errmsg":"mock send error"}`, opts.sendErr)
			return
		}
		m.cards = append(m.cards, notifyCardRecord{
			Touser:      body.Touser,
			MsgType:     body.MsgType,
			AgentID:     body.AgentID,
			Title:       body.TextCard.Title,
			Description: body.TextCard.Description,
			URL:         body.TextCard.URL,
			BtnTxt:      body.TextCard.BtnTxt,
			Token:       token,
		})
		m.mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	})
	mux.HandleFunc("/cgi-bin/auth/getuserinfo", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.userinfoReq++
		m.mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"userid":"24548","user_ticket":"TICKET1"}`))
	})
	mux.HandleFunc("/cgi-bin/auth/getuserdetail", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("getuserdetail 应为 POST，实际 %s", r.Method)
		}
		fmt.Fprintf(w, `{"errcode":0,"biz_mail":%q}`, opts.bizMail)
	})
	mux.HandleFunc("/cgi-bin/service/get_login_url", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Server.Close)
	return m
}

func (m *notifyMock) stats() (sendCalls int, cards []notifyCardRecord, usedTokens []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]notifyCardRecord, len(m.cards))
	copy(out, m.cards)
	toks := make([]string, len(m.usedTokens))
	copy(toks, m.usedTokens)
	return m.sendCalls, out, toks
}

// newNotifyExternalServer 构造启用了消息推送的 external_db 测试服务。
func newNotifyExternalServer(t *testing.T, mockURL string, store externalStore) *server {
	t.Helper()
	cfg := newExternalTestConfig(mockURL)
	cfg.WecomSendAuthMessage = true
	return newExternalTestServer(cfg, store)
}

// loginWithUA 驱动 handleLogin（指定 UA），返回响应记录器。
func loginWithUA(srv *server, target, ua string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	rec := httptest.NewRecorder()
	srv.handleLogin(rec, req)
	return rec
}

// ----------------------------------------------------------------------------
// UA 识别与冷却器
// ----------------------------------------------------------------------------

func TestIsWecomClientUserAgent(t *testing.T) {
	cases := []struct {
		name string
		ua   string
		want bool
	}{
		{"PC 企业微信", uaWecomPC, true},
		{"手机企业微信", uaWecomMobile, true},
		{"Chrome 外部浏览器", uaExternalBrowser, false},
		{"普通微信（非企业微信）", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 MicroMessenger/8.0.44", false},
		{"空 UA", "", false},
	}
	for _, c := range cases {
		if got := isWecomClientUserAgent(c.ua); got != c.want {
			t.Errorf("%s: isWecomClientUserAgent(%q) = %v，期望 %v", c.name, c.ua, got, c.want)
		}
	}
}

func TestAuthNotifyLimiter(t *testing.T) {
	l := newAuthNotifyLimiter(50 * time.Millisecond)
	now := time.Now()
	if l.recent("u1", now) {
		t.Fatal("未推送过不应处于冷却期")
	}
	l.record("u1", now)
	if !l.recent("u1", now.Add(10*time.Millisecond)) {
		t.Fatal("冷却期内应判定为已推送")
	}
	if l.recent("u1", now.Add(60*time.Millisecond)) {
		t.Fatal("冷却期过后应允许再次推送")
	}
	if l.recent("u2", now) {
		t.Fatal("不同成员的冷却互不影响")
	}
	l.forget("u1")
	if l.recent("u1", now.Add(10*time.Millisecond)) {
		t.Fatal("forget 后应立即允许重新推送")
	}
}

func TestAuthNotifyMinutes(t *testing.T) {
	cases := []struct {
		ttl  time.Duration
		want int
	}{
		{300 * time.Second, 5},
		{61 * time.Second, 2},
		{60 * time.Second, 1},
		{30 * time.Second, 1},
		{0, 1},
	}
	for _, c := range cases {
		if got := authNotifyMinutes(c.ttl); got != c.want {
			t.Errorf("authNotifyMinutes(%v) = %d，期望 %d", c.ttl, got, c.want)
		}
	}
}

// ----------------------------------------------------------------------------
// 核心链路
// ----------------------------------------------------------------------------

// TestExternalAuthCardSentAndCallbackCompletes 验证完整链路：
// 外部浏览器 → CAS 通过 → 中间库 mail 空 → 不跳授权页，改为推送企微卡片 + 展示指引页；
// 成员点击卡片里的链接完成授权回调 → 回写中间库 → 302 进邮箱。
func TestExternalAuthCardSentAndCallbackCompletes(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("推送成功应返回 200 指引页，实际 %d（Location=%q）", rec.Code, rec.Header().Get("Location"))
	}
	if rec.Header().Get("Location") != "" {
		t.Fatalf("推送成功不应再 302，Location=%q", rec.Header().Get("Location"))
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("指引页必须禁止缓存，Cache-Control=%q", cc)
	}
	body := rec.Body.String()
	for _, want := range []string{"授权消息已发送到你的企业微信", "登录企业邮箱需要授权", "5 分钟内有效", "同意"} {
		if !strings.Contains(body, want) {
			t.Errorf("指引页缺少文案 %q", want)
		}
	}
	if strings.Contains(body, "open.weixin.qq.com") || strings.Contains(body, "state=") {
		t.Error("指引页不得包含授权链接或 state")
	}

	sendCalls, cards, _ := mock.stats()
	if sendCalls != 1 || len(cards) != 1 {
		t.Fatalf("应推送 1 条应用消息，实际 calls=%d cards=%d", sendCalls, len(cards))
	}
	card := cards[0]
	if card.Touser != "24548" {
		t.Errorf("touser 应为 CAS uid 渲染值 24548，实际 %q", card.Touser)
	}
	if card.MsgType != "textcard" {
		t.Errorf("msgtype 应为 textcard，实际 %q", card.MsgType)
	}
	if card.AgentID != 1000002 {
		t.Errorf("agentid 应为 1000002，实际 %d", card.AgentID)
	}
	if card.Title == "" || card.BtnTxt == "" || card.Description == "" {
		t.Errorf("卡片文案不完整: %+v", card)
	}
	if !strings.Contains(card.Description, "example") {
		t.Errorf("卡片描述应包含学校标识: %q", card.Description)
	}
	for _, want := range []string{"/connect/oauth2/authorize", "agentid=1000002", "scope=snsapi_privateinfo", "state="} {
		if !strings.Contains(card.URL, want) {
			t.Errorf("卡片链接缺少 %q: %s", want, card.URL)
		}
	}

	// 成员在企微里点卡片 → 走授权回调（mock 无视 code），应完成回写并进邮箱。
	state := stateFromAuthURL(t, card.URL)
	code, loc := callCallback(t, srv, "/wecom/callback?state="+url.QueryEscape(state)+"&code=CODE1")
	if code != http.StatusFound || loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("回调应 302 进邮箱，实际 code=%d loc=%q", code, loc)
	}
	store.mu.Lock()
	gotMail := store.users["24548"].mail
	writes := append([]string(nil), store.writes...)
	store.mu.Unlock()
	if gotMail != "24548@stu.nfu.edu.cn" {
		t.Fatalf("回调后应回写 mail，实际 %q", gotMail)
	}
	if len(writes) != 1 || writes[0] != "24548=24548@stu.nfu.edu.cn" {
		t.Fatalf("回写记录不符: %v", writes)
	}
}

// TestExternalAuthCardSkippedForWecomClient 验证企微内置浏览器打开时保持原行为：
// 直接 302 到授权页，不额外发送应用消息。
func TestExternalAuthCardSkippedForWecomClient(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	for _, ua := range []string{uaWecomPC, uaWecomMobile} {
		rec := loginWithUA(srv, "/login?ticket=ST-1", ua)
		if rec.Code != http.StatusFound {
			t.Fatalf("企微客户端应直接 302，实际 %d", rec.Code)
		}
		if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/connect/oauth2/authorize") {
			t.Fatalf("应跳授权页，实际 Location=%q", loc)
		}
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 0 {
		t.Fatalf("企微客户端内不应推送应用消息，实际 %d 次", sendCalls)
	}
}

// TestExternalAuthCardDisabledByConfig 验证开关关闭时退回原 302 行为。
func TestExternalAuthCardDisabledByConfig(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	cfg := newExternalTestConfig(mock.URL)
	cfg.WecomSendAuthMessage = false
	srv := newExternalTestServer(cfg, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusFound {
		t.Fatalf("开关关闭应 302 到授权页，实际 %d", rec.Code)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 0 {
		t.Fatalf("开关关闭不应推送消息，实际 %d 次", sendCalls)
	}
}

// TestExternalAuthCardFallbackOnSendFailure 验证消息发送失败（如成员不在应用可见范围
// 返回 81013）时退回原 302 行为，登录链路不被新功能阻断。
func TestExternalAuthCardFallbackOnSendFailure(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn", sendErr: 81013})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusFound {
		t.Fatalf("推送失败应退回 302，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/connect/oauth2/authorize") {
		t.Fatalf("应退回授权页，实际 Location=%q", loc)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("应尝试推送 1 次，实际 %d 次", sendCalls)
	}
}

// TestExternalAuthCardTokenExpiredRetry 验证 message/send 遇 42001 时自动刷新 token 重试一次。
func TestExternalAuthCardTokenExpiredRetry(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn", tokenExpireOne: true})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("token 重试后应推送成功，实际 %d", rec.Code)
	}
	sendCalls, cards, usedTokens := mock.stats()
	if sendCalls != 2 || len(cards) != 1 {
		t.Fatalf("应调用 message/send 2 次并成功 1 次，实际 calls=%d cards=%d", sendCalls, len(cards))
	}
	if len(usedTokens) != 2 || usedTokens[0] == usedTokens[1] {
		t.Fatalf("重试应使用刷新后的新 token，实际 %v", usedTokens)
	}
}

// TestExternalAuthCardCooldownDedup 验证短时间重复登录不重复推送（页面仍提示已发送）。
func TestExternalAuthCardCooldownDedup(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	for i := 0; i < 3; i++ {
		rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次登录应返回指引页，实际 %d", i+1, rec.Code)
		}
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("冷却期内应只推送 1 次，实际 %d 次", sendCalls)
	}
}

// TestExternalAuthCardResentAfterFailedCallback 验证卡片被消费但授权失败后
// （如未开通企业邮箱），用户再次登录能收到新的卡片，而不是被冷却拦住。
func TestExternalAuthCardResentAfterFailedCallback(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: ""})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次应推送卡片并返回指引页，实际 %d", rec.Code)
	}
	_, cards, _ := mock.stats()
	if len(cards) != 1 {
		t.Fatalf("应推送 1 张卡片，实际 %d", len(cards))
	}
	state := stateFromAuthURL(t, cards[0].URL)
	code, _ := callCallback(t, srv, "/wecom/callback?state="+url.QueryEscape(state)+"&code=CODE1")
	if code != http.StatusForbidden {
		t.Fatalf("biz_mail 为空应返回 403 错误页，实际 %d", code)
	}

	rec = loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("再次登录应重新推送并返回指引页，实际 %d", rec.Code)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 2 {
		t.Fatalf("回调消费 state 后应允许重新推送，sendCalls=%d", sendCalls)
	}
}

// TestWecomOAuthAuthCardSent 验证 wecom_oauth 模式共用同一套推送逻辑。
func TestWecomOAuthAuthCardSent(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "shi@example.edu.cn"})
	store := newMemMappingStore()
	cfg := newOAuthTestConfig(mock.URL)
	cfg.WecomSendAuthMessage = true
	srv := newOAuthTestServer(cfg, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("wecom_oauth 模式应推送卡片并返回指引页，实际 %d", rec.Code)
	}
	sendCalls, cards, _ := mock.stats()
	if sendCalls != 1 || len(cards) != 1 || cards[0].Touser != "24548" {
		t.Fatalf("应给 24548 推送 1 张卡片，calls=%d cards=%+v", sendCalls, cards)
	}
}

// TestAuthMessageSentPageEscapesSchool 验证指引页对学校名做 HTML 转义且无外链资源。
func TestAuthMessageSentPageEscapesSchool(t *testing.T) {
	srv := &server{cfg: &Config{
		SchoolName:    `<script>alert(1)</script>`,
		WecomStateTTL: 300 * time.Second,
	}}
	rec := httptest.NewRecorder()
	srv.handleAuthMessageSent(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	body := rec.Body.String()
	if strings.Contains(body, "<script>") {
		t.Fatalf("页面未转义学校名: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("页面应转义并展示学校名")
	}
	if !strings.Contains(body, "5 分钟内有效") {
		t.Error("页面应展示 state 有效期文案")
	}
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Error("指引页不应包含任何外部资源链接")
	}
}

// TestLoadConfigSendAuthMessageFlag 验证开关默认开启、可显式关闭。
func TestLoadConfigSendAuthMessageFlag(t *testing.T) {
	base := func(t *testing.T) {
		t.Helper()
		setValidConfig(t)
		t.Setenv("MAIL_RESOLVER", "external_db")
		t.Setenv("EXT_DB_DSN", "mailcas:pw@tcp(10.0.0.8:3306)/portal8?timeout=5s")
		t.Setenv("EXT_MAIL_ALLOW_DOMAINS", "nfu.edu.cn,stu.nfu.edu.cn")
		t.Setenv("EXT_USER_TABLE", "user")
		t.Setenv("EXT_SSO_TABLE", "exmail_sso")
		t.Setenv("EXT_ALLOWED_STATUS", "1")
		t.Setenv("EXT_MAIL_MAX_LEN", "50")
		t.Setenv("EXT_ROLE_DOMAIN_MAP", "")
		t.Setenv("EXT_TRACK_LAST_CHECK", "")
		t.Setenv("ERROR_PAGE_URL", "")
	}
	t.Run("未配置默认开启", func(t *testing.T) {
		base(t)
		t.Setenv("WXWORK_SEND_AUTH_MESSAGE", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("应加载成功: %v", err)
		}
		if !cfg.WecomSendAuthMessage {
			t.Fatal("WXWORK_SEND_AUTH_MESSAGE 未配置时应默认开启")
		}
	})
	t.Run("显式关闭", func(t *testing.T) {
		base(t)
		t.Setenv("WXWORK_SEND_AUTH_MESSAGE", "false")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("应加载成功: %v", err)
		}
		if cfg.WecomSendAuthMessage {
			t.Fatal("WXWORK_SEND_AUTH_MESSAGE=false 应关闭推送")
		}
	})
	t.Run("配置摘要包含开关", func(t *testing.T) {
		base(t)
		t.Setenv("WXWORK_SEND_AUTH_MESSAGE", "true")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("应加载成功: %v", err)
		}
		found := false
		for i := 0; i+1 < len(cfg.summary()); i += 2 {
			if cfg.summary()[i] == "wxwork_send_auth_message" && cfg.summary()[i+1] == true {
				found = true
			}
		}
		if !found {
			t.Error("启动日志摘要应包含 wxwork_send_auth_message=true")
		}
	})
}

// ----------------------------------------------------------------------------
// 指引页自动刷新与等待状态（授权完成后原浏览器自动进入邮箱）
// ----------------------------------------------------------------------------

// loginWithCookie 带指定等待 cookie 驱动 handleLogin。
func loginWithCookie(srv *server, target, ua string, value string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if value != "" {
		req.AddCookie(&http.Cookie{Name: authWaitCookieName, Value: value})
	}
	rec := httptest.NewRecorder()
	srv.handleLogin(rec, req)
	return rec
}

// findResponseCookie 从响应头里取指定名字的 Set-Cookie。
func findResponseCookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// TestAuthWaitValueRoundTrip 验证等待 cookie 值的编码/解析与非法输入拒绝。
func TestAuthWaitValueRoundTrip(t *testing.T) {
	exp := time.Unix(1735689600, 0)
	hash := authWaitUIDHash("24548")
	v := encodeAuthWaitValue(exp, 2, hash)
	st, ok := parseAuthWaitValue(v)
	if !ok {
		t.Fatalf("合法值应解析成功: %q", v)
	}
	if !st.Expires.Equal(exp) || st.Count != 2 || st.UIDHash != hash {
		t.Fatalf("解析结果不符: %+v", st)
	}
	bad := []string{
		"",
		"v2.1735689600.1." + hash,
		"v1.abc.1." + hash,
		"v1.0.1." + hash,
		"v1.1735689600.0." + hash,
		"v1.1735689600.99." + hash,
		"v1.1735689600.1.short",
		"v1.1735689600.1",
	}
	for _, b := range bad {
		if _, ok := parseAuthWaitValue(b); ok {
			t.Errorf("非法值不应解析成功: %q", b)
		}
	}
}

// TestAuthMessageSentPageAutoRefresh 验证指引页带自动刷新 meta 与说明文案，
// 且刷新目标是同源相对路径（不含外链、不含脚本）。
func TestAuthMessageSentPageAutoRefresh(t *testing.T) {
	srv := &server{cfg: &Config{
		SchoolName:    "示例大学",
		LoginPath:     "/sso/login",
		WecomStateTTL: 300 * time.Second,
	}}
	rec := httptest.NewRecorder()
	srv.handleAuthMessageSent(rec, httptest.NewRequest(http.MethodGet, "/sso/login", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`<meta http-equiv="refresh" content="5;url=/sso/login">`,
		"本页面会自动刷新",
		"无需手动操作",
		"5 分钟内有效",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("指引页缺少 %q", want)
		}
	}
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Error("指引页不应包含外部资源链接")
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "javascript:") {
		t.Error("指引页不应包含脚本")
	}
}

// TestExternalAuthWaitRendersWithoutResendingCard 验证等待状态机：
//  1. 首次推送成功写等待 cookie（HttpOnly/SameSite=Lax/Path=/login/Secure）；
//  2. 有效期内刷新只重绘指引页，即使冷却器被清空也不重复推送；
//  3. 卡片过期后自动补发新卡片（计数递增），最多 authWaitMaxRenew 张；
//  4. 达到上限后展示「授权链接已过期」页：不再刷新、不再推送、清除 cookie。
func TestExternalAuthWaitRendersWithoutResendingCard(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)
	uidHash := authWaitUIDHash("24548")

	// 1. 首次：推送卡片 + 写等待 cookie count=1
	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次应返回 200 指引页，实际 %d", rec.Code)
	}
	ck := findResponseCookie(rec, authWaitCookieName)
	if ck == nil {
		t.Fatal("推送成功后应写入等待 cookie")
	}
	st, ok := parseAuthWaitValue(ck.Value)
	if !ok || st.Count != 1 || st.UIDHash != uidHash {
		t.Fatalf("等待 cookie 值不符: %q (%+v)", ck.Value, st)
	}
	if !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/login" || !ck.Secure || ck.MaxAge <= 0 {
		t.Fatalf("等待 cookie 属性不符: %+v", ck)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("应推送 1 次，实际 %d", sendCalls)
	}

	// 2. 有效期内刷新：只重绘，不推送（故意清掉冷却记录，确保拦截来自等待状态）
	srv.resolver.(*externalDBResolver).notify.forget("24548")
	rec = loginWithCookie(srv, "/login?ticket=ST-2", uaExternalBrowser, ck.Value)
	if rec.Code != http.StatusOK {
		t.Fatalf("等待期内刷新应返回 200 指引页，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Error("等待期内重绘的指引页仍应带自动刷新")
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("等待期内刷新不应重复推送，sendCalls=%d", sendCalls)
	}

	// 3. 卡片过期（count=1 < 上限）：自动补发，计数变 2
	srv.resolver.(*externalDBResolver).notify.forget("24548")
	expired1 := encodeAuthWaitValue(time.Now().Add(-time.Second), 1, uidHash)
	rec = loginWithCookie(srv, "/login?ticket=ST-3", uaExternalBrowser, expired1)
	if rec.Code != http.StatusOK {
		t.Fatalf("卡片过期应补发并返回指引页，实际 %d", rec.Code)
	}
	ck = findResponseCookie(rec, authWaitCookieName)
	if st, ok = parseAuthWaitValue(ck.Value); !ok || st.Count != 2 {
		t.Fatalf("补发后计数应为 2，实际 %q", ck.Value)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 2 {
		t.Fatalf("卡片过期应补发 1 次，sendCalls=%d", sendCalls)
	}

	// 4. 再次过期（count=2）：再补发一次，计数变 3（达到上限）
	srv.resolver.(*externalDBResolver).notify.forget("24548")
	expired2 := encodeAuthWaitValue(time.Now().Add(-time.Second), 2, uidHash)
	rec = loginWithCookie(srv, "/login?ticket=ST-4", uaExternalBrowser, expired2)
	ck = findResponseCookie(rec, authWaitCookieName)
	if st, ok = parseAuthWaitValue(ck.Value); !ok || st.Count != 3 {
		t.Fatalf("第二次补发后计数应为 3，实际 %q", ck.Value)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 3 {
		t.Fatalf("应共推送 3 次，sendCalls=%d", sendCalls)
	}

	// 5. 计数已达上限：展示过期页，不再推送、不再自动刷新，并清除 cookie
	srv.resolver.(*externalDBResolver).notify.forget("24548")
	expired3 := encodeAuthWaitValue(time.Now().Add(-time.Second), 3, uidHash)
	rec = loginWithCookie(srv, "/login?ticket=ST-5", uaExternalBrowser, expired3)
	if rec.Code != http.StatusOK {
		t.Fatalf("达到上限应返回过期提示页，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "授权链接已过期") || !strings.Contains(body, `href="/login"`) {
		t.Errorf("过期页内容不符: %s", body)
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("过期页不应再自动刷新")
	}
	if clr := findResponseCookie(rec, authWaitCookieName); clr == nil || clr.MaxAge >= 0 {
		t.Error("过期页应清除等待 cookie")
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 3 {
		t.Fatalf("达到上限后不应再推送，sendCalls=%d", sendCalls)
	}
}

// TestAuthWaitCookieBoundToUID 验证等待 cookie 绑定本人：换人/伪造哈希不命中等待分支。
func TestAuthWaitCookieBoundToUID(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	// 拿着别人的（有效期内、count=2）等待 cookie 来登录：应视为无等待状态，正常推送并重置计数为 1
	other := encodeAuthWaitValue(time.Now().Add(5*time.Minute), 2, authWaitUIDHash("99999"))
	rec := loginWithCookie(srv, "/login?ticket=ST-1", uaExternalBrowser, other)
	if rec.Code != http.StatusOK {
		t.Fatalf("应正常推送并返回指引页，实际 %d", rec.Code)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("他人等待状态不应抑制推送，sendCalls=%d", sendCalls)
	}
	ck := findResponseCookie(rec, authWaitCookieName)
	if st, ok := parseAuthWaitValue(ck.Value); !ok || st.Count != 1 || st.UIDHash != authWaitUIDHash("24548") {
		t.Fatalf("应写入本人 count=1 的等待 cookie，实际 %q", ck.Value)
	}
}

// TestExternalAuthWaitAutoEntersMailboxAfterAuth 验证用户在企微完成授权后，
// 门户原浏览器标签页的自动刷新会直接进入邮箱（并清除等待 cookie）。
func TestExternalAuthWaitAutoEntersMailboxAfterAuth(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "24548@stu.nfu.edu.cn"})
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1)
	srv := newNotifyExternalServer(t, mock.URL, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次应返回指引页，实际 %d", rec.Code)
	}
	ck := findResponseCookie(rec, authWaitCookieName)
	if ck == nil {
		t.Fatal("应写入等待 cookie")
	}
	_, cards, _ := mock.stats()
	if len(cards) != 1 {
		t.Fatalf("应推送 1 张卡片，实际 %d", len(cards))
	}
	state := stateFromAuthURL(t, cards[0].URL)
	if code, _ := callCallback(t, srv, "/wecom/callback?state="+url.QueryEscape(state)+"&code=CODE1"); code != http.StatusFound {
		t.Fatalf("回调应完成回写并 302，实际 %d", code)
	}

	// 指引页自动刷新（带等待 cookie 回到 /login）
	rec = loginWithCookie(srv, "/login?ticket=ST-2", uaExternalBrowser, ck.Value)
	if rec.Code != http.StatusFound {
		t.Fatalf("授权完成后刷新应直接 302 进邮箱，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("应跳企业邮一次性登录链接，实际 %q", loc)
	}
	if clr := findResponseCookie(rec, authWaitCookieName); clr == nil || clr.MaxAge >= 0 {
		t.Error("进入邮箱后应清除等待 cookie")
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("刷新进入邮箱不应再推送卡片，sendCalls=%d", sendCalls)
	}
}

// TestWecomOAuthWaitAutoEntersAfterCallback 验证 wecom_oauth 模式同样支持
// 「原浏览器自动刷新进入邮箱」。
func TestWecomOAuthWaitAutoEntersAfterCallback(t *testing.T) {
	mock := newNotifyMock(t, notifyMockOpts{bizMail: "shi@example.edu.cn"})
	store := newMemMappingStore()
	cfg := newOAuthTestConfig(mock.URL)
	cfg.WecomSendAuthMessage = true
	srv := newOAuthTestServer(cfg, store)

	rec := loginWithUA(srv, "/login?ticket=ST-1", uaExternalBrowser)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次应返回指引页，实际 %d", rec.Code)
	}
	ck := findResponseCookie(rec, authWaitCookieName)
	if ck == nil {
		t.Fatal("应写入等待 cookie")
	}
	_, cards, _ := mock.stats()
	if len(cards) != 1 {
		t.Fatalf("应推送 1 张卡片，实际 %d", len(cards))
	}
	state := stateFromAuthURL(t, cards[0].URL)
	if code, _ := callCallback(t, srv, "/wecom/callback?state="+url.QueryEscape(state)+"&code=CODE1"); code != http.StatusFound {
		t.Fatalf("回调应落库并 302，实际 %d", code)
	}

	rec = loginWithCookie(srv, "/login?ticket=ST-2", uaExternalBrowser, ck.Value)
	if rec.Code != http.StatusFound {
		t.Fatalf("授权完成后刷新应直接 302 进邮箱，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("应跳企业邮一次性登录链接，实际 %q", loc)
	}
	if sendCalls, _, _ := mock.stats(); sendCalls != 1 {
		t.Fatalf("刷新进入邮箱不应再推送卡片，sendCalls=%d", sendCalls)
	}
}

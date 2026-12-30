package main

import (
	"context"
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
// 测试替身：内存映射存储
// ----------------------------------------------------------------------------

type memMappingStore struct {
	mu          sync.Mutex
	m           map[string]mailMapping
	invalidated []string
	failLookup  bool
	failUpsert  bool
}

func newMemMappingStore() *memMappingStore {
	return &memMappingStore{m: make(map[string]mailMapping)}
}

func (s *memMappingStore) Lookup(_ context.Context, userid string) (mailMapping, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLookup {
		return mailMapping{}, false, fmt.Errorf("模拟数据库故障")
	}
	m, ok := s.m[userid]
	return m, ok, nil
}

func (s *memMappingStore) Upsert(_ context.Context, userid, mail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failUpsert {
		return fmt.Errorf("模拟写入故障")
	}
	s.m[userid] = mailMapping{Mail: mail, UpdatedAt: time.Now()}
	return nil
}

func (s *memMappingStore) Invalidate(_ context.Context, userid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, userid)
	s.invalidated = append(s.invalidated, userid)
	return nil
}

func (s *memMappingStore) Ping(context.Context) error { return nil }
func (s *memMappingStore) Close() error               { return nil }

// ----------------------------------------------------------------------------
// 测试替身：CAS + 企微 OAuth + 企业邮 一体 mock
// ----------------------------------------------------------------------------

type oauthMockOpts struct {
	userid          string // getuserinfo 返回的 userid，默认 24548（与 CAS 一致）
	ticket          string // 默认 TICKET1
	bizMail         string // getuserdetail 返回的 biz_mail，默认 shi@example.edu.cn
	userInfoErr     int    // getuserinfo 业务错误码
	detailErr       int    // getuserdetail 业务错误码
	loginErr        int    // 企业邮 get_login_url 业务错误码
	expireTokenOnce bool   // getuserinfo 首次返回 42001，验证自动刷新重试
}

func newOAuthMock(t *testing.T, opts oauthMockOpts) *httptest.Server {
	t.Helper()
	if opts.userid == "" {
		opts.userid = "24548"
	}
	if opts.ticket == "" {
		opts.ticket = "TICKET1"
	}
	if opts.bizMail == "" && opts.detailErr == 0 {
		opts.bizMail = "shi@example.edu.cn"
	}
	var userinfoCalls int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/serviceValidate":
			if r.URL.Query().Get("ticket") == "ST-BAD" {
				_, _ = w.Write([]byte(`<serviceResponse><authenticationFailure code="INVALID_TICKET"/></serviceResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<serviceResponse><authenticationSuccess><user>24548</user></authenticationSuccess></serviceResponse>`))
		case "/cgi-bin/gettoken":
			switch r.URL.Query().Get("corpid") {
			case "ww_wecom":
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_WECOM","expires_in":7200}`))
			case "ww_exmail":
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
			default:
				_, _ = w.Write([]byte(`{"errcode":40013,"errmsg":"invalid corpid"}`))
			}
		case "/cgi-bin/auth/getuserinfo":
			userinfoCalls++
			if opts.expireTokenOnce && userinfoCalls == 1 {
				_, _ = w.Write([]byte(`{"errcode":42001,"errmsg":"access_token expired"}`))
				return
			}
			if opts.userInfoErr != 0 {
				fmt.Fprintf(w, `{"errcode":%d,"errmsg":"mock error"}`, opts.userInfoErr)
				return
			}
			fmt.Fprintf(w, `{"errcode":0,"userid":%q,"user_ticket":%q}`, opts.userid, opts.ticket)
		case "/cgi-bin/auth/getuserdetail":
			if r.Method != http.MethodPost {
				t.Errorf("getuserdetail 应为 POST，实际 %s", r.Method)
			}
			if opts.detailErr != 0 {
				fmt.Fprintf(w, `{"errcode":%d,"errmsg":"mock error"}`, opts.detailErr)
				return
			}
			fmt.Fprintf(w, `{"errcode":0,"biz_mail":%q}`, opts.bizMail)
		case "/cgi-bin/service/get_login_url":
			if opts.loginErr != 0 {
				fmt.Fprintf(w, `{"errcode":%d,"errmsg":"mock error"}`, opts.loginErr)
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func newOAuthTestConfig(mockURL string) *Config {
	return &Config{
		SchoolName:            "example",
		PublicBaseURL:         "https://mailcas.example.edu.cn",
		LoginPath:             "/login",
		CASBaseURL:            mockURL,
		CASLoginPath:          "/login",
		CASValidatePath:       "/serviceValidate",
		MailResolver:          "wecom_oauth",
		WecomCorpID:           "ww_wecom",
		WecomSecret:           "s1",
		WecomUserIDTemplate:   "{uid}",
		WecomAgentID:          1000002,
		WecomCallbackPath:     "/wecom/callback",
		WecomStateTTL:         300 * time.Second,
		WecomAPIBase:          mockURL + "/cgi-bin",
		WecomAuthorizeBase:    mockURL,
		WecomMailAllowDomains: []string{"example.edu.cn"},
		ExmailCorpID:          "ww_exmail",
		ExmailSecret:          "s2",
		FallbackURL:           "https://mail.example.edu.cn/",
		HTTPTimeout:           5 * time.Second,
		TokenCacheSkew:        200 * time.Second,
	}
}

func newOAuthTestServer(cfg *Config, store mappingStore) *server {
	client := newHTTPClient(cfg.HTTPTimeout)
	return &server{
		cfg:    cfg,
		client: client,
		resolver: &wecomOAuthResolver{
			client:        client,
			cfg:           cfg,
			cache:         &tokenCache{},
			store:         store,
			states:        newOAuthStateStore(cfg.WecomStateTTL, 10000),
			apiBase:       cfg.WecomAPIBase,
			authorizeBase: cfg.WecomAuthorizeBase,
			logger:        newLogger("error"),
		},
		exmail: &exmailClient{
			client:  client,
			cfg:     cfg,
			cache:   &tokenCache{},
			apiBase: cfg.WecomAPIBase,
		},
		metrics: newMetrics(),
		logger:  newLogger("error"),
		mapping: store,
	}
}

// callLogin 驱动 handleLogin 并返回 302 目标。
func callLogin(t *testing.T, srv *server, target string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("期望 302，实际 %d", rec.Code)
	}
	return rec.Header().Get("Location")
}

// callCallback 驱动 handleWecomCallback 并返回状态码与 302 目标。
func callCallback(t *testing.T, srv *server, target string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleWecomCallback(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec.Code, rec.Header().Get("Location")
}

// stateFromAuthURL 从授权页 URL 中提取 state 参数。
func stateFromAuthURL(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(strings.TrimSuffix(authURL, "#wechat_redirect"))
	if err != nil {
		t.Fatalf("授权 URL 解析失败: %v", err)
	}
	return u.Query().Get("state")
}

// ----------------------------------------------------------------------------
// 端到端与安全用例
// ----------------------------------------------------------------------------

func TestOAuthFlowEndToEnd(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newOAuthTestConfig(mock.URL)
	store := newMemMappingStore()
	srv := newOAuthTestServer(cfg, store)

	// 1. 无 ticket → CAS 登录页
	loc := callLogin(t, srv, "/login")
	if !strings.HasPrefix(loc, mock.URL+"/login?service=") {
		t.Fatalf("应跳 CAS 登录页，实际 %s", loc)
	}

	// 2. CAS 回调成功但映射未命中 → 302 企微授权页（第②层静默授权）
	loc = callLogin(t, srv, "/login?ticket=ST-OK")
	if !strings.HasPrefix(loc, mock.URL+"/connect/oauth2/authorize?") {
		t.Fatalf("应跳企微授权页，实际 %s", loc)
	}
	if !strings.HasSuffix(loc, "#wechat_redirect") {
		t.Fatalf("授权 URL 必须以字面 #wechat_redirect 结尾（不能编码），实际 %s", loc)
	}
	u, _ := url.Parse(strings.TrimSuffix(loc, "#wechat_redirect"))
	q := u.Query()
	if q.Get("scope") != "snsapi_privateinfo" || q.Get("agentid") != "1000002" ||
		q.Get("appid") != "ww_wecom" || q.Get("response_type") != "code" {
		t.Fatalf("授权参数不符: %s", loc)
	}
	if q.Get("redirect_uri") != "https://mailcas.example.edu.cn/wecom/callback" {
		t.Fatalf("redirect_uri 不符: %s", q.Get("redirect_uri"))
	}
	state := q.Get("state")
	if len(state) != 32 {
		t.Fatalf("state 应为 32 位十六进制随机值，实际 %q", state)
	}

	// 3. 授权回调：code -> userid+ticket -> biz_mail -> 落库 -> 302 进邮箱
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("回调应 302 进邮箱，实际 %d %s", code, loc)
	}
	if m, ok := store.m["24548"]; !ok || m.Mail != "shi@example.edu.cn" {
		t.Fatalf("映射未正确落库: %+v", store.m)
	}

	// 4. 再次登录：映射命中 → 无感直达（不再触发授权）
	loc = callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("映射命中应直接进邮箱，实际 %s", loc)
	}
}

func TestOAuthStateReplayRejected(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), newMemMappingStore())

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	if code, _ := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state); code != http.StatusFound {
		t.Fatalf("首次回调应成功，实际 %d", code)
	}
	// 同一 state 重放：必须拒绝并兜底
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != srv.cfg.FallbackURL {
		t.Fatalf("state 重放应兜底，实际 %d %s", code, loc)
	}
}

func TestOAuthStateMissingOrUnknown(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), newMemMappingStore())

	for _, target := range []string{
		"/wecom/callback?code=CODE1",               // 缺 state
		"/wecom/callback?state=abc",                // 缺 code
		"/wecom/callback?code=CODE1&state=unknown", // 未知 state
	} {
		code, loc := callCallback(t, srv, target)
		if code != http.StatusFound || loc != srv.cfg.FallbackURL {
			t.Fatalf("%s 应兜底，实际 %d %s", target, code, loc)
		}
	}
}

func TestOAuthStateExpired(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newOAuthTestConfig(mock.URL)
	srv := newOAuthTestServer(cfg, newMemMappingStore())

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	// 人工把该 state 的过期时间拨到过去
	r := srv.resolver.(*wecomOAuthResolver)
	r.states.mu.Lock()
	e := r.states.entries[state]
	e.expires = time.Now().Add(-time.Second)
	r.states.entries[state] = e
	r.states.mu.Unlock()

	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != cfg.FallbackURL {
		t.Fatalf("过期 state 应兜底，实际 %d %s", code, loc)
	}
}

func TestOAuthIdentityMismatchRejected(t *testing.T) {
	// 企微授权返回的是别人的 userid：必须拒绝，不能把他人 biz_mail 绑给当前会话
	mock := newOAuthMock(t, oauthMockOpts{userid: "99999"})
	defer mock.Close()
	store := newMemMappingStore()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != srv.cfg.FallbackURL {
		t.Fatalf("身份不匹配应兜底，实际 %d %s", code, loc)
	}
	if len(store.m) != 0 {
		t.Fatalf("身份不匹配不得落库: %+v", store.m)
	}
}

func TestOAuthBizMailEmptyDegrades(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: " "})
	defer mock.Close()
	store := newMemMappingStore()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != srv.cfg.FallbackURL {
		t.Fatalf("未开通企业邮箱应兜底（手动登录），实际 %d %s", code, loc)
	}
	if len(store.m) != 0 {
		t.Fatalf("空 biz_mail 不得落库")
	}
}

func TestOAuthBizMailDomainRejected(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "someone@personal.com"})
	defer mock.Close()
	store := newMemMappingStore()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != srv.cfg.FallbackURL {
		t.Fatalf("域名不在白名单应兜底，实际 %d %s", code, loc)
	}
	if len(store.m) != 0 {
		t.Fatalf("白名单外的邮箱不得落库")
	}
}

func TestOAuthUpstreamErrorDegrades(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts oauthMockOpts
	}{
		{"getuserinfo失败", oauthMockOpts{userInfoErr: 40029}},
		{"getuserdetail失败", oauthMockOpts{detailErr: 60020}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newOAuthMock(t, tc.opts)
			defer mock.Close()
			srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), newMemMappingStore())
			loc := callLogin(t, srv, "/login?ticket=ST-OK")
			state := stateFromAuthURL(t, loc)
			code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
			if code != http.StatusFound || loc != srv.cfg.FallbackURL {
				t.Fatalf("上游失败应兜底，实际 %d %s", code, loc)
			}
		})
	}
}

func TestOAuthTokenExpiredAutoRetry(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{expireTokenOnce: true})
	defer mock.Close()
	store := newMemMappingStore()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("token 失效自动刷新后应成功，实际 %d %s", code, loc)
	}
}

func TestOAuthSelfHealAccountError(t *testing.T) {
	// 账号类业务错误（如 40003 无效 userid）：失效映射，下次登录重新授权
	mock := newOAuthMock(t, oauthMockOpts{loginErr: 40003})
	defer mock.Close()
	store := newMemMappingStore()
	_ = store.Upsert(context.Background(), "24548", "old@example.edu.cn")
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != srv.cfg.FallbackURL {
		t.Fatalf("get_login_url 失败应兜底，实际 %s", loc)
	}
	if len(store.invalidated) != 1 || store.invalidated[0] != "24548" {
		t.Fatalf("账号类错误应自愈失效映射: %+v", store.invalidated)
	}
	// 下一次登录：映射已失效 → 重新走授权
	loc = callLogin(t, srv, "/login?ticket=ST-OK")
	if !strings.Contains(loc, "/connect/oauth2/authorize") {
		t.Fatalf("自愈后应重新授权，实际 %s", loc)
	}
}

func TestOAuthSelfHealTransientNotCleared(t *testing.T) {
	// 全局/瞬时错误（系统繁忙/限流/权限）：不得清映射，避免授权风暴
	for _, errcode := range []int{-1, 45009, 60011, 60020, 42001} {
		t.Run(fmt.Sprintf("errcode=%d", errcode), func(t *testing.T) {
			mock := newOAuthMock(t, oauthMockOpts{loginErr: errcode})
			defer mock.Close()
			store := newMemMappingStore()
			_ = store.Upsert(context.Background(), "24548", "shi@example.edu.cn")
			srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

			loc := callLogin(t, srv, "/login?ticket=ST-OK")
			if loc != srv.cfg.FallbackURL {
				t.Fatalf("应兜底，实际 %s", loc)
			}
			if len(store.invalidated) != 0 {
				t.Fatalf("瞬时错误不得清映射: %+v", store.invalidated)
			}
		})
	}
}

func TestOAuthDBFailureDoesNotForceReauth(t *testing.T) {
	// 数据库故障：走兜底而非强制重新授权（避免故障放大成授权风暴）
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	store := newMemMappingStore()
	store.failLookup = true
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != srv.cfg.FallbackURL {
		t.Fatalf("数据库故障应兜底，实际 %s", loc)
	}
}

func TestOAuthMappingTTLForcesReauth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newOAuthTestConfig(mock.URL)
	cfg.WecomMappingTTL = time.Hour
	store := newMemMappingStore()
	store.m["24548"] = mailMapping{Mail: "shi@example.edu.cn", UpdatedAt: time.Now().Add(-2 * time.Hour)}
	srv := newOAuthTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if !strings.Contains(loc, "/connect/oauth2/authorize") {
		t.Fatalf("超龄映射应重新授权，实际 %s", loc)
	}
}

func TestOAuthCallbackMethodNotAllowed(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	srv := newOAuthTestServer(newOAuthTestConfig(mock.URL), newMemMappingStore())
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		srv.handleWecomCallback(rec, httptest.NewRequest(method, "/wecom/callback", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 应 405，实际 %d", method, rec.Code)
		}
	}
}

func TestOAuthStateStoreCap(t *testing.T) {
	s := newOAuthStateStore(time.Minute, 2)
	if _, err := s.issue("u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.issue("u2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.issue("u3"); err == nil {
		t.Fatal("达到容量上限应拒绝签发")
	}
}

func TestValidBizMail(t *testing.T) {
	cases := []struct {
		mail   string
		allow  []string
		wantOK bool
	}{
		{"shi@example.edu.cn", nil, true},
		{"shi@example.edu.cn", []string{"example.edu.cn"}, true},
		{"shi@sub.example.edu.cn", []string{"example.edu.cn"}, true},
		{"shi@personal.com", []string{"example.edu.cn"}, false},
		{"no-at-sign", nil, false},
		{"a@@b.com", nil, false},
		{"@example.edu.cn", nil, false},
		{"shi@", nil, false},
		{"shi @example.edu.cn", nil, false},
		{strings.Repeat("a", 120) + "@example.edu.cn", nil, false}, // 超 128
	}
	for _, tc := range cases {
		if got := validBizMail(tc.mail, tc.allow); got != tc.wantOK {
			t.Errorf("validBizMail(%q, %v) = %v，期望 %v", tc.mail, tc.allow, got, tc.wantOK)
		}
	}
}

// ----------------------------------------------------------------------------
// 配置校验用例（wecom_oauth 模式）
// ----------------------------------------------------------------------------

func TestLoadConfigWecomOAuthRequired(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MAIL_RESOLVER", "wecom_oauth")
	t.Setenv("MYSQL_DSN", "")
	t.Setenv("WXWORK_AGENTID", "1000002")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "MYSQL_DSN") {
		t.Fatalf("缺 MYSQL_DSN 应 fail fast，实际 %v", err)
	}

	t.Setenv("MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=true")
	t.Setenv("WXWORK_AGENTID", "0")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "WXWORK_AGENTID") {
		t.Fatalf("缺 WXWORK_AGENTID 应 fail fast，实际 %v", err)
	}
}

func TestLoadConfigWecomOAuthValid(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MAIL_RESOLVER", "wecom_oauth")
	t.Setenv("MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=true")
	t.Setenv("WXWORK_AGENTID", "1000002")
	t.Setenv("WXWORK_MAIL_ALLOW_DOMAINS", "example.edu.cn, mail.example.edu.cn")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("期望加载成功: %v", err)
	}
	if cfg.WecomCallbackPath != "/wecom/callback" || cfg.WecomStateTTL != 300*time.Second {
		t.Fatalf("OAuth 默认值不符: %+v", cfg)
	}
	if len(cfg.WecomMailAllowDomains) != 2 {
		t.Fatalf("域名白名单解析不符: %+v", cfg.WecomMailAllowDomains)
	}
	// 摘要绝不回显 DSN（含密码）
	summary := fmt.Sprint(cfg.summary())
	if strings.Contains(summary, "pass") || strings.Contains(summary, "tcp(") {
		t.Fatalf("配置摘要泄露 DSN: %s", summary)
	}
}

func TestLoadConfigWecomOAuthCallbackConflict(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MAIL_RESOLVER", "wecom_oauth")
	t.Setenv("MYSQL_DSN", "user:pass@tcp(127.0.0.1:3306)/mailcas?parseTime=true")
	t.Setenv("WXWORK_AGENTID", "1000002")
	for _, p := range []string{"/login", "/healthz", "/metrics"} {
		t.Setenv("WXWORK_CALLBACK_PATH", p)
		if _, err := loadConfig(); err == nil {
			t.Fatalf("回调路径 %s 与既有路由冲突应 fail fast", p)
		}
	}
}

func TestLoadConfigInvalidResolver(t *testing.T) {
	setValidConfig(t)
	t.Setenv("MAIL_RESOLVER", "ldap")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "wecom_oauth") {
		t.Fatalf("非法 MAIL_RESOLVER 应提示支持项，实际 %v", err)
	}
}

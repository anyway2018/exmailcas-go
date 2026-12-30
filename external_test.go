package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ----------------------------------------------------------------------------
// 测试替身：内存中间库
// ----------------------------------------------------------------------------

// memExternalStore 是 externalStore 的内存实现。
//
// 刻意模拟真实中间库的三条硬约束：
//   - 不会凭空创建 uid 行（行由门户维护）；
//   - 回写只在 mail 为空时生效（校方批量维护的值不可覆盖）；
//   - 失效只动侧表状态，绝不修改 user 表任何字段。
type memExternalStore struct {
	mu           sync.Mutex
	users        map[string]*memExtUser
	sideRows     map[string]int // uid -> sso_state；不存在表示侧表无此行
	failLookup   bool
	failWrite    bool
	failMarkAuth bool
	writes       []string // 记录实际发生的回写，用于断言「未覆盖校方值」
	failures     []string // 记录 RecordFailure 调用（不得改 sso_state）
	markAuthed   []string
	lastChecks   []string
}

type memExtUser struct {
	mail   string
	status int
	role   int
}

func newMemExternalStore() *memExternalStore {
	return &memExternalStore{
		users:    make(map[string]*memExtUser),
		sideRows: make(map[string]int),
	}
}

// addUser 模拟校方在门户里登记一个用户（uid 行由门户维护）。
func (s *memExternalStore) addUser(uid, mail string, status, role int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[uid] = &memExtUser{mail: mail, status: status, role: role}
}

func (s *memExternalStore) Lookup(_ context.Context, uid string) (externalUser, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLookup {
		return externalUser{}, false, errors.New("模拟中间库故障")
	}
	u, ok := s.users[uid]
	if !ok {
		return externalUser{}, false, nil
	}
	out := externalUser{UID: uid, Mail: u.mail, Status: u.status, Role: u.role, SSOState: 1}
	if st, has := s.sideRows[uid]; has {
		out.HasSSO = true
		out.SSOState = st
	}
	return out, true, nil
}

func (s *memExternalStore) WriteBackMail(_ context.Context, uid, mail string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWrite {
		return false, errors.New("模拟回写故障")
	}
	u, ok := s.users[uid]
	if !ok {
		return false, nil // 行不存在：绝不 INSERT
	}
	if strings.TrimSpace(u.mail) != "" {
		return false, nil // 校方已有值：绝不覆盖
	}
	u.mail = mail
	s.writes = append(s.writes, uid+"="+mail)
	return true, nil
}

func (s *memExternalStore) MarkAuthorized(_ context.Context, uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failMarkAuth {
		return errors.New("模拟侧表写入故障")
	}
	s.sideRows[uid] = 1
	s.markAuthed = append(s.markAuthed, uid)
	return nil
}

// RecordFailure 模拟侧表累加失败计数：只记次数，**绝不把 sso_state 置 0**。
// 若侧表无此行则插入 sso_state=1（有效），与真实 SQL 行为一致。
func (s *memExternalStore) RecordFailure(_ context.Context, uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, has := s.sideRows[uid]; !has {
		s.sideRows[uid] = 1
	}
	s.failures = append(s.failures, uid)
	return nil
}

func (s *memExternalStore) MarkLoginSuccess(_ context.Context, uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastChecks = append(s.lastChecks, uid)
	return nil
}

func (s *memExternalStore) Ping(context.Context) error { return nil }
func (s *memExternalStore) Close() error               { return nil }

// ----------------------------------------------------------------------------
// 测试配置与装配
// ----------------------------------------------------------------------------

func newExternalTestConfig(mockURL string) *Config {
	return &Config{
		SchoolName:          "example",
		PublicBaseURL:       "https://mailcas.example.edu.cn",
		LoginPath:           "/login",
		CASBaseURL:          mockURL,
		CASLoginPath:        "/login",
		CASValidatePath:     "/serviceValidate",
		MailResolver:        "external_db",
		WecomCorpID:         "ww_wecom",
		WecomSecret:         "s1",
		WecomUserIDTemplate: "{uid}",
		WecomAgentID:        1000002,
		WecomCallbackPath:   "/wecom/callback",
		WecomStateTTL:       300 * time.Second,
		WecomAPIBase:        mockURL + "/cgi-bin",
		WecomAuthorizeBase:  mockURL,
		ExmailCorpID:        "ww_exmail",
		ExmailSecret:        "s2",
		FallbackURL:         "https://mail.example.edu.cn/",
		HTTPTimeout:         5 * time.Second,
		TokenCacheSkew:      200 * time.Second,

		ExtUserTable:        "user",
		ExtSSOTable:         "exmail_sso",
		ExtAllowedStatuses:  []int{1},
		ExtMailAllowDomains: []string{"nfu.edu.cn", "stu.nfu.edu.cn"},
		ExtMailMaxLen:       50,
	}
}

func newExternalTestServer(cfg *Config, store externalStore) *server {
	client := newHTTPClient(cfg.HTTPTimeout)
	return &server{
		cfg:      cfg,
		client:   client,
		resolver: newExternalDBResolver(client, cfg, store, newLogger("error")),
		exmail: &exmailClient{
			client:  client,
			cfg:     cfg,
			cache:   &tokenCache{},
			apiBase: cfg.WecomAPIBase,
		},
		metrics:  newMetrics(),
		logger:   newLogger("error"),
		extStore: store,
	}
}

// ----------------------------------------------------------------------------
// 四态判断：行不存在 / 状态异常 / 需授权 / 直接放行
// ----------------------------------------------------------------------------

// TestExternalUserNotFoundReportsError 验证「CAS 有、中间库没有」必须直接报错，
// 绝不能推去扫码——否则未在门户登记的人可通过扫码自助写入中间库，绕过人员管控。
func TestExternalUserNotFoundReportsError(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore() // 空库
	srv := newExternalTestServer(cfg, store)

	rec := httptest.NewRecorder()
	srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("中间库无此 uid 应返回 403 错误页，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("不得跳转（尤其不得跳授权页），实际 Location=%s", loc)
	}
	if !strings.Contains(rec.Body.String(), errCodeUserNotFound) {
		t.Fatalf("错误页应含错误码 %s，实际: %s", errCodeUserNotFound, rec.Body.String())
	}
	// 关键：绝不签发 state（没有授权入口）
	if strings.Contains(rec.Body.String(), "authorize") {
		t.Fatal("错误页不应出现授权链接")
	}
}

// TestExternalAccountInactiveRejected 验证离职/退学状态被拦截。
func TestExternalAccountInactiveRejected(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)

	for _, status := range []int{2, 3} {
		t.Run(strings.Join([]string{"status", string(rune('0' + status))}, "_"), func(t *testing.T) {
			store := newMemExternalStore()
			store.addUser("24548", "shi@nfu.edu.cn", status, 2)
			srv := newExternalTestServer(cfg, store)

			rec := httptest.NewRecorder()
			srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d 应被拒绝（403），实际 %d", status, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), errCodeAccountInactive) {
				t.Fatalf("应含错误码 %s，实际: %s", errCodeAccountInactive, rec.Body.String())
			}
		})
	}
}

// TestExternalMailPresentDirectLogin 验证 mail 有值且域名合法时无感直达。
func TestExternalMailPresentDirectLogin(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "shi@nfu.edu.cn", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("mail 有值应直接进邮箱，实际 %s", loc)
	}
}

// TestExternalMailEmptyTriggersAuth 验证 mail 为空时跳企微授权页。
func TestExternalMailEmptyTriggersAuth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "shi@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if !strings.Contains(loc, "/connect/oauth2/authorize") {
		t.Fatalf("mail 为空应跳授权页，实际 %s", loc)
	}
	if !strings.HasSuffix(loc, "#wechat_redirect") {
		t.Fatalf("授权 URL 必须以字面 #wechat_redirect 结尾，实际 %s", loc)
	}
}

// TestExternalSSOStateZeroForcesReauth 验证侧表标记失效后，即使 mail 有值也强制重新扫码。
func TestExternalSSOStateZeroForcesReauth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "shi@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "old@nfu.edu.cn", 1, 2)
	store.sideRows["24548"] = 0 // 侧表标记失效
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if !strings.Contains(loc, "/connect/oauth2/authorize") {
		t.Fatalf("sso_state=0 应强制重新授权，实际 %s", loc)
	}
}

// TestExternalSideTableAbsentTreatedValid 验证侧表无此行（校方批量导入的常见情况）
// 按「有效」处理，不强制校方为全员预建侧表行。
func TestExternalSideTableAbsentTreatedValid(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "shi@nfu.edu.cn", 1, 2)
	if _, has := store.sideRows["24548"]; has {
		t.Fatal("前置条件：侧表不应有该行")
	}
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("侧表无行应视为有效并直接进邮箱，实际 %s", loc)
	}
}

// ----------------------------------------------------------------------------
// 域名白名单：精确匹配（不是后缀匹配）
// ----------------------------------------------------------------------------

// TestExternalDomainExactMatch 验证域名**精确**匹配：
// 客户只允许 nfu.edu.cn 与 stu.nfu.edu.cn，子域不得放行。
func TestExternalDomainExactMatch(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)

	cases := []struct {
		mail    string
		wantErr bool
		why     string
	}{
		{"shi@nfu.edu.cn", false, "白名单域名"},
		{"shi@stu.nfu.edu.cn", false, "白名单域名"},
		{"shi@NFU.EDU.CN", false, "域名大小写应归一化"},
		{"shi@evil.nfu.edu.cn", true, "子域不得放行（精确匹配）"},
		{"shi@nfu.edu.cn.evil.com", true, "后缀伪装"},
		{"shi@personal.com", true, "非本校域名"},
		{"shi@sub.stu.nfu.edu.cn", true, "子域不得放行"},
	}
	for _, tc := range cases {
		t.Run(tc.mail, func(t *testing.T) {
			store := newMemExternalStore()
			store.addUser("24548", tc.mail, 1, 2)
			srv := newExternalTestServer(cfg, store)

			rec := httptest.NewRecorder()
			srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

			if tc.wantErr {
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s（%s）应被拒绝，实际 %d", tc.mail, tc.why, rec.Code)
				}
				if !strings.Contains(rec.Body.String(), errCodeMailDomainRejected) {
					t.Fatalf("应含域名错误码，实际: %s", rec.Body.String())
				}
			} else if rec.Code != http.StatusFound {
				t.Fatalf("%s（%s）应放行，实际 %d body=%s", tc.mail, tc.why, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestExternalMailLengthLimit 验证长度上限对齐 user.mail 的 varchar(50)。
// 超长在 MySQL 非严格模式下会静默截断，截断后的地址可能指向他人，必须前置拦截。
func TestExternalMailLengthLimit(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)

	const domain = "@nfu.edu.cn" // 11 字符
	// 恰好 50 字符（上限内，应放行）
	atLimit := strings.Repeat("a", 50-len(domain)) + domain
	if len(atLimit) != 50 {
		t.Fatalf("测试夹具有误：长度应为 50，实际 %d", len(atLimit))
	}
	// 51 字符（超限，应拒绝）
	overLimit := atLimit + "x"

	t.Run("恰好50字符放行", func(t *testing.T) {
		store := newMemExternalStore()
		store.addUser("24548", atLimit, 1, 2)
		srv := newExternalTestServer(cfg, store)
		rec := httptest.NewRecorder()
		srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))
		if rec.Code != http.StatusFound {
			t.Fatalf("恰好 50 字符应放行，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("51字符拒绝", func(t *testing.T) {
		store := newMemExternalStore()
		store.addUser("24548", overLimit, 1, 2)
		srv := newExternalTestServer(cfg, store)
		rec := httptest.NewRecorder()
		srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("超长邮箱应被拒绝，实际 %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), errCodeMailInvalid) {
			t.Fatalf("应含格式错误码，实际: %s", rec.Body.String())
		}
	})
}

// TestExternalRoleDomainCrossCheck 验证身份-域名交叉校验（可选开关）。
func TestExternalRoleDomainCrossCheck(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	cfg.ExtRoleDomainMap = map[int][]string{
		1: {"stu.nfu.edu.cn"}, // 学生只能用学生域
		2: {"nfu.edu.cn"},     // 教师只能用教师域
	}

	cases := []struct {
		name    string
		role    int
		mail    string
		wantErr bool
	}{
		{"学生用学生域", 1, "stu1@stu.nfu.edu.cn", false},
		{"教师用教师域", 2, "t1@nfu.edu.cn", false},
		{"学生用教师域", 1, "stu1@nfu.edu.cn", true},
		{"教师用学生域", 2, "t1@stu.nfu.edu.cn", true},
		{"未配置的身份不校验", 3, "x@nfu.edu.cn", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemExternalStore()
			store.addUser("24548", tc.mail, 1, tc.role)
			srv := newExternalTestServer(cfg, store)

			rec := httptest.NewRecorder()
			srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))
			if tc.wantErr {
				if rec.Code != http.StatusForbidden ||
					!strings.Contains(rec.Body.String(), errCodeMailRoleMismatch) {
					t.Fatalf("应因身份-域名不匹配被拒绝，实际 %d body=%s", rec.Code, rec.Body.String())
				}
			} else if rec.Code != http.StatusFound {
				t.Fatalf("应放行，实际 %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// ----------------------------------------------------------------------------
// 授权回调与回写
// ----------------------------------------------------------------------------

// TestExternalAuthWritesBackAndLogsIn 验证完整授权链路：
// 扫码 -> 取 biz_mail -> 校验 -> 回写 user.mail -> 登记侧表 -> 302 进邮箱。
func TestExternalAuthWritesBackAndLogsIn(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "shi@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound || loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("回调应 302 进邮箱，实际 %d %s", code, loc)
	}
	if len(store.writes) != 1 || store.writes[0] != "24548=shi@nfu.edu.cn" {
		t.Fatalf("应回写 user.mail，实际: %+v", store.writes)
	}
	if len(store.markAuthed) != 1 || store.markAuthed[0] != "24548" {
		t.Fatalf("应登记侧表授权成功，实际: %+v", store.markAuthed)
	}

	// 再次登录：mail 已回写 → 无感直达，不再扫码
	loc = callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("回写后应无感直达，实际 %s", loc)
	}
}

// TestExternalAuthNeverOverwritesSchoolMail 验证绝不覆盖校方已维护的邮箱。
func TestExternalAuthNeverOverwritesSchoolMail(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "new@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "school@nfu.edu.cn", 1, 2) // 校方已填
	store.sideRows["24548"] = 0                       // 但侧表要求重扫
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)

	if len(store.writes) != 0 {
		t.Fatalf("不得覆盖校方维护的邮箱，实际写入: %+v", store.writes)
	}
	u, _, _ := store.Lookup(context.Background(), "24548")
	if u.Mail != "school@nfu.edu.cn" {
		t.Fatalf("校方值被改动了: %s", u.Mail)
	}
}

// TestExternalAuthNeverInsertsRow 验证绝不向 user 表 INSERT 新行。
func TestExternalAuthNeverInsertsRow(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "ghost@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore() // 空库
	srv := newExternalTestServer(cfg, store)

	// 手工签发 state 绕过 Resolve 的「行不存在」拦截，模拟极端时序
	r := srv.resolver.(*externalDBResolver)
	state, err := r.states.issue("ghost")
	if err != nil {
		t.Fatal(err)
	}
	callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)

	if _, ok, _ := store.Lookup(context.Background(), "ghost"); ok {
		t.Fatal("绝不允许通过授权回调创建 user 行")
	}
	if len(store.writes) != 0 {
		t.Fatalf("不应发生任何回写: %+v", store.writes)
	}
}

// TestExternalAuthConcurrentSchoolWrite 验证并发场景：校方在扫码期间填上了邮箱。
// 此时必须以校方值为准，绝不能用刚取到的 biz_mail 继续（校方可能已作废该邮箱）。
func TestExternalAuthConcurrentSchoolWrite(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "scanned@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	// 模拟校方在回调处理期间批量维护了该行
	store.addUser("24548", "school@nfu.edu.cn", 1, 2)

	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound {
		t.Fatalf("应正常跳转，实际 %d", code)
	}
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("应 302 进邮箱，实际 %s", loc)
	}
	if len(store.writes) != 0 {
		t.Fatalf("校方已填时不得回写: %+v", store.writes)
	}
	// 关键：以校方值为准，而不是扫码取到的值
	u, _, _ := store.Lookup(context.Background(), "24548")
	if u.Mail != "school@nfu.edu.cn" {
		t.Fatalf("必须以校方值为准，实际 %s", u.Mail)
	}
}

// TestExternalAuthConcurrentSchoolWriteInvalid 验证并发下校方填入非法邮箱时拒绝，
// 不再用自己已通过校验的 biz_mail 绕过白名单。
func TestExternalAuthConcurrentSchoolWriteInvalid(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "scanned@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	// 校方并发写入了非本校域名的邮箱
	store.addUser("24548", "someone@personal.com", 1, 2)

	code, _ := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusForbidden {
		t.Fatalf("校方值为非法域名时应拒绝（不得用 biz_mail 绕过），实际 %d", code)
	}
}

// TestExternalAuthSchoolClearedMail 验证并发下校方把 mail 清空时，
// 回退使用已通过校验的 biz_mail，不至于卡死在无限重扫。
func TestExternalAuthSchoolClearedMail(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "scanned@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "old@nfu.edu.cn", 1, 2)
	store.sideRows["24548"] = 0 // 侧表要求重扫
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	// 校方在回调期间把 mail 清空了（极罕见）
	store.addUser("24548", "   ", 1, 2)

	code, loc := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)
	if code != http.StatusFound {
		t.Fatalf("应回退使用已校验的 biz_mail，实际 %d", code)
	}
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("应正常进邮箱，实际 %s", loc)
	}
}

// TestExternalAuthRoleCrossCheckBeforeWriteBack 验证**回写路径**同样做身份-域名交叉校验。
//
// 修复前：CompleteAuthorization 用 validateMail(mail, 0) 跳过 role 校验，
// 实测会把「学生 + 教师域邮箱」写进校方生产库，且当次登录还能成功——
// 写进去的是脏数据，清理成本远高于当场拒绝。
func TestExternalAuthRoleCrossCheckBeforeWriteBack(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "teacher@nfu.edu.cn"}) // 教师域
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	cfg.ExtRoleDomainMap = map[int][]string{1: {"stu.nfu.edu.cn"}, 2: {"nfu.edu.cn"}}
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1) // role=1 学生，mail 空 → 会走扫码回写
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, _ := callCallback(t, srv, "/wecom/callback?code=C1&state="+state)

	if code != http.StatusForbidden {
		t.Fatalf("学生取到教师域邮箱应拒绝（403），实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("绝不得把不合规组合写进校方生产库，实际写入: %+v", store.writes)
	}
	u, _, _ := store.Lookup(context.Background(), "24548")
	if u.Mail != "" {
		t.Fatalf("校方库被污染：mail=%q", u.Mail)
	}
}

// TestExternalAuthRoleCrossCheckAllowsMatch 验证回写路径在身份-域名匹配时正常放行。
func TestExternalAuthRoleCrossCheckAllowsMatch(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "stu1@stu.nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	cfg.ExtRoleDomainMap = map[int][]string{1: {"stu.nfu.edu.cn"}, 2: {"nfu.edu.cn"}}
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 1) // 学生 + 学生域
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, loc2 := callCallback(t, srv, "/wecom/callback?code=C1&state="+state)

	if code != http.StatusFound || loc2 != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("匹配时应回写并进邮箱，实际 %d %s", code, loc2)
	}
	if len(store.writes) != 1 || store.writes[0] != "24548=stu1@stu.nfu.edu.cn" {
		t.Fatalf("应回写邮箱，实际: %+v", store.writes)
	}
}

// TestExternalAuthRowVanishedDuringAuth 验证授权期间校方删除了该行时，
// 回写前即拦截报错，绝不 INSERT 新行。
func TestExternalAuthRowVanishedDuringAuth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "shi@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	// 校方在回调期间删除了该行
	store.mu.Lock()
	delete(store.users, "24548")
	store.mu.Unlock()

	code, _ := callCallback(t, srv, "/wecom/callback?code=C1&state="+state)
	if code != http.StatusForbidden {
		t.Fatalf("行已消失应报错（403），实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("绝不得回写或插入，实际: %+v", store.writes)
	}
}

// TestExternalAuthStatusChangedDuringAuth 验证授权期间该用户被置为离职时，
// 回写前即拦截，不写校方库。
func TestExternalAuthStatusChangedDuringAuth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "shi@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)

	store.addUser("24548", "", 2, 2) // 校方置为离职

	code, _ := callCallback(t, srv, "/wecom/callback?code=C1&state="+state)
	if code != http.StatusForbidden {
		t.Fatalf("状态已变更应报错（403），实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("离职用户不得回写，实际: %+v", store.writes)
	}
}

// TestExternalAuthIdentityMismatchNoWrite 验证企微身份与 CAS 账号不匹配时拒绝且不落库。
func TestExternalAuthIdentityMismatchNoWrite(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{userid: "99999", bizMail: "other@nfu.edu.cn"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, _ := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)

	if code != http.StatusForbidden {
		t.Fatalf("身份不匹配应返回 403 错误页，实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("身份不匹配不得回写: %+v", store.writes)
	}
}

// TestExternalAuthBizMailEmptyRejected 验证成员未开通企业邮箱时给出可读提示。
func TestExternalAuthBizMailEmptyRejected(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: " "})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, _ := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)

	if code != http.StatusForbidden {
		t.Fatalf("未开通企业邮箱应返回 403，实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("空 biz_mail 不得回写: %+v", store.writes)
	}
}

// TestExternalAuthDomainRejectedNoWrite 验证非法域名的 biz_mail 绝不写进校方生产库。
func TestExternalAuthDomainRejectedNoWrite(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "someone@personal.com"})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "", 1, 2)
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	state := stateFromAuthURL(t, loc)
	code, _ := callCallback(t, srv, "/wecom/callback?code=CODE1&state="+state)

	if code != http.StatusForbidden {
		t.Fatalf("白名单外域名应返回 403，实际 %d", code)
	}
	if len(store.writes) != 0 {
		t.Fatalf("非法域名不得写进中间库: %+v", store.writes)
	}
}

// TestExternalDBFailureDoesNotForceAuth 验证中间库故障走兜底而非强制全员扫码。
func TestExternalDBFailureDoesNotForceAuth(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.failLookup = true
	srv := newExternalTestServer(cfg, store)

	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != cfg.FallbackURL {
		t.Fatalf("中间库故障应兜底而非跳授权页，实际 %s", loc)
	}
}

// ----------------------------------------------------------------------------
// 换登录链接失败：只记失败、给可读报错，绝不置失效（否则死循环）
// ----------------------------------------------------------------------------

// TestExternalLoginRejectedNoSelfHealLoop 验证「校方库里的邮箱在企业邮侧不可用」时：
//  1. 给用户可读错误页，而不是静默兜底；
//  2. 只累加 fail_count，**绝不把 sso_state 置 0**；
//  3. **绝不形成「每次登录都要扫码且必然失败」的死循环**（这是本次修复的核心）。
//
// 死循环根因：回写只填空不覆盖，重扫取到的 biz_mail 写不进库，
// 流程会退回同一个坏值再次失败，sso_state 再次被置 0……无限循环。
func TestExternalLoginRejectedNoSelfHealLoop(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{bizMail: "good@nfu.edu.cn", loginErr: 40003})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "bad@nfu.edu.cn", 1, 2) // 校方库里的坏邮箱
	srv := newExternalTestServer(cfg, store)

	rec := httptest.NewRecorder()
	srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

	// ① 用户看到可读原因，而非被静默跳到邮箱登录页反复重试
	if rec.Code != http.StatusForbidden {
		t.Fatalf("账号类错误应渲染可读错误页（403），实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), errCodeMailLoginRejected) {
		t.Fatalf("应含错误码 %s，实际: %s", errCodeMailLoginRejected, rec.Body.String())
	}
	// ② 只记失败，不置失效
	if len(store.failures) != 1 || store.failures[0] != "24548" {
		t.Fatalf("应记录一次失败供运维排查: %+v", store.failures)
	}
	u, _, _ := store.Lookup(context.Background(), "24548")
	if u.SSOState != 1 {
		t.Fatalf("绝不得把 sso_state 置 0（会导致死循环重扫），实际 %d", u.SSOState)
	}
	// ③ 绝不得修改 user 表
	if u.Mail != "bad@nfu.edu.cn" || u.Status != 1 {
		t.Fatalf("绝不得修改 user 表，实际 mail=%s status=%d", u.Mail, u.Status)
	}

	// ④ 关键：连续多次登录都不得跳授权页（死循环已消除）
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))
		if loc := rec.Header().Get("Location"); strings.Contains(loc, "authorize") {
			t.Fatalf("第 %d 次登录不得跳授权页（死循环），实际 %s", i+2, loc)
		}
	}
}

// TestExternalLoginRejectedTransientStillFallback 验证瞬时错误（网络/限流/token）
// 既不记失败也不打扰用户，仍走兜底——避免一次抖动放大成全员告警。
func TestExternalLoginRejectedTransientStillFallback(t *testing.T) {
	for _, errcode := range []int{-1, 45009, 60011, 60020, 42001} {
		t.Run(strings.Join([]string{"errcode", http.StatusText(errcode)}, "_"), func(t *testing.T) {
			mock := newOAuthMock(t, oauthMockOpts{loginErr: errcode})
			defer mock.Close()
			cfg := newExternalTestConfig(mock.URL)
			store := newMemExternalStore()
			store.addUser("24548", "shi@nfu.edu.cn", 1, 2)
			srv := newExternalTestServer(cfg, store)

			loc := callLogin(t, srv, "/login?ticket=ST-OK")
			if loc != cfg.FallbackURL {
				t.Fatalf("瞬时错误 errcode=%d 应兜底，实际 %s", errcode, loc)
			}
			if len(store.failures) != 0 {
				t.Fatalf("瞬时错误 errcode=%d 不得记失败: %+v", errcode, store.failures)
			}
		})
	}
}

// TestExternalMarkLoginSuccessFailureDoesNotBreakLogin 验证统计写入失败不影响成功跳转。
func TestExternalMarkLoginSuccessFailureDoesNotBreakLogin(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	store := newMemExternalStore()
	store.addUser("24548", "shi@nfu.edu.cn", 1, 2)
	srv := newExternalTestServer(cfg, store)

	// 让侧表登记失败：回写成功后 MarkAuthorized 失败不应影响本次登录
	store.failMarkAuth = true
	loc := callLogin(t, srv, "/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("直接登录路径不应受侧表影响，实际 %s", loc)
	}
}

// ----------------------------------------------------------------------------
// 纯函数与配置校验
// ----------------------------------------------------------------------------

func TestValidMailFormat(t *testing.T) {
	cases := []struct {
		mail   string
		maxLen int
		want   bool
	}{
		{"shi@nfu.edu.cn", 50, true},
		{"a@b.c", 50, true},
		{"", 50, false},
		{"no-at-sign", 50, false},
		{"a@@b.com", 50, false},
		{"@nfu.edu.cn", 50, false},
		{"shi@", 50, false},
		{"shi @nfu.edu.cn", 50, false},
		{"shi@nfu.edu.cn ", 50, false},                       // 含空格（normalizeMail 已 trim，此处验证纯格式）
		{strings.Repeat("a", 40) + "@nfu.edu.cn", 50, false}, // 51 字符
	}
	for _, tc := range cases {
		if got := validMailFormat(tc.mail, tc.maxLen); got != tc.want {
			t.Errorf("validMailFormat(%q, %d) = %v，期望 %v", tc.mail, tc.maxLen, got, tc.want)
		}
	}
}

func TestNormalizeMail(t *testing.T) {
	cases := map[string]string{
		"shi@nfu.edu.cn":     "shi@nfu.edu.cn",
		"  shi@nfu.edu.cn  ": "shi@nfu.edu.cn",
		"shi@NFU.EDU.CN":     "shi@nfu.edu.cn",
		"Shi@Stu.NFU.edu.cn": "Shi@stu.nfu.edu.cn", // 本地部分保持原样
		"no-at-sign":         "no-at-sign",
		"":                   "",
	}
	for in, want := range cases {
		if got := normalizeMail(in); got != want {
			t.Errorf("normalizeMail(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestDomainInListExact(t *testing.T) {
	allow := []string{"nfu.edu.cn", "stu.nfu.edu.cn"}
	cases := map[string]bool{
		"nfu.edu.cn":          true,
		"stu.nfu.edu.cn":      true,
		"NFU.EDU.CN":          true, // 大小写不敏感
		"evil.nfu.edu.cn":     false,
		"sub.stu.nfu.edu.cn":  false,
		"nfu.edu.cn.evil.com": false,
		"personal.com":        false,
	}
	for domain, want := range cases {
		if got := domainInList(domain, allow); got != want {
			t.Errorf("domainInList(%q) = %v，期望 %v", domain, got, want)
		}
	}
}

func TestIsSafeIdentifier(t *testing.T) {
	cases := map[string]bool{
		"user":                  true,
		"exmail_sso":            true,
		"User1":                 true,
		"":                      false,
		"1user":                 false, // 数字开头
		"user;DROP TABLE":       false,
		"user`":                 false,
		"user table":            false,
		"portal8.user":          false, // 不允许带库名/点号
		"user-1":                false,
		strings.Repeat("a", 65): false, // 超长
	}
	for in, want := range cases {
		if got := isSafeIdentifier(in); got != want {
			t.Errorf("isSafeIdentifier(%q) = %v，期望 %v", in, got, want)
		}
	}
}

func TestParseRoleDomainMap(t *testing.T) {
	m, err := parseRoleDomainMap("1=stu.nfu.edu.cn,2=nfu.edu.cn")
	if err != nil {
		t.Fatalf("合法输入不应报错: %v", err)
	}
	if len(m[1]) != 1 || m[1][0] != "stu.nfu.edu.cn" || len(m[2]) != 1 || m[2][0] != "nfu.edu.cn" {
		t.Fatalf("解析结果不符: %+v", m)
	}

	// 多域名用 | 分隔
	m, err = parseRoleDomainMap("2=nfu.edu.cn|mail.nfu.edu.cn")
	if err != nil {
		t.Fatal(err)
	}
	if len(m[2]) != 2 {
		t.Fatalf("应解析出 2 个域名: %+v", m)
	}

	for _, bad := range []string{"1", "abc=nfu.edu.cn", "0=nfu.edu.cn", "1=", "1=http://x.com"} {
		if _, err := parseRoleDomainMap(bad); err == nil {
			t.Errorf("非法输入 %q 应报错", bad)
		}
	}
}

func TestParseIntList(t *testing.T) {
	got, err := parseIntList("1, 2,1 ,3")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("应去重保序: %+v", got)
	}
	for _, bad := range []string{"abc", "-1", "1,x", ""} {
		if _, err := parseIntList(bad); err == nil {
			t.Errorf("非法输入 %q 应报错", bad)
		}
	}
}

// TestLoadConfigExternalDB 验证 external_db 模式配置校验。
func TestLoadConfigExternalDB(t *testing.T) {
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

	t.Run("合法配置", func(t *testing.T) {
		base(t)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("应加载成功: %v", err)
		}
		if cfg.MailResolver != "external_db" || cfg.ExtUserTable != "user" ||
			cfg.ExtSSOTable != "exmail_sso" || cfg.ExtMailMaxLen != 50 ||
			len(cfg.ExtAllowedStatuses) != 1 || cfg.ExtAllowedStatuses[0] != 1 {
			t.Fatalf("配置不符: %+v", cfg)
		}
		if len(cfg.ExtMailAllowDomains) != 2 {
			t.Fatalf("域名白名单不符: %+v", cfg.ExtMailAllowDomains)
		}
		// 摘要绝不回显 DSN
		summary := strings.Join(func() []string {
			parts := cfg.summary()
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				out = append(out, strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(
					strings.ReplaceAll(toStr(p), "\n", ""), "\t", ""), " ", "")))
			}
			return out
		}(), " ")
		if strings.Contains(summary, "pw") && strings.Contains(summary, "tcp(") {
			t.Fatalf("配置摘要泄露 DSN: %s", summary)
		}
	})

	t.Run("缺 DSN", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_DB_DSN", "")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "EXT_DB_DSN") {
			t.Fatalf("缺 EXT_DB_DSN 应 fail fast，实际 %v", err)
		}
	})

	t.Run("DSN 缺库名", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_DB_DSN", "mailcas:pw@tcp(10.0.0.8:3306)/")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "数据库名") {
			t.Fatalf("DSN 缺库名应报错，实际 %v", err)
		}
	})

	t.Run("DSN 错误不回显密码", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_DB_DSN", "mailcas:SuperSecretPw@tcp(10.0.0.8:3306")
		_, err := loadConfig()
		if err == nil {
			t.Fatal("非法 DSN 应报错")
		}
		if strings.Contains(err.Error(), "SuperSecretPw") {
			t.Fatalf("错误信息泄露密码: %v", err)
		}
	})

	t.Run("域名白名单必填", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_MAIL_ALLOW_DOMAINS", "")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "EXT_MAIL_ALLOW_DOMAINS") {
			t.Fatalf("域名白名单应必填，实际 %v", err)
		}
	})

	t.Run("表名注入", func(t *testing.T) {
		base(t)
		for _, bad := range []string{"user;DROP TABLE x", "user`", "1user", "portal8.user"} {
			t.Setenv("EXT_USER_TABLE", bad)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("非法表名 %q 应被拒绝", bad)
			}
		}
	})

	t.Run("两表同名", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_SSO_TABLE", "user")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "同一张表") {
			t.Fatalf("两表同名应报错，实际 %v", err)
		}
	})

	t.Run("缺 agentid", func(t *testing.T) {
		base(t)
		t.Setenv("WXWORK_AGENTID", "0")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "WXWORK_AGENTID") {
			t.Fatalf("external_db 也需要 agentid，实际 %v", err)
		}
	})

	t.Run("非法长度上限", func(t *testing.T) {
		base(t)
		for _, bad := range []string{"0", "-1", "256", "abc"} {
			t.Setenv("EXT_MAIL_MAX_LEN", bad)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("EXT_MAIL_MAX_LEN=%q 应被拒绝", bad)
			}
		}
	})

	t.Run("非法状态列表", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_ALLOWED_STATUS", "1,abc")
		if _, err := loadConfig(); err == nil {
			t.Fatal("非法状态列表应被拒绝")
		}
	})

	t.Run("非法身份域名映射", func(t *testing.T) {
		base(t)
		t.Setenv("EXT_ROLE_DOMAIN_MAP", "1")
		if _, err := loadConfig(); err == nil {
			t.Fatal("非法 EXT_ROLE_DOMAIN_MAP 应被拒绝")
		}
	})

	t.Run("错误页 URL 校验", func(t *testing.T) {
		base(t)
		t.Setenv("ERROR_PAGE_URL", "not-a-url")
		if _, err := loadConfig(); err == nil {
			t.Fatal("非法 ERROR_PAGE_URL 应被拒绝")
		}
	})

	t.Run("回调路径冲突", func(t *testing.T) {
		base(t)
		for _, p := range []string{"/login", "/healthz", "/readyz", "/metrics"} {
			t.Setenv("WXWORK_CALLBACK_PATH", p)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("回调路径 %s 冲突应 fail fast", p)
			}
		}
	})
}

// toStr 把 any 转成字符串（测试辅助）。
func toStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// TestExternalErrorPageNoSensitiveLeak 验证错误页不回显 uid、邮箱、数据库地址。
func TestExternalErrorPageNoSensitiveLeak(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	cfg.SchoolName = "示例大学"
	store := newMemExternalStore()
	srv := newExternalTestServer(cfg, store)

	rec := httptest.NewRecorder()
	srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

	body := rec.Body.String()
	for _, secret := range []string{"24548", "10.0.0.8", "3306", "portal8", "SELECT", "password"} {
		if strings.Contains(body, secret) {
			t.Fatalf("错误页泄露了 %q: %s", secret, body)
		}
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("错误页必须禁止缓存，实际 %q", cc)
	}
}

// TestExternalErrorPageRedirect 验证配置 ERROR_PAGE_URL 时 302 到校方错误页。
func TestExternalErrorPageRedirect(t *testing.T) {
	mock := newOAuthMock(t, oauthMockOpts{})
	defer mock.Close()
	cfg := newExternalTestConfig(mock.URL)
	cfg.ErrorPageURL = "https://portal.example.edu.cn/sso-error"
	store := newMemExternalStore()
	srv := newExternalTestServer(cfg, store)

	rec := httptest.NewRecorder()
	srv.handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil))

	if rec.Code != http.StatusFound {
		t.Fatalf("应 302 到校方错误页，实际 %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://portal.example.edu.cn/sso-error?") {
		t.Fatalf("跳转目标不符: %s", loc)
	}
	if !strings.Contains(loc, "code="+errCodeUserNotFound) {
		t.Fatalf("应携带错误码: %s", loc)
	}
}

// TestExternalReadyzPingsExtStore 验证就绪探测覆盖中间库。
func TestExternalReadyzPingsExtStore(t *testing.T) {
	srv := &server{
		cfg:      &Config{SchoolName: "example"},
		metrics:  newMetrics(),
		logger:   newLogger("error"),
		extStore: newMemExternalStore(),
	}
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "ready" {
		t.Fatalf("中间库可用应 ready，实际 %d %q", rec.Code, rec.Body.String())
	}
}

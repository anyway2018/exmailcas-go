package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoginFlowEndToEnd(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/serviceValidate":
			if r.URL.Query().Get("ticket") == "ST-BAD" {
				_, _ = w.Write([]byte(`<serviceResponse><authenticationFailure code="INVALID_TICKET"/>` +
					`</serviceResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<serviceResponse><authenticationSuccess><user>24548</user>` +
				`</authenticationSuccess></serviceResponse>`))
		case "/cgi-bin/gettoken":
			switch r.URL.Query().Get("corpid") {
			case "ww_wecom":
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_WECOM","expires_in":7200}`))
			case "ww_exmail":
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
			default:
				_, _ = w.Write([]byte(`{"errcode":40013,"errmsg":"invalid corpid"}`))
			}
		case "/cgi-bin/user/get":
			if r.URL.Query().Get("access_token") != "TOK_WECOM" {
				t.Errorf("user/get 使用了错误的 token")
			}
			if r.URL.Query().Get("userid") == "24548" {
				_, _ = w.Write([]byte(`{"errcode":0,"userid":"24548","biz_mail":"shi@example.edu.cn","status":1}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":60111,"errmsg":"userid not found"}`))
		case "/cgi-bin/service/get_login_url":
			if r.URL.Query().Get("access_token") != "TOK_EXMAIL" {
				t.Errorf("get_login_url 使用了错误的 token")
			}
			if r.URL.Query().Get("userid") == "shi@example.edu.cn" {
				_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":60011,"errmsg":"no privilege"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()

	apiBase := mock.URL + "/cgi-bin"

	cfg := &Config{
		SchoolName:          "example",
		PublicBaseURL:       "https://mailcas.example.edu.cn",
		LoginPath:           "/login",
		CASBaseURL:          mock.URL,
		CASLoginPath:        "/login",
		CASValidatePath:     "/serviceValidate",
		MailResolver:        "wecom",
		WecomCorpID:         "ww_wecom",
		WecomSecret:         "s1",
		WecomUserIDTemplate: "{uid}",
		WecomMailField:      "biz_mail",
		ExmailCorpID:        "ww_exmail",
		ExmailSecret:        "s2",
		FallbackURL:         "https://mail.example.edu.cn/",
		HTTPTimeout:         5 * time.Second,
		TokenCacheSkew:      200 * time.Second,
	}
	client := newHTTPClient(cfg.HTTPTimeout)
	srv := &server{
		cfg:    cfg,
		client: client,
		resolver: &wecomResolver{
			client:    client,
			cfg:       cfg,
			cache:     &tokenCache{},
			apiBase:   apiBase,
			userIDTpl: cfg.WecomUserIDTemplate,
			mailField: cfg.WecomMailField,
		},
		exmail: &exmailClient{
			client:  client,
			cfg:     cfg,
			cache:   &tokenCache{},
			apiBase: apiBase,
		},
		metrics: newMetrics(),
		logger:  newLogger("error"),
	}

	call := func(target string) string {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		srv.handleLogin(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("期望 302，实际 %d", rec.Code)
		}
		return rec.Header().Get("Location")
	}

	// 场景 1：无 ticket → 重定向到 CAS 登录页
	loc := call("/login")
	want := mock.URL + "/login?service=https%3A%2F%2Fmailcas.example.edu.cn%2Flogin"
	if loc != want {
		t.Fatalf("CAS 跳转不符: got=%s want=%s", loc, want)
	}

	// 场景 2：有效 ticket → 完整链路跳转到一次性登录链接
	loc = call("/login?ticket=ST-OK")
	if loc != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("成功跳转不符: %s", loc)
	}

	// 场景 3：CAS 校验失败 → 兜底
	if loc = call("/login?ticket=ST-BAD"); loc != cfg.FallbackURL {
		t.Fatalf("CAS 失败应兜底，实际: %s", loc)
	}
}

func TestHealthz(t *testing.T) {
	cfg := &Config{LoginPath: "/login"}
	srv := &server{cfg: cfg}
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.handleHealthz(rec, req)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("healthz 异常: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") == "" {
		t.Fatal("healthz 缺少 Cache-Control 头")
	}
}

func TestHealthzMethodNotAllowed(t *testing.T) {
	srv := &server{cfg: &Config{LoginPath: "/login"}}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/healthz", nil)
		rec := httptest.NewRecorder()
		srv.handleHealthz(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 应返回 405，实际 %d", method, rec.Code)
		}
	}
	// HEAD 应与 GET 一样被允许
	req := httptest.NewRequest(http.MethodHead, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.handleHealthz(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD 应返回 200，实际 %d", rec.Code)
	}
}

// TestLoginFlowAccountDisabled 验证 status=2(禁用)/5(退出) 的成员被拦截，
// 不换取一次性登录链接，直接兜底跳转。
func TestLoginFlowAccountDisabled(t *testing.T) {
	var loginURLCalled bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/serviceValidate":
			_, _ = w.Write([]byte(`<serviceResponse><authenticationSuccess><user>24548</user></authenticationSuccess></serviceResponse>`))
		case "/cgi-bin/gettoken":
			if r.URL.Query().Get("corpid") == "ww_wecom" {
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_WECOM","expires_in":7200}`))
			} else {
				_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
			}
		case "/cgi-bin/user/get":
			_, _ = w.Write([]byte(`{"errcode":0,"userid":"24548","biz_mail":"shi@example.edu.cn","status":2}`))
		case "/cgi-bin/service/get_login_url":
			loginURLCalled = true
			_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()

	apiBase := mock.URL + "/cgi-bin"

	cfg := &Config{
		SchoolName:          "example",
		PublicBaseURL:       "https://mailcas.example.edu.cn",
		LoginPath:           "/login",
		CASBaseURL:          mock.URL,
		CASLoginPath:        "/login",
		CASValidatePath:     "/serviceValidate",
		MailResolver:        "wecom",
		WecomCorpID:         "ww_wecom",
		WecomSecret:         "s1",
		WecomUserIDTemplate: "{uid}",
		WecomMailField:      "biz_mail",
		ExmailCorpID:        "ww_exmail",
		ExmailSecret:        "s2",
		FallbackURL:         "https://mail.example.edu.cn/",
		HTTPTimeout:         5 * time.Second,
		TokenCacheSkew:      200 * time.Second,
	}
	client := newHTTPClient(cfg.HTTPTimeout)
	srv := &server{
		cfg:    cfg,
		client: client,
		resolver: &wecomResolver{
			client:    client,
			cfg:       cfg,
			cache:     &tokenCache{},
			apiBase:   apiBase,
			userIDTpl: cfg.WecomUserIDTemplate,
			mailField: cfg.WecomMailField,
		},
		exmail: &exmailClient{
			client:  client,
			cfg:     cfg,
			cache:   &tokenCache{},
			apiBase: apiBase,
		},
		metrics: newMetrics(),
		logger:  newLogger("error"),
	}

	req := httptest.NewRequest(http.MethodGet, "/login?ticket=ST-OK", nil)
	rec := httptest.NewRecorder()
	srv.handleLogin(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("禁用账号应 302，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != cfg.FallbackURL {
		t.Fatalf("禁用账号应跳兜底，实际: %s", loc)
	}
	if loginURLCalled {
		t.Fatal("禁用账号不应换取一次性登录链接")
	}
}

func TestRecoverMiddleware(t *testing.T) {
	srv := &server{cfg: &Config{}, logger: newLogger("error")}
	panicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	wrapped := recoverMiddleware(srv, panicHandler)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	// 不应向上传播 panic
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic 未被 recoverMiddleware 捕获: %v", r)
			}
		}()
		wrapped.ServeHTTP(rec, req)
	}()
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d", rec.Code)
	}
}

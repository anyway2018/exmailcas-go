package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func withExmailServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	orig := exmailAPIBase
	exmailAPIBase = srv.URL + "/cgi-bin"
	t.Cleanup(func() { exmailAPIBase = orig })
}

func testExmailConfig() *Config {
	return &Config{
		ExmailCorpID:   "ww_example",
		ExmailSecret:   "login_secret_example",
		TokenCacheSkew: 200 * time.Second,
	}
}

func TestGetLoginURLSuccessAndCache(t *testing.T) {
	var tokenCalls, urlCalls int
	withExmailServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenCalls++
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
		case "/cgi-bin/service/get_login_url":
			urlCalls++
			if r.URL.Query().Get("access_token") != "TOK_EXMAIL" ||
				r.URL.Query().Get("userid") != "shi@example.edu.cn" {
				t.Errorf("get_login_url 参数不符: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
		}
	})

	cfg := testExmailConfig()
	cache := &tokenCache{}
	for i := 0; i < 3; i++ {
		got, err := getLoginURL(context.Background(), http.DefaultClient, cfg, cache, "shi@example.edu.cn")
		if err != nil || got != "https://exmail.example.edu.cn/sso?code=ONCE" {
			t.Fatalf("第 %d 次 getLoginURL 失败: got=%q err=%v", i, got, err)
		}
	}
	// token 应只获取一次（缓存命中），login_url 每次实时换取（不可缓存）
	if tokenCalls != 1 || urlCalls != 3 {
		t.Fatalf("预期 gettoken=1, get_login_url=3，实际 %d/%d", tokenCalls, urlCalls)
	}
}

func TestGetLoginURLTokenRefresh(t *testing.T) {
	var tokenCalls, urlCalls int
	withExmailServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenCalls++
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
		case "/cgi-bin/service/get_login_url":
			urlCalls++
			if urlCalls == 1 {
				_, _ = w.Write([]byte(`{"errcode":42001,"errmsg":"access_token expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"login_url":"https://exmail.example.edu.cn/sso?code=ONCE"}`))
		}
	})

	got, err := getLoginURL(context.Background(), http.DefaultClient, testExmailConfig(), &tokenCache{}, "shi@example.edu.cn")
	if err != nil || got != "https://exmail.example.edu.cn/sso?code=ONCE" {
		t.Fatalf("token 刷新重试失败: got=%q err=%v", got, err)
	}
	if tokenCalls != 2 || urlCalls != 2 {
		t.Fatalf("预期 gettoken/user 各 2 次，实际 %d/%d", tokenCalls, urlCalls)
	}
}

func TestGetLoginURLError(t *testing.T) {
	withExmailServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK_EXMAIL","expires_in":7200}`))
		case "/cgi-bin/service/get_login_url":
			_, _ = w.Write([]byte(`{"errcode":60011,"errmsg":"no privilege"}`))
		}
	})
	if _, err := getLoginURL(context.Background(), http.DefaultClient, testExmailConfig(), &tokenCache{}, "shi@example.edu.cn"); err == nil {
		t.Fatalf("企业邮返回 60011 应报错")
	}
}

func TestExmailTokenErrorNotLeakSecret(t *testing.T) {
	withExmailServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":40001,"errmsg":"invalid credential"}`))
	})
	_, err := exmailAccessToken(context.Background(), http.DefaultClient, testExmailConfig(), &tokenCache{}, false)
	if err == nil || !strings.Contains(err.Error(), "40001") {
		t.Fatalf("应返回含 errcode 的错误: %v", err)
	}
	if strings.Contains(err.Error(), "login_secret_example") {
		t.Fatalf("错误信息不得泄露 secret: %v", err)
	}
}

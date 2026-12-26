package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newWecomTestServer 启动一个 httptest 服务并返回其 API 基址（含 /cgi-bin 路径）。
// 测试通过 wecomResolver.apiBase 字段注入该地址，不再修改包级全局变量。
func newWecomTestServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL + "/cgi-bin"
}

func testWecomConfig() *Config {
	return &Config{
		WecomCorpID:    "ww_example",
		WecomSecret:    "secret_example",
		TokenCacheSkew: 200 * time.Second,
	}
}

func TestWecomResolverTemplateAndField(t *testing.T) {
	apiBase := newWecomTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK","expires_in":7200}`))
		case "/cgi-bin/user/get":
			uid := r.URL.Query().Get("userid")
			if r.URL.Query().Get("access_token") != "TOK" {
				t.Errorf("access_token 不符")
			}
			if uid == "24548" {
				_, _ = w.Write([]byte(`{"errcode":0,"userid":"24548","biz_mail":"shi@example.edu.cn","email":"shi@personal.com","status":1}`))
				return
			}
			if uid == "stu90012" {
				_, _ = w.Write([]byte(`{"errcode":0,"userid":"stu90012","biz_mail":"stu90012@stu.example.edu.cn","status":1}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":60111,"errmsg":"userid not found"}`))
		}
	})

	newResolver := func(tpl, field string) *wecomResolver {
		return &wecomResolver{client: http.DefaultClient, cfg: testWecomConfig(), cache: &tokenCache{}, apiBase: apiBase, userIDTpl: tpl, mailField: field}
	}

	// 情形 A：工号直接等于 userid，取 biz_mail
	r1 := newResolver("{uid}", "biz_mail")
	info, err := r1.Resolve(context.Background(), "24548")
	if err != nil || info.Mail != "shi@example.edu.cn" || info.Status != 1 {
		t.Fatalf("情形 A 失败: info=%+v err=%v", info, err)
	}

	// 模板带前缀：stu{uid}
	r2 := newResolver("stu{uid}", "biz_mail")
	info, err = r2.Resolve(context.Background(), "90012")
	if err != nil || info.Mail != "stu90012@stu.example.edu.cn" {
		t.Fatalf("模板带前缀失败: info=%+v err=%v", info, err)
	}

	// 取 email 字段
	r3 := newResolver("{uid}", "email")
	info, err = r3.Resolve(context.Background(), "24548")
	if err != nil || info.Mail != "shi@personal.com" {
		t.Fatalf("email 字段失败: info=%+v err=%v", info, err)
	}

	// 不存在的 userid
	if _, err := r1.Resolve(context.Background(), "99999"); err == nil {
		t.Fatalf("不存在的 userid 应报错")
	}
}

func TestWecomResolverTokenRefresh(t *testing.T) {
	var tokenCalls, userCalls int
	apiBase := newWecomTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenCalls++
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"TOK","expires_in":7200}`))
		case "/cgi-bin/user/get":
			userCalls++
			if userCalls == 1 {
				_, _ = w.Write([]byte(`{"errcode":42001,"errmsg":"access_token expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"userid":"24548","biz_mail":"shi@example.edu.cn","status":1}`))
		}
	})

	r := &wecomResolver{client: http.DefaultClient, cfg: testWecomConfig(), cache: &tokenCache{}, apiBase: apiBase, userIDTpl: "{uid}", mailField: "biz_mail"}
	info, err := r.Resolve(context.Background(), "24548")
	if err != nil || info.Mail != "shi@example.edu.cn" {
		t.Fatalf("token 刷新重试失败: info=%+v err=%v", info, err)
	}
	if tokenCalls != 2 || userCalls != 2 {
		t.Fatalf("预期 gettoken/user/get 各调用 2 次，实际 %d/%d", tokenCalls, userCalls)
	}
}

func TestIsTokenExpired(t *testing.T) {
	for _, code := range []int{40001, 40014, 42001} {
		if !isTokenExpired(code) {
			t.Errorf("%d 应判定为 token 过期", code)
		}
	}
	for _, code := range []int{0, 60011, 60111, 40003} {
		if isTokenExpired(code) {
			t.Errorf("%d 不应判定为 token 过期", code)
		}
	}
}

func TestWecomErrHint(t *testing.T) {
	// 关键错误码必须有可操作的提示，避免空提示误导运维
	for _, code := range []int{60020, 48009, 60111, 40003} {
		if wecomErrHint(code) == "" {
			t.Errorf("错误码 %d 缺少排查提示", code)
		}
	}
	// 未知错误码应给出文档链接兜底
	if wecomErrHint(99999) == "" {
		t.Errorf("未知错误码应有兜底提示")
	}
}

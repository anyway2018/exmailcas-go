package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPromLabel(t *testing.T) {
	cases := map[string]string{
		"dev":         `"dev"`,
		"v1.2.3":      `"v1.2.3"`,
		`a"b\c`:       `"a\"b\\c"`,
		"line\nbreak": `"line\nbreak"`,
	}
	for in, want := range cases {
		if got := promLabel(in); got != want {
			t.Errorf("promLabel(%q)=%s, want %s", in, got, want)
		}
	}
}

func TestBuildURL(t *testing.T) {
	got := buildURL("https://api.example.com/cgi-bin", "/user/get", map[string]string{
		"userid": "a b&c",
		"token":  "x/y+z",
	})
	want := "https://api.example.com/cgi-bin/user/get?token=x%2Fy%2Bz&userid=a+b%26c"
	if got != want {
		t.Fatalf("buildURL 不符: got=%s want=%s", got, want)
	}
	if got := buildURL("https://api.example.com", "/ping", nil); got != "https://api.example.com/ping" {
		t.Fatalf("无参数拼接不符: %s", got)
	}
}

func TestGetJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"errcode":0,"msg":"hello"}`))
		case "/badjson":
			_, _ = w.Write([]byte(`not json`))
		case "/status":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	var dst struct {
		ErrCode int    `json:"errcode"`
		Msg     string `json:"msg"`
	}
	if err := getJSON(context.Background(), srv.Client(), srv.URL+"/ok", &dst); err != nil {
		t.Fatalf("getJSON 失败: %v", err)
	}
	if dst.ErrCode != 0 || dst.Msg != "hello" {
		t.Fatalf("解析结果不符: %+v", dst)
	}
	if err := getJSON(context.Background(), srv.Client(), srv.URL+"/badjson", &dst); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	if err := getJSON(context.Background(), srv.Client(), srv.URL+"/status", &dst); err == nil {
		t.Fatal("HTTP 500 应报错")
	}
}

func TestMetricsAndNoStoreHeaders(t *testing.T) {
	m := newMetrics()
	m.incSuccess(120)
	m.incSuccess(180)
	m.incFailure("cas")
	m.incFailure("resolve")
	m.incFailure("get_login_url")

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.handleMetrics(rec, req)
	body := rec.Body.String()
	for _, want := range []string{
		"mailcas_sso_success_total 2",
		`mailcas_sso_failure_total{stage="cas"} 1`,
		`mailcas_sso_failure_total{stage="resolve"} 1`,
		`mailcas_sso_failure_total{stage="get_login_url"} 1`,
		"mailcas_sso_duration_ms_avg 150.00",
		"mailcas_build_info{version=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics 缺少 %q，实际:\n%s", want, body)
		}
	}

	// 校验 302 缓存控制头
	rec2 := httptest.NewRecorder()
	noStoreRedirect(rec2, httptest.NewRequest(http.MethodGet, "/login", nil), "https://auth.example.edu.cn/login")
	if rec2.Code != http.StatusFound {
		t.Fatalf("期望 302，实际 %d", rec2.Code)
	}
	if rec2.Header().Get("Cache-Control") == "" {
		t.Fatal("302 响应缺少 Cache-Control")
	}
}

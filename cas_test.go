package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateCASTicketCases(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantUID string
		wantErr bool
	}{
		{
			name:    "带命名空间前缀成功",
			body:    `<cas:serviceResponse xmlns:cas="http://www.yale.edu/tp/cas"><cas:authenticationSuccess><cas:user>24548</cas:user></cas:authenticationSuccess></cas:serviceResponse>`,
			wantUID: "24548",
		},
		{
			name:    "无命名空间成功",
			body:    `<serviceResponse><authenticationSuccess><user>t001</user></authenticationSuccess></serviceResponse>`,
			wantUID: "t001",
		},
		{
			name:    "user 带空白",
			body:    `<serviceResponse><authenticationSuccess><user>  90012  </user></authenticationSuccess></serviceResponse>`,
			wantUID: "90012",
		},
		{
			name:    "校验失败",
			body:    `<serviceResponse><authenticationFailure code="INVALID_TICKET">ticket not recognized</authenticationFailure></serviceResponse>`,
			wantErr: true,
		},
		{
			name:    "缺少成功节点",
			body:    `<serviceResponse></serviceResponse>`,
			wantErr: true,
		},
		{
			name:    "user 为空",
			body:    `<serviceResponse><authenticationSuccess><user></user></authenticationSuccess></serviceResponse>`,
			wantErr: true,
		},
		{
			name:    "非法 XML",
			body:    `not xml`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/serviceValidate" {
					t.Errorf("校验路径不符: %s", r.URL.Path)
				}
				if r.URL.Query().Get("service") != "https://mailcas.example.edu.cn/login" {
					t.Errorf("service 参数不符: %s", r.URL.Query().Get("service"))
				}
				if r.URL.Query().Get("ticket") != "ST-123" {
					t.Errorf("ticket 参数不符: %s", r.URL.Query().Get("ticket"))
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cfg := &Config{
				PublicBaseURL:   "https://mailcas.example.edu.cn",
				LoginPath:       "/login",
				CASBaseURL:      srv.URL,
				CASLoginPath:    "/login",
				CASValidatePath: "/serviceValidate",
			}
			uid, err := validateCASTicket(context.Background(), srv.Client(), cfg, "ST-123")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && uid != tc.wantUID {
				t.Fatalf("uid=%q, want %q", uid, tc.wantUID)
			}
		})
	}
}

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stubMappingStore 是 mappingStore 的最小测试替身：只关心 Ping，
// 并记录探测时收到的 ctx 状态，用于验证「客户端断开不影响就绪探测」。
type stubMappingStore struct {
	pingErr error
	pings   int
	ctxErr  error
}

func (s *stubMappingStore) Lookup(context.Context, string) (mailMapping, bool, error) {
	return mailMapping{}, false, nil
}
func (s *stubMappingStore) Upsert(context.Context, string, string) error { return nil }
func (s *stubMappingStore) Invalidate(context.Context, string) error     { return nil }
func (s *stubMappingStore) Close() error                                 { return nil }

func (s *stubMappingStore) Ping(ctx context.Context) error {
	s.pings++
	s.ctxErr = ctx.Err()
	return s.pingErr
}

func newReadyzServer(store mappingStore) *server {
	return &server{
		cfg:     &Config{SchoolName: "example"},
		metrics: newMetrics(),
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		mapping: store,
	}
}

// TestReadyzNoStore 验证非 wecom_oauth 模式（无映射库）直接就绪。
func TestReadyzNoStore(t *testing.T) {
	srv := newReadyzServer(nil)
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("无映射库应返回 200，实际 %d", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != "ready" {
		t.Fatalf("响应体应为 ready，实际 %q", rec.Body.String())
	}
}

// TestReadyzPingOK 验证映射库可用时返回 200，且确实探测了一次。
func TestReadyzPingOK(t *testing.T) {
	store := &stubMappingStore{}
	srv := newReadyzServer(store)
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("映射库可用应返回 200，实际 %d", rec.Code)
	}
	if store.pings != 1 {
		t.Fatalf("应探测 1 次，实际 %d", store.pings)
	}
}

// TestReadyzPingFail 验证映射库不可用时返回 503，且响应体不回显任何连接信息。
func TestReadyzPingFail(t *testing.T) {
	store := &stubMappingStore{pingErr: errors.New("dial tcp 10.0.0.9:3306: connect: connection refused")}
	srv := newReadyzServer(store)
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("映射库不可用应返回 503，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.TrimSpace(body) != "not ready" {
		t.Fatalf("响应体应为 not ready，实际 %q", body)
	}
	if strings.Contains(body, "10.0.0.9") || strings.Contains(body, "3306") {
		t.Fatalf("响应体泄露了数据库连接信息: %q", body)
	}
}

// TestReadyzClientCancelStillProbes 验证客户端提前断开不会取消就绪探测
// （探测使用独立 ctx，否则 LB 侧超时断开会把「不就绪」误判进监控）。
func TestReadyzClientCancelStillProbes(t *testing.T) {
	store := &stubMappingStore{}
	srv := newReadyzServer(store)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, req)

	if store.pings != 1 {
		t.Fatalf("应仍然探测 1 次，实际 %d", store.pings)
	}
	if store.ctxErr != nil {
		t.Fatalf("探测 ctx 不应被客户端取消，实际 ctx.Err()=%v", store.ctxErr)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("应返回 200，实际 %d", rec.Code)
	}
}

// TestReadyzMethodNotAllowed 验证仅接受 GET / HEAD。
func TestReadyzMethodNotAllowed(t *testing.T) {
	srv := newReadyzServer(&stubMappingStore{})
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodPost, "/readyz", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 应返回 405，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("应带 Allow: GET, HEAD，实际 %q", got)
	}
}

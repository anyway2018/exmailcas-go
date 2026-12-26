package main

import (
	"sync"
	"testing"
	"time"
)

func TestTokenCacheGetSetInvalidate(t *testing.T) {
	c := &tokenCache{}
	if c.get() != "" {
		t.Fatal("新缓存应为空")
	}
	c.set("TOK1", time.Hour)
	if c.get() != "TOK1" {
		t.Fatal("应命中 TOK1")
	}
	c.invalidate()
	if c.get() != "" {
		t.Fatal("失效后应为空")
	}
}

func TestTokenCacheExpiry(t *testing.T) {
	c := &tokenCache{}
	c.set("TOK1", 20*time.Millisecond)
	if c.get() != "TOK1" {
		t.Fatal("未过期应命中")
	}
	time.Sleep(30 * time.Millisecond)
	if c.get() != "" {
		t.Fatal("过期后应为空")
	}
}

func TestIsTokenExpiredCodes(t *testing.T) {
	// 已在 wecom_test.go 覆盖 isTokenExpired，此处确认企业邮场景共用同一判定
	if !isTokenExpired(42001) || isTokenExpired(60011) {
		t.Fatal("token 过期判定异常")
	}
}

// TestTokenCacheConcurrentRefresh 验证并发刷新时只有一次上游 gettoken 真正执行，
// 其余 goroutine 通过二次 get 检查复用缓存，不重复请求上游。
func TestTokenCacheConcurrentRefresh(t *testing.T) {
	c := &tokenCache{}
	var upstreamCalls int
	var mu sync.Mutex

	const workers = 50
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			// 模拟 accessToken 的刷新路径：get -> lockRefresh -> 二次 get -> 上游 -> set
			if c.get() != "" {
				return
			}
			unlock := c.lockRefresh()
			defer unlock()
			if c.get() != "" {
				return
			}
			mu.Lock()
			upstreamCalls++
			mu.Unlock()
			time.Sleep(10 * time.Millisecond) // 模拟上游耗时
			c.set("TOK-CONCURRENT", time.Hour)
		}()
	}
	wg.Wait()

	if upstreamCalls != 1 {
		t.Fatalf("并发刷新应只请求上游 1 次，实际 %d 次", upstreamCalls)
	}
	if c.get() != "TOK-CONCURRENT" {
		t.Fatalf("并发刷新后应命中缓存，实际 %q", c.get())
	}
}

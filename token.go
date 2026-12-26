package main

import (
	"sync"
	"time"
)

// tokenCache 并发安全地缓存一个 access_token，并在过期前提前让缓存失效。
// 企业微信通讯录 token 与腾讯企业邮 token 分别使用独立实例，不能混用。
//
// 并发刷新（singleflight）：invalidate 之后，高并发请求会同时发现缓存为空，
// 若不加以协调会各自向 gettoken 发起刷新，造成 token 抖动与上游限流。
// 这里用一把独立的刷新锁串行化上游 gettoken 调用，并配合二次 get 检查，
// 保证同一时刻最多只有一个 goroutine 真正请求上游，其余等待后直接复用缓存。
type tokenCache struct {
	mu        sync.Mutex
	refreshMu sync.Mutex // 串行化刷新，避免惊群
	token     string
	expiresAt time.Time
}

func (c *tokenCache) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expiresAt) {
		return c.token
	}
	return ""
}

func (c *tokenCache) set(token string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = token
	c.expiresAt = time.Now().Add(ttl)
}

func (c *tokenCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = ""
	c.expiresAt = time.Time{}
}

// lockRefresh 获取刷新锁。调用方在持锁期间完成「二次 get 检查 + 上游刷新 + set」。
// 等待锁的 goroutine 拿到锁后会重新 get，命中刚写入的缓存则无需再刷上游，
// 从而把并发刷新收敛为一次。
func (c *tokenCache) lockRefresh() func() {
	c.refreshMu.Lock()
	return c.refreshMu.Unlock
}

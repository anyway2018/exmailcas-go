package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// exmailAPIBase 为包变量而非常量，便于单元测试注入 httptest 服务地址。
var exmailAPIBase = "https://api.exmail.qq.com/cgi-bin"

type exmailTokenResp struct {
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

type exmailLoginURLResp struct {
	ErrCode  int    `json:"errcode"`
	ErrMsg   string `json:"errmsg"`
	LoginURL string `json:"login_url"`
}

// exmailAccessToken 获取并缓存腾讯企业邮 access_token。
// 注意：企业邮与企业微信通讯录是两个独立的 token 体系，必须使用各自的 secret 分别获取。
// force=true 表示跳过缓存强制刷新（用于 token 失效后的重试）。
// 通过 lockRefresh 串行化上游 gettoken，配合二次 get 检查收敛并发刷新。
func exmailAccessToken(ctx context.Context, client *http.Client, cfg *Config, cache *tokenCache, force bool) (string, error) {
	if !force {
		if t := cache.get(); t != "" {
			return t, nil
		}
	}

	unlock := cache.lockRefresh()
	defer unlock()

	// 等待刷新锁期间，其他 goroutine 可能已写入新 token，二次检查直接复用
	if !force {
		if t := cache.get(); t != "" {
			return t, nil
		}
	}

	u := buildURL(exmailAPIBase, "/gettoken", map[string]string{
		"corpid":     cfg.ExmailCorpID,
		"corpsecret": cfg.ExmailSecret,
	})
	var resp exmailTokenResp
	if err := getJSON(ctx, client, u, &resp); err != nil {
		return "", fmt.Errorf("企业邮 gettoken: %w", err)
	}
	if resp.ErrCode != 0 || resp.AccessToken == "" {
		return "", fmt.Errorf("企业邮 gettoken 失败 errcode=%d errmsg=%s", resp.ErrCode, resp.ErrMsg)
	}
	ttl := time.Duration(resp.ExpiresIn)*time.Second - cfg.TokenCacheSkew
	if ttl < 60*time.Second {
		ttl = 60 * time.Second
	}
	cache.set(resp.AccessToken, ttl)
	return resp.AccessToken, nil
}

// getLoginURL 用企业邮箱账号(biz_mail)换取一次性免密登录链接。
// login_url 一次性有效且有效期短（约 300 秒），不可缓存、不可复用。
func getLoginURL(ctx context.Context, client *http.Client, cfg *Config, cache *tokenCache, bizMail string) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := exmailAccessToken(ctx, client, cfg, cache, attempt > 0)
		if err != nil {
			return "", err
		}
		u := buildURL(exmailAPIBase, "/service/get_login_url", map[string]string{
			"access_token": token,
			"userid":       bizMail,
		})
		var resp exmailLoginURLResp
		if err := getJSON(ctx, client, u, &resp); err != nil {
			return "", fmt.Errorf("企业邮 get_login_url: %w", err)
		}
		if isTokenExpired(resp.ErrCode) && attempt == 0 {
			cache.invalidate()
			continue
		}
		if resp.ErrCode != 0 || strings.TrimSpace(resp.LoginURL) == "" {
			return "", fmt.Errorf("企业邮 get_login_url 失败 errcode=%d errmsg=%s", resp.ErrCode, resp.ErrMsg)
		}
		return resp.LoginURL, nil
	}
	return "", fmt.Errorf("企业邮 get_login_url 重试后仍失败")
}

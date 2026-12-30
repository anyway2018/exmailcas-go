package main

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
)

// 本文件实现「用户可读的业务错误」与「系统故障」的区分。
//
// 背景：客户（南方医科大学）明确要求「中间库无此 uid 直接报错」「邮箱域名不符报错」。
// 现有实现对所有失败一律 302 到 FALLBACK_URL——用户看到的是邮箱登录页，
// 完全不知道发生了什么，只能反复重试，运维也难以从用户反馈定位问题。
//
// 区分原则：
//   - **业务错误**（userFacingError）：账号/数据层面的确定性结论，用户需要知道原因。
//     渲染为可读错误页，或 302 到校方自建错误页（ERROR_PAGE_URL）。
//   - **系统故障**（数据库不可用、上游超时等）：用户无法处理，暴露细节反而有风险。
//     仍然 302 到 FALLBACK_URL，日志记录详情。
//
// 安全约束：错误页**绝不回显** uid、邮箱、数据库地址、SQL、上游错误码原文。

// 业务错误码。稳定不变，供校方错误页按 code 做差异化提示，也便于日志检索。
const (
	// errCodeUserNotFound：CAS 登录成功，但中间库没有该 uid 的行。
	// 按客户要求必须直接报错——不能推去扫码（否则会把未在门户登记的人
	// 通过扫码自助写入中间库，绕过门户的人员管控）。
	errCodeUserNotFound = "user_not_found"
	// errCodeAccountInactive：人事状态为离职/退学等，不允许登录。
	errCodeAccountInactive = "account_inactive"
	// errCodeMailInvalid：邮箱格式非法或超出长度上限。
	errCodeMailInvalid = "mail_invalid"
	// errCodeMailDomainRejected：邮箱域名不在学校白名单内。
	errCodeMailDomainRejected = "mail_domain_rejected"
	// errCodeMailRoleMismatch：邮箱域名与身份（学生/教师）不匹配。
	errCodeMailRoleMismatch = "mail_role_mismatch"
	// errCodeMailNotProvisioned：成员未开通企业邮箱（biz_mail 为空）。
	errCodeMailNotProvisioned = "mail_not_provisioned"
	// errCodeAuthFailed：企微授权过程失败（state 失效、身份不匹配等）。
	errCodeAuthFailed = "auth_failed"
	// errCodeMailLoginRejected：人员库中的邮箱在企业邮侧不可用（账号不存在/未授权）。
	// 属数据问题，需校方修正 user.mail；程序无法自愈（回写只填空、不覆盖）。
	errCodeMailLoginRejected = "mail_login_rejected"
)

// userFacingError 是可以直接展示给用户的业务错误。
//
// 与普通 error 的区别：携带稳定的 code 与面向用户的可读 message。
// message 只描述「发生了什么、该怎么办」，不含任何个人信息或系统细节。
type userFacingError struct {
	code    string
	message string
	// cause 供日志记录原始原因，不展示给用户。
	cause error
}

func (e *userFacingError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s（%v）", e.code, e.message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.code, e.message)
}

func (e *userFacingError) Unwrap() error { return e.cause }

// newUserFacingError 构造业务错误。message 面向用户，cause 仅入日志。
func newUserFacingError(code, message string, cause error) *userFacingError {
	return &userFacingError{code: code, message: message, cause: cause}
}

// asUserFacingError 判断 err 是否为业务错误。
func asUserFacingError(err error) (*userFacingError, bool) {
	var ufe *userFacingError
	if errors.As(err, &ufe) {
		return ufe, true
	}
	return nil, false
}

// handleUserFacingError 渲染业务错误。
//
// 两种输出方式（按配置二选一）：
//  1. 配置了 ERROR_PAGE_URL：302 到校方错误页，附带 code 与 message 查询参数，
//     校方可完全自定义页面样式与文案。
//  2. 未配置：渲染内置的最小 HTML 错误页（无外部资源、无脚本）。
//
// 无论哪种方式都禁止缓存：避免错误页被浏览器/代理缓存后掩盖后续状态变化。
func (s *server) handleUserFacingError(w http.ResponseWriter, r *http.Request, ufe *userFacingError) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")

	if s.cfg.ErrorPageURL != "" {
		u, err := url.Parse(s.cfg.ErrorPageURL)
		if err != nil {
			// 配置非法时不应让用户看到空白页：降级为内置错误页。
			// （loadConfig 已校验 URL 格式，这里只是防御性兜底。）
			s.logger.Error("ERROR_PAGE_URL 解析失败，降级为内置错误页", "err", err)
		} else {
			q := u.Query()
			q.Set("code", ufe.code)
			q.Set("msg", ufe.message)
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 403 而非 200：语义上这是「已认证但无权访问」，也避免被监控误判为正常响应。
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, builtinErrorPageHTML, html.EscapeString(s.cfg.SchoolName),
		html.EscapeString(ufe.code), html.EscapeString(ufe.message))
}

// builtinErrorPageHTML 是内置错误页模板。
//
// 安全要点：
//   - 三个占位符全部经 html.EscapeString 转义，school 名来自环境变量、
//     code 为内部常量、message 为内部文案，均无用户输入，但仍统一转义；
//   - 无任何外部资源（字体/脚本/图片），不引入 CSP 风险；
//   - 页面不含 uid、邮箱等任何个人信息。
const builtinErrorPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>无法进入邮箱</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;
margin:0;padding:24px;background:#f5f5f4;color:#2c2c2a;line-height:1.6}
.box{max-width:560px;margin:10vh auto;background:#fff;border:1px solid #d3d1c7;border-radius:12px;padding:32px}
h1{font-size:18px;font-weight:500;margin:0 0 8px}
.org{font-size:13px;color:#5f5e5a;margin:0 0 24px}
p{font-size:14px;margin:0 0 24px}
code{font-size:12px;color:#888780;background:#f1efe8;padding:2px 6px;border-radius:4px}
</style>
</head>
<body>
<div class="box">
<h1>无法进入邮箱</h1>
<p class="org">%s</p>
<p>%s</p>
<p><code>%s</code></p>
</div>
</body>
</html>
`

// userFacingMessage 返回面向用户的说明文案。
// 文案只描述原因与建议动作，不含任何个人信息或系统内部细节。
func userFacingMessage(code string) string {
	switch code {
	case errCodeUserNotFound:
		return "统一身份认证已通过，但门户人员库中没有您的账号。请联系信息化部门核实您的学工号是否已录入门户。"
	case errCodeAccountInactive:
		return "您的账号状态异常（已离职或已退学），无法进入邮箱。如有疑问请联系信息化部门。"
	case errCodeMailInvalid:
		return "人员库中登记的邮箱格式不正确。请联系信息化部门更正后重试。"
	case errCodeMailDomainRejected:
		return "人员库中登记的邮箱不属于本校企业邮箱域名。请联系信息化部门更正后重试。"
	case errCodeMailRoleMismatch:
		return "人员库中登记的邮箱与您的身份（学生/教师）不匹配。请联系信息化部门更正后重试。"
	case errCodeMailNotProvisioned:
		return "您的企业微信账号尚未开通企业邮箱。请联系信息化部门开通后重试。"
	case errCodeAuthFailed:
		return "企业微信授权未完成或已过期，请重新从企业微信工作台进入。"
	case errCodeMailLoginRejected:
		return "人员库中登记的邮箱在企业邮箱系统中不可用（可能尚未开通或已停用）。请联系信息化部门核实后重试。"
	default:
		return "登录过程中出现问题，请稍后重试或联系信息化部门。"
	}
}

// isSafeIdentifier 校验 SQL 标识符（表名）是否安全。
//
// 表名来自环境变量，虽属可信配置，但仍必须严格白名单校验：
// 它会被拼进 SQL（无法用占位符），一旦配置被误改或注入，
// 就可能变成 SQL 注入面。这里只允许字母、数字、下划线，且长度受限。
func isSafeIdentifier(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_':
		default:
			return false
		}
	}
	// 数字开头虽合法，但几乎必然是配置错误（MySQL 允许但需引号），直接拒绝更安全。
	if s[0] >= '0' && s[0] <= '9' {
		return false
	}
	return true
}

// normalizeMail 归一化邮箱：去首尾空白，域名转小写。
//
// 中间库由校方批量维护，可能混入首尾空格或大写域名；
// 归一化后才能与白名单稳定比对，也避免把带空格的值回写进库。
// 注意：只归一化用于比对的值，回写时使用归一化后的结果，
// 因此不会把校方原有的大小写格式改掉（回写仅发生在 mail 为空时）。
func normalizeMail(mail string) string {
	mail = strings.TrimSpace(mail)
	local, domain, ok := strings.Cut(mail, "@")
	if !ok {
		return mail
	}
	return local + "@" + strings.ToLower(domain)
}

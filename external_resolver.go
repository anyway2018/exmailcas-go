package main

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// externalDBResolver 是「校方中间库」来源层（MAIL_RESOLVER=external_db）。
//
// 与 wecomOAuthResolver 的关键差异：
//
//	① 邮箱以**校方 user.mail 为准**，程序不维护映射表；
//	② **三态判断**而非两态：行不存在 → 报错（不是去扫码）；
//	③ 从库里读出的邮箱**同样要做域名白名单校验**（wecom_oauth 只校验新取到的 biz_mail）；
//	④ 回写只填空，绝不覆盖校方批量维护的值，也绝不 INSERT 新行；
//	⑤ 自愈只写侧表 sso_state，**绝不修改 user.mail / user.status**。
//
// 客户（南方医科大学）流程：
//
//	CAS 取 uid → 查中间库
//	  ├─ uid 行不存在           → 报错（CAS 有、中间库没有）
//	  ├─ status 不在白名单       → 报错（离职/退学）
//	  ├─ sso_state=0 或 mail 空  → 跳企微扫码，回写 user.mail + 侧表
//	  └─ mail 有值              → 精确域名白名单 → 换企业邮登录链接
//
// ★ 键的区分（极易写错）：中间库查询键是 **CAS uid**（user 表主键）；
// 企微身份校验键是**模板渲染后的 userid**。两者在模板非 {uid} 时不同，
// 混用会把邮箱写到错误的行上。见 oauthAPI.expectedUserID 的说明。
type externalDBResolver struct {
	*oauthAPI
	store  externalStore
	states *oauthStateStore
}

// newExternalDBResolver 构造中间库来源层。
func newExternalDBResolver(client *http.Client, cfg *Config, store externalStore, logger *slog.Logger) *externalDBResolver {
	return &externalDBResolver{
		oauthAPI: &oauthAPI{
			client:        client,
			cfg:           cfg,
			cache:         &tokenCache{},
			apiBase:       cfg.WecomAPIBase,
			authorizeBase: cfg.WecomAuthorizeBase,
			logger:        logger,
			notify:        newAuthNotifyLimiter(authNotifyCooldown),
		},
		store:  store,
		states: newOAuthStateStore(cfg.WecomStateTTL, 10000),
	}
}

// Resolve 实现 MailResolver：查中间库并按四态分流。
//
// 数据库故障返回**普通错误**（走兜底），绝不触发重新授权——
// 中间库抖动时 forcing 全员扫码会把故障放大成授权风暴。
func (r *externalDBResolver) Resolve(ctx context.Context, identity string) (MailInfo, error) {
	// uid 必须去首尾空白：MySQL 的 utf8mb4_general_ci 排序规则会忽略尾部空格，
	// 不 trim 会导致「查得到但 uid 不一致」，回写时定位到错误的行。
	uid := strings.TrimSpace(identity)
	if uid == "" {
		return MailInfo{}, newUserFacingError(errCodeUserNotFound, userFacingMessage(errCodeUserNotFound), nil)
	}

	u, ok, err := r.store.Lookup(ctx, uid)
	if err != nil {
		return MailInfo{}, err // 系统故障 → 兜底，不授权
	}
	if !ok {
		// 客户明确要求：CAS 有、中间库没有 → 直接报错，不得推去扫码。
		// 若这里返回 errNeedAuthorization，未在门户登记的人就能通过扫码
		// 自助写入中间库，绕过门户的人员管控。
		return MailInfo{}, newUserFacingError(errCodeUserNotFound, userFacingMessage(errCodeUserNotFound), nil)
	}
	if !r.statusAllowed(u.Status) {
		return MailInfo{}, newUserFacingError(errCodeAccountInactive, userFacingMessage(errCodeAccountInactive), nil)
	}
	if u.SSOState == 0 {
		// 侧表标记失效：即使 mail 有值也强制重新扫码（邮箱可能已变更）。
		return MailInfo{}, errNeedAuthorization
	}

	mail := normalizeMail(u.Mail)
	if mail == "" {
		// 行存在但未登记邮箱 → 走扫码自助补充（客户流程第 4 点）。
		return MailInfo{}, errNeedAuthorization
	}
	if err := r.validateMail(mail, u.Role); err != nil {
		return MailInfo{}, err
	}
	return MailInfo{Mail: mail, Status: 1}, nil
}

// AuthorizationRedirect 实现 authorizationResolver：签发 state 并构造授权页 URL。
func (r *externalDBResolver) AuthorizationRedirect(_ context.Context, uid string) (string, error) {
	state, err := r.states.issue(strings.TrimSpace(uid))
	if err != nil {
		return "", err
	}
	redirectURI := r.cfg.PublicBaseURL + r.cfg.WecomCallbackPath
	return r.authorizeURL(redirectURI, state), nil
}

// CompleteAuthorization 实现 authorizationResolver：
// state 校验 -> code 换身份 -> ticket 换 biz_mail -> 校验 -> 回写中间库 -> 继续登录。
//
// 回写策略（安全关键）：
//  1. 只 UPDATE 已存在的 uid 行，**绝不 INSERT**（uid 由门户业务维护）；
//  2. 只在 mail 为空时写入，**绝不覆盖**校方批量维护的值；
//  3. 若并发下校方已填上邮箱（WriteBackMail 返回 false），必须重新读取并以校方值为准。
func (r *externalDBResolver) CompleteAuthorization(ctx context.Context, req *http.Request) (string, MailInfo, error) {
	q := req.URL.Query()
	uid, bizMail, err := r.consumeStateAndFetch(ctx, r.states, q.Get("state"), q.Get("code"))
	if err != nil {
		// state 失效/身份不匹配等：属授权过程失败，用户可读。
		if err == errStateInvalid || err == errIdentityMismatch {
			return uid, MailInfo{}, newUserFacingError(errCodeAuthFailed, userFacingMessage(errCodeAuthFailed), err)
		}
		return uid, MailInfo{}, err // 上游接口故障 → 兜底
	}
	if bizMail == "" {
		return uid, MailInfo{}, newUserFacingError(
			errCodeMailNotProvisioned, userFacingMessage(errCodeMailNotProvisioned), errBizMailEmpty)
	}
	mail := normalizeMail(bizMail)

	// ★ 回写前必须先读一次当前行，拿到 role 做交叉校验。
	//
	// 为什么不能在回写后或跳过：回写是写**校方生产库**，一旦把「学生 + 教师域邮箱」
	// 这种串号值写进去，清理成本远高于当场拒绝（校方批量导入可能覆盖，也可能长期
	// 留存成脏数据）。此前实现用 validateMail(mail, 0) 跳过 role 校验，
	// 实测会把不合规组合写进库，且当次登录还能成功——本次修复即为堵这个洞。
	//
	// 同时这里也覆盖了「行不存在」与「状态已变更」两种时序：授权期间校方可能
	// 删行或把该用户置为离职，此时绝不能回写。
	pre, ok, err := r.store.Lookup(ctx, uid)
	if err != nil {
		return uid, MailInfo{}, err // 读库失败 → 兜底，不回写
	}
	if !ok {
		return uid, MailInfo{}, newUserFacingError(errCodeUserNotFound, userFacingMessage(errCodeUserNotFound), nil)
	}
	if !r.statusAllowed(pre.Status) {
		return uid, MailInfo{}, newUserFacingError(errCodeAccountInactive, userFacingMessage(errCodeAccountInactive), nil)
	}
	// 校验必须在回写之前：非法值一旦写进校方生产库，清理成本远高于直接拒绝。
	if err := r.validateMail(mail, pre.Role); err != nil {
		return uid, MailInfo{}, err
	}

	written, err := r.store.WriteBackMail(ctx, uid, mail)
	if err != nil {
		return uid, MailInfo{}, err // 回写失败 → 兜底，下次登录重新扫码
	}
	if !written {
		// 该行 mail 已被校方并发填上，或状态已变更。
		// 必须重新读取并以校方值为准，绝不能用自己的 biz_mail 继续——
		// 否则会用一个校方已作废的邮箱换取登录链接。
		u, ok, lerr := r.store.Lookup(ctx, uid)
		if lerr != nil {
			return uid, MailInfo{}, lerr
		}
		if !ok {
			return uid, MailInfo{}, newUserFacingError(errCodeUserNotFound, userFacingMessage(errCodeUserNotFound), nil)
		}
		if !r.statusAllowed(u.Status) {
			return uid, MailInfo{}, newUserFacingError(errCodeAccountInactive, userFacingMessage(errCodeAccountInactive), nil)
		}
		mail = normalizeMail(u.Mail)
		if mail == "" {
			// 极少见：校方把 mail 清空了。回退到刚取到的 biz_mail（已通过校验）。
			mail = normalizeMail(bizMail)
		}
		if verr := r.validateMail(mail, u.Role); verr != nil {
			return uid, MailInfo{}, verr
		}
	}

	// 侧表登记授权成功（sso_state=1，fail_count 归零）。
	// 失败不回滚已回写的 mail：mail 本身是正确数据，只是「下次是否重扫」的标记没更新，
	// 最坏结果是下次多扫一次码。若因此报错反而会让用户本次登录失败，得不偿失。
	if err := r.store.MarkAuthorized(ctx, uid); err != nil {
		if r.logger != nil {
			r.logger.Warn("登记授权状态失败（不影响本次登录）", "uid", uid, "err", err)
		}
	}
	return uid, MailInfo{Mail: mail, Status: 1}, nil
}

// InvalidateMapping 实现 authorizationResolver：目标侧换登录链接失败后的处置。
//
// ★ 与 wecom_oauth 的本质差异：**本模式不做「置失效 + 强制重扫」的自愈**。
//
// 根因（已实测复现）：本模式邮箱以校方 user.mail 为准，而回写**只填空、绝不覆盖**。
// 当 mail 已有值且该值在企业邮侧不可用时，把 sso_state 置 0 强制重扫，
// 重新取到的 biz_mail 写不进库（mail 非空），流程退回同一个坏值再次失败，
// 于是用户**每次登录都要扫码、且必然失败**——死循环，且把一次数据错误
// 放大成「全员反复扫码」的运维事故。
//
// 正确处置：
//  1. 只累加侧表 fail_count 供运维定位（绝不改 sso_state、绝不碰 user 表）；
//  2. 给用户可读错误（见 PresentLoginFailure），而不是默默兜底让其反复重试；
//  3. 由校方修正 user.mail 后自然恢复。
func (r *externalDBResolver) InvalidateMapping(ctx context.Context, uid string, loginErr error) bool {
	if !isAccountClassExmailErr(loginErr) {
		return false // 瞬时错误：不记失败、不打扰用户
	}
	if err := r.store.RecordFailure(ctx, strings.TrimSpace(uid)); err != nil {
		if r.logger != nil {
			r.logger.Warn("记录登录失败次数失败", "uid", uid, "err", err)
		}
	}
	// 返回 false：告知主流程「没有下次重新授权」，避免日志误报自愈。
	return false
}

// PresentLoginFailure 实现 loginFailurePresenter：把企业邮账号类错误转成用户可读提示。
//
// 为什么需要：校方库里的邮箱在企业邮侧不存在/未授权时，用户需要知道
// 「是数据问题、该找信息化部门」，而不是被静默跳到邮箱登录页反复重试。
// 瞬时错误（网络/限流/token）返回 nil，仍走兜底——用户无法处理，也不该暴露细节。
func (r *externalDBResolver) PresentLoginFailure(loginErr error) error {
	if !isAccountClassExmailErr(loginErr) {
		return nil
	}
	return newUserFacingError(errCodeMailLoginRejected, userFacingMessage(errCodeMailLoginRejected), loginErr)
}

// MarkLoginSuccess 记录一次成功登录（仅在启用 EXT_TRACK_LAST_CHECK 时真正写库）。
func (r *externalDBResolver) MarkLoginSuccess(ctx context.Context, uid string) {
	if err := r.store.MarkLoginSuccess(ctx, strings.TrimSpace(uid)); err != nil && r.logger != nil {
		// 只记日志：登录已经成功，绝不能因统计写入失败而影响用户。
		r.logger.Warn("更新登录检查时间失败（不影响本次登录）", "uid", uid, "err", err)
	}
}

// statusAllowed 判断人事状态是否允许登录。
func (r *externalDBResolver) statusAllowed(status int) bool {
	for _, s := range r.cfg.ExtAllowedStatuses {
		if s == status {
			return true
		}
	}
	return false
}

// validateMail 校验邮箱可使用：格式、长度、精确域名白名单、可选的身份-域名交叉校验。
//
// 与 validBizMail 的差异：
//   - 长度上限来自配置（EXT_MAIL_MAX_LEN），对齐 user.mail 的 varchar(50)；
//     超长在 MySQL 非严格模式下会**静默截断**，截断后的地址可能指向他人，必须前置拦截。
//   - 域名**精确匹配**，不做子域后缀匹配：客户只允许 nfu.edu.cn 与 stu.nfu.edu.cn 两个域，
//     后缀匹配会让 evil.nfu.edu.cn 之类一并放行。
//   - role>0 时额外做身份-域名交叉校验（仅当配置了 EXT_ROLE_DOMAIN_MAP）。
func (r *externalDBResolver) validateMail(mail string, role int) error {
	if !validMailFormat(mail, r.cfg.ExtMailMaxLen) {
		return newUserFacingError(errCodeMailInvalid, userFacingMessage(errCodeMailInvalid), nil)
	}
	domain := mailDomain(mail)
	if !domainInList(domain, r.cfg.ExtMailAllowDomains) {
		return newUserFacingError(errCodeMailDomainRejected, userFacingMessage(errCodeMailDomainRejected), nil)
	}
	if role > 0 && len(r.cfg.ExtRoleDomainMap) > 0 {
		want, ok := r.cfg.ExtRoleDomainMap[role]
		if ok && len(want) > 0 && !domainInList(domain, want) {
			return newUserFacingError(errCodeMailRoleMismatch, userFacingMessage(errCodeMailRoleMismatch), nil)
		}
	}
	return nil
}

// validMailFormat 校验邮箱基本格式：非空、长度上限、单一 @、无空白、local/domain 非空。
func validMailFormat(mail string, maxLen int) bool {
	if mail == "" || len(mail) > maxLen {
		return false
	}
	if strings.Count(mail, "@") != 1 {
		return false
	}
	if strings.ContainsAny(mail, " \t\r\n") {
		return false
	}
	local, domain, _ := strings.Cut(mail, "@")
	return local != "" && domain != ""
}

// mailDomain 提取小写域名。调用方须先通过 validMailFormat。
func mailDomain(mail string) string {
	_, domain, _ := strings.Cut(mail, "@")
	return strings.ToLower(domain)
}

// domainInList 判断域名是否**精确**在白名单内（不做子域后缀匹配）。
func domainInList(domain string, allow []string) bool {
	for _, a := range allow {
		if strings.EqualFold(strings.TrimSpace(a), domain) {
			return true
		}
	}
	return false
}

// parseRoleDomainMap 解析「身份 -> 允许域名」映射。
//
// 格式：EXT_ROLE_DOMAIN_MAP=1=stu.nfu.edu.cn,2=nfu.edu.cn
// 键为 role（user.role：1学生 2教师 3计划外），值为该身份允许的邮箱域名（可多个，用 | 分隔）。
// 解析失败返回错误，由 loadConfig fail fast。
func parseRoleDomainMap(s string) (map[int][]string, error) {
	out := make(map[int][]string)
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		roleStr, domainsStr, ok := strings.Cut(part, "=")
		if !ok {
			return nil, errInvalidRoleDomainMap(part)
		}
		role, err := strconv.Atoi(strings.TrimSpace(roleStr))
		if err != nil || role <= 0 {
			return nil, errInvalidRoleDomainMap(part)
		}
		var domains []string
		for _, d := range strings.Split(domainsStr, "|") {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" {
				continue
			}
			if strings.ContainsAny(d, "/:@ \t") {
				return nil, errInvalidRoleDomainMap(part)
			}
			domains = append(domains, d)
		}
		if len(domains) == 0 {
			return nil, errInvalidRoleDomainMap(part)
		}
		out[role] = append(out[role], domains...)
	}
	if len(out) == 0 {
		return nil, errInvalidRoleDomainMap(s)
	}
	return out, nil
}

// errInvalidRoleDomainMap 构造格式错误提示（不含任何敏感值）。
func errInvalidRoleDomainMap(bad string) error {
	return &configError{msg: "EXT_ROLE_DOMAIN_MAP 格式非法，应形如 1=stu.example.edu.cn,2=example.edu.cn（多个域名用 | 分隔），非法项：" + bad}
}

// configError 是配置校验错误，与运行期错误区分开。
type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

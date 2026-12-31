package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// server 承载所有依赖，供各 HTTP handler 使用。
type server struct {
	cfg      *Config
	client   *http.Client
	resolver MailResolver  // 工号->邮箱映射，可插拔
	exmail   *exmailClient // 企业邮 API 客户端（含独立 token 缓存）
	metrics  *metrics
	logger   *slog.Logger
	mapping  mappingStore  // 自建映射库（仅 wecom_oauth 模式），nil 表示未启用，供优雅关闭
	extStore externalStore // 校方中间库（仅 external_db 模式），nil 表示未启用，供优雅关闭与就绪探测
}

func newServer(cfg *Config, logger *slog.Logger) (*server, error) {
	client := newHTTPClient(cfg.HTTPTimeout)

	// 两种模式都把存储视为核心依赖：初始化失败 fail fast 拒绝启动，
	// 避免带病上线后所有登录都兜底。其他模式不打开任何数据库连接。
	var (
		store    mappingStore
		extStore externalStore
	)
	switch cfg.MailResolver {
	case "wecom_oauth":
		var err error
		store, err = newMySQLMappingStore(cfg.MySQLDSN)
		if err != nil {
			return nil, err
		}
	case "external_db":
		var err error
		extStore, err = newMySQLExternalStore(cfg)
		if err != nil {
			return nil, err
		}
	}

	resolver, err := newMailResolver(cfg, client, store, extStore, logger)
	if err != nil {
		if store != nil {
			_ = store.Close()
		}
		if extStore != nil {
			_ = extStore.Close()
		}
		return nil, err
	}
	srv := &server{
		cfg:      cfg,
		client:   client,
		resolver: resolver,
		exmail: &exmailClient{
			client:  client,
			cfg:     cfg,
			cache:   &tokenCache{},
			apiBase: defaultExmailAPIBase,
		},
		metrics:  newMetrics(),
		logger:   logger,
		mapping:  store,
		extStore: extStore,
	}
	if cfg.MailResolver == "wecom" {
		logger.Warn("MAIL_RESOLVER=wecom（通讯录 user/get）已失效：企业微信敏感字段（biz_mail/email 等）" +
			"一律需成员 OAuth2 授权，2022-06-20 之前创建的存量应用实测同样取不到。" +
			"该模式仅保留历史兼容，实际登录将全部兜底；请改用 MAIL_RESOLVER=wecom_oauth（方案 C：成员授权 + MySQL 映射）" +
			"或 external_db（学校提供现成中间库）")
	}
	if cfg.MailResolver == "wecom_oauth" && len(cfg.WecomMailAllowDomains) == 0 {
		logger.Warn("未配置 WXWORK_MAIL_ALLOW_DOMAINS：biz_mail 仅做基本格式校验，" +
			"建议配置学校企业邮域名白名单，防止个人邮箱或异常值入库")
	}
	if cfg.MailResolver == "wecom_oauth" && cfg.WecomMappingTTL > 0 {
		logger.Warn("已启用映射新鲜度检查（WXWORK_MAPPING_TTL_DAYS>0）：请确认 MYSQL_DSN 的 loc 与数据库时区一致，"+
			"否则 updated_at 的年龄判断会按小时级偏移，导致映射被提前判定过期而频繁重新授权",
			"dsn_loc", cfg.MySQLLoc)
	}
	if cfg.MailResolver == "external_db" && cfg.ExtTrackLastCheck {
		logger.Info("已启用 EXT_TRACK_LAST_CHECK：每次成功登录都会 UPDATE 侧表 last_check，" +
			"请确认中间库账号已获侧表 UPDATE 权限且写入压力可接受")
	}
	return srv, nil
}

// handleLogin 是核心单点登录入口。
//
// 流程：无 ticket -> 302 到 CAS 登录页；带 ticket -> 校验 CAS 取工号 ->
// 映射邮箱账号 -> 换取企业邮一次性免密链接 -> 302 进邮箱。
//
// 任一环节失败都 302 到 FALLBACK_URL，绝不向用户暴露 500 错误页。
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := r.Context()
	logBase := []any{"school", s.cfg.SchoolName}

	ticket := r.URL.Query().Get("ticket")
	if ticket == "" {
		// 第一步：未携带 ST 票据，重定向到 CAS 登录页
		noStoreRedirect(w, r, s.cfg.casLoginRedirect())
		return
	}

	// 第二步：用 ST 向 CAS 校验，取得身份标识（工号）
	uid, err := validateCASTicket(ctx, s.client, s.cfg, ticket)
	if err != nil {
		s.metrics.incFailure("cas")
		s.logger.Warn("cas validate failed",
			append(logBase, "err", err, "elapsed_ms", time.Since(start).Milliseconds())...)
		noStoreRedirect(w, r, s.cfg.FallbackURL)
		return
	}

	// 第三步：按配置的映射来源，把工号解析为邮箱登录账号
	info, err := s.resolver.Resolve(ctx, uid)
	if err != nil {
		// 映射未命中不是失败，而是把浏览器 302 到企微授权页，
		// 成员点「同意」后由 /wecom/callback 完成落库并继续登录。
		if errors.Is(err, errNeedAuthorization) {
			if ar, ok := s.resolver.(authorizationResolver); ok {
				// 外部浏览器（非企微客户端）打开时，直接 302 到授权页只会看到
				// 「请在企业微信客户端打开链接」。改为通过企微应用消息把授权卡片
				// 推送给本人，浏览器展示可读指引页；推送失败则退回原 302 行为。
				notifier, pushOn := s.resolver.(authMessageNotifier)
				pushOn = pushOn && s.shouldSendAuthMessage(r)
				now := time.Now()
				var (
					st      authWaitState
					waiting bool
				)
				if pushOn {
					// 指引页会自动刷新回这里：已推送且卡片仍在有效期内时只重绘页面，
					// 不重新签发 state、不重复推送卡片（详见 wecom_notify.go）。
					st, waiting = s.authWaitState(r, uid)
					if waiting && now.Before(st.Expires) {
						s.handleAuthMessageSent(w, r)
						return
					}
					if waiting && st.Count >= authWaitMaxRenew {
						s.clearAuthWaitCookie(w, r)
						s.handleAuthLinkExpired(w, r)
						return
					}
				}
				authURL, aerr := ar.AuthorizationRedirect(ctx, uid)
				if aerr == nil {
					if pushOn {
						if nerr := notifier.NotifyAuthorization(ctx, uid, authURL); nerr == nil {
							count := 1
							if waiting {
								count = st.Count + 1
							}
							s.setAuthWaitCookie(w, uid, now.Add(s.authWaitCookieTTL()), count)
							s.logger.Info("auth card pushed to wecom",
								append(logBase, "uid", uid,
									"elapsed_ms", time.Since(start).Milliseconds())...)
							s.handleAuthMessageSent(w, r)
							return
						} else {
							s.logger.Warn("push auth card failed, fallback to redirect",
								append(logBase, "uid", uid, "err", nerr,
									"elapsed_ms", time.Since(start).Milliseconds())...)
						}
					}
					s.clearAuthWaitCookie(w, r)
					s.logger.Info("redirect to wecom authorization",
						append(logBase, "uid", uid)...)
					noStoreRedirect(w, r, authURL)
					return
				}
				err = aerr // 签发 state 失败等，按普通失败兜底
			}
		}
		// 业务错误（中间库无此 uid / 状态异常 / 邮箱域名不符等）：
		// 给用户可读的原因，而不是默默跳到邮箱登录页让其反复重试。
		if ufe, ok := asUserFacingError(err); ok {
			s.clearAuthWaitCookie(w, r)
			s.metrics.incFailure("user_error")
			s.logger.Warn("login rejected by business rule",
				append(logBase, "uid", uid, "code", ufe.code, "err", err,
					"elapsed_ms", time.Since(start).Milliseconds())...)
			s.handleUserFacingError(w, r, ufe)
			return
		}
		s.clearAuthWaitCookie(w, r)
		s.metrics.incFailure("resolve")
		s.logger.Warn("mail resolve failed",
			append(logBase, "uid", uid, "err", err, "elapsed_ms", time.Since(start).Milliseconds())...)
		noStoreRedirect(w, r, s.cfg.FallbackURL)
		return
	}

	// 映射已就绪（首次授权完成后的自动刷新会走到这里）：清掉等待状态再完成登录。
	s.clearAuthWaitCookie(w, r)
	s.finishLogin(w, r, uid, info, start)
}

// finishLogin 完成映射之后的公共链路：账号状态校验 -> 换取一次性免密链接 -> 302。
// 由 handleLogin（映射命中）与 handleWecomCallback（授权成功）共用。
func (s *server) finishLogin(w http.ResponseWriter, r *http.Request, uid string, info MailInfo, start time.Time) {
	ctx := r.Context()
	logBase := []any{"school", s.cfg.SchoolName}

	// 账号状态校验。企业微信通讯录 status 语义：
	//   1=已激活 2=已禁用 4=未激活 5=退出企业。
	// 已禁用/已退出成员不允许换取一次性免密链接，直接兜底，避免给失效账号发放登录凭据。
	// 未激活(4)与未知(0)暂不拦截：部分学校通讯录未回填 status，误拦会导致正常成员无法登录。
	if info.Status == 2 || info.Status == 5 {
		s.metrics.incFailure("resolve")
		s.logger.Warn("account disabled",
			append(logBase, "uid", uid, "account_status", info.Status, "elapsed_ms", time.Since(start).Milliseconds())...)
		noStoreRedirect(w, r, s.cfg.FallbackURL)
		return
	}

	// 用邮箱账号换取腾讯企业邮一次性免密登录链接
	loginURL, err := s.exmail.getLoginURL(ctx, info.Mail)
	if err != nil {
		s.metrics.incFailure("get_login_url")
		// 自愈：仅账号类业务错误才失效映射（下次登录重新授权）；
		// 网络抖动/限流/token 类错误不清映射，避免一次抖动放大成全员授权风暴。
		if ar, ok := s.resolver.(authorizationResolver); ok && ar.InvalidateMapping(ctx, uid, err) {
			s.logger.Warn("映射已自愈失效，下次登录将重新授权",
				append(logBase, "uid", uid)...)
		}
		s.logger.Warn("get_login_url failed",
			append(logBase, "uid", uid, "account_status", info.Status, "err", err, "elapsed_ms", time.Since(start).Milliseconds())...)
		// 来源层若判定为「用户可读的数据问题」（如人员库邮箱在企业邮侧不可用），
		// 给出明确原因；否则仍兜底，不向用户暴露系统细节。
		if p, ok := s.resolver.(loginFailurePresenter); ok {
			if ufe, isUserFacing := asUserFacingError(p.PresentLoginFailure(err)); isUserFacing {
				s.metrics.incFailure("user_error")
				s.handleUserFacingError(w, r, ufe)
				return
			}
		}
		noStoreRedirect(w, r, s.cfg.FallbackURL)
		return
	}

	// 302 跳转到邮箱（不记录 login_url，其含一次性凭据）
	s.metrics.incSuccess(time.Since(start).Milliseconds())
	s.logger.Info("sso success",
		append(logBase, "uid", uid, "account_status", info.Status, "elapsed_ms", time.Since(start).Milliseconds())...)

	// 记录成功（可选实现，失败只记日志，绝不影响已成功的跳转）。
	if ar, ok := s.resolver.(authorizationResolver); ok {
		ar.MarkLoginSuccess(ctx, uid)
	}
	noStoreRedirect(w, r, loginURL)
}

// handleWecomCallback 处理企微 OAuth2 授权回调（方案 C 第②层的后半程）。
//
// 流程：校验 state（一次性、绑定 CAS 账号）-> code 换 userid+user_ticket ->
// ticket 换 biz_mail -> 校验身份绑定与邮箱合法性 -> 落 MySQL -> 继续换链接跳转。
// 全程一次请求内同步完成；任一环节失败 302 到 FALLBACK_URL。
//
// 安全说明：本入口与 /login 一样是纯浏览器跳转语义，仅接受 GET / HEAD。
// 日志不记录 code / user_ticket / biz_mail（均属凭据或个人信息）。
func (s *server) handleWecomCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ar, ok := s.resolver.(authorizationResolver)
	if !ok {
		http.NotFound(w, r)
		return
	}

	start := time.Now()
	uid, info, err := ar.CompleteAuthorization(r.Context(), r)
	if err != nil {
		// 业务错误（未开通邮箱 / 授权失效 / 中间库无此 uid 等）给用户可读原因。
		if ufe, ok := asUserFacingError(err); ok {
			s.metrics.incFailure("user_error")
			s.logger.Warn("wecom oauth rejected by business rule",
				"school", s.cfg.SchoolName, "uid", uid, "code", ufe.code, "err", err,
				"elapsed_ms", time.Since(start).Milliseconds())
			s.handleUserFacingError(w, r, ufe)
			return
		}
		s.metrics.incFailure("wecom_oauth")
		s.logger.Warn("wecom oauth callback failed",
			"school", s.cfg.SchoolName, "uid", uid, "err", err,
			"elapsed_ms", time.Since(start).Milliseconds())
		noStoreRedirect(w, r, s.cfg.FallbackURL)
		return
	}
	s.logger.Info("wecom oauth authorized",
		"school", s.cfg.SchoolName, "uid", uid,
		"elapsed_ms", time.Since(start).Milliseconds())
	s.finishLogin(w, r, uid, info, start)
}

// noStoreRedirect 执行 302 跳转并禁止缓存。
// 跳转目标可能含一次性 CAS ST 或 login_url，若被浏览器/代理缓存会导致重放失败。
func noStoreRedirect(w http.ResponseWriter, r *http.Request, target string) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	http.Redirect(w, r, target, http.StatusFound)
}

// handleHealthz 供容器健康检查与本机探活使用。
// 仅响应 GET / HEAD，其余方法返回 405。
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	// 末尾带换行：交互式 curl /healthz 时输出单独成行，
	// 不会与 shell 提示符粘连导致误判为「无返回」。
	_, _ = w.Write([]byte("ok\n"))
}

// readyProbeTimeout 是就绪探测的独立超时：探测只做一次 Ping，不应拖住请求。
const readyProbeTimeout = 3 * time.Second

// handleReadyz 供负载均衡 / 运维判断「当前能否正常提供登录服务」。
//
// 与 /healthz 的分工：
//   - /healthz 是存活探针：只证明进程活着，映射库挂了也返回 200，
//     避免容器被反复重启（重启并不能修复外部数据库故障）。
//   - /readyz 是就绪探针：wecom_oauth 模式下会真实 Ping 映射库，
//     不可用时返回 503，让「容器健康但所有登录都兜底」的隐性故障可被发现。
//
// 探测使用独立 ctx（不继承请求 ctx）：客户端提前断开不应让探测被取消。
// 响应体只输出 ready / not ready，不回显任何连接信息（含数据库密码）。
func (s *server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	// 非数据库模式直接就绪。
	if s.mapping == nil && s.extStore == nil {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), readyProbeTimeout)
	defer cancel()
	if err := s.pingStore(ctx); err != nil {
		s.logger.Warn("就绪探测失败：存储库不可用", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready\n"))
}

// pingStore 探测当前模式所用的存储（自建映射库或校方中间库）。
// 两种模式互斥，newServer 只装配其中一个。
func (s *server) pingStore(ctx context.Context) error {
	if s.mapping != nil {
		return s.mapping.Ping(ctx)
	}
	return s.extStore.Ping(ctx)
}

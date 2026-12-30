package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	// MySQL 驱动：本项目唯一的第三方直接依赖（纯 Go，无 cgo）。
	// 仅在 MAIL_RESOLVER=wecom_oauth / external_db 时实际建立连接。
	_ "github.com/go-sql-driver/mysql"
)

// externalUser 是「中间库 user 表 LEFT JOIN SSO 侧表」后的一行。
//
// 刻意只包含单点登录真正需要的 4 个 user 列（uid/mail/status/role）：
// user 表还存有 id_card、phone 等敏感个人信息，本结构体在类型层面
// 就杜绝了它们被读取或误打日志的可能。
type externalUser struct {
	UID      string // 学工号（user 表主键）
	Mail     string // 邮箱，user.mail，NOT NULL DEFAULT ''，空串表示未登记
	Status   int    // 人事状态：1正常 2离职 3退学
	Role     int    // 身份：1学生 2教师 3计划外
	SSOState int    // 侧表 sso_state：1有效 0失效（侧表无此行时按 1 处理）
	HasSSO   bool   // 侧表是否存在该 uid 的行（校方批量导入的用户通常没有）
}

// externalStore 是「外部中间库」存储抽象。
//
// 与 mappingStore（自建 exmail_mapping 表）的本质区别：
//   - **不执行任何 DDL**：user 表与侧表都由校方建好，程序只读写；
//   - **绝不向 user 表 INSERT**：uid 行由门户业务维护，程序只 UPDATE 已存在的行；
//   - **绝不覆盖校方数据**：回写只在 mail 为空时生效；
//   - **自愈只动侧表**：失效标记写 sso_state，绝不碰 user.mail / user.status。
//
// 实现约定：
//   - Lookup 未命中返回 (零值, false, nil)，不得把「未命中」当错误；
//   - 任何错误信息不得回显 DSN（含数据库密码）；
//   - 不读取任何 DATETIME 列，因此**不要求 DSN 带 parseTime**（规避驱动扫描陷阱）。
type externalStore interface {
	// Lookup 按 uid 查 user 表并 LEFT JOIN 侧表。行不存在返回 (零值, false, nil)。
	Lookup(ctx context.Context, uid string) (externalUser, bool, error)
	// WriteBackMail 仅在 mail 为空时回写邮箱。返回是否真的写入（false 表示
	// 该行 mail 已被校方并发填上、或状态已变更，调用方需重新读取以校方值为准）。
	WriteBackMail(ctx context.Context, uid, mail string) (bool, error)
	// MarkAuthorized 在侧表登记一次成功授权（sso_state 置 1，fail_count 归零）。
	MarkAuthorized(ctx context.Context, uid string) error
	// RecordFailure 在侧表累加一次换登录链接失败（fail_count+1），**不改变 sso_state**。
	//
	// ★ 为什么不再提供「置 sso_state=0 强制重扫」：
	// 本模式邮箱以校方 user.mail 为准，而回写**只填空、绝不覆盖**。因此当 mail 已有值
	// 且该值在企业邮侧不可用时，重新扫码取到的 biz_mail 写不进去，流程会退回同一个坏值
	// 再失败一次——形成「每次登录都要扫码、且必然失败」的死循环。
	// 正确处置是记录失败供运维定位，由校方修正 user.mail。
	RecordFailure(ctx context.Context, uid string) error
	// MarkLoginSuccess 更新侧表 last_check（仅在启用跟踪时调用，避免每次登录都写库）。
	MarkLoginSuccess(ctx context.Context, uid string) error
	Ping(ctx context.Context) error
	Close() error
}

// mysqlExternalStore 是 externalStore 的 MySQL/MariaDB 实现。
type mysqlExternalStore struct {
	db          *sql.DB
	trackChecks bool // 是否在每次成功登录后更新 last_check

	lookupSQL        string
	writeSQL         string
	authorizeSQL     string
	recordFailureSQL string
	lastCheckSQL     string
}

// newMySQLExternalStore 打开连接池并校验表结构（不建表）。
func newMySQLExternalStore(cfg *Config) (*mysqlExternalStore, error) {
	return newExternalStoreWithDriver("mysql", cfg)
}

// newExternalStoreWithDriver 允许测试注入假驱动，生产路径固定 mysql。
func newExternalStoreWithDriver(driverName string, cfg *Config) (*mysqlExternalStore, error) {
	db, err := sql.Open(driverName, cfg.ExtDBDSN)
	if err != nil {
		return nil, fmt.Errorf("中间库 DSN 无效: %w", err)
	}
	// 连接池按「单校网关、登录峰值数百并发、每请求 1~2 条主键级 SQL」的量级设置。
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	s := &mysqlExternalStore{db: db, trackChecks: cfg.ExtTrackLastCheck}
	s.buildSQL(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("中间库连接失败: %w", err)
	}
	// 启动即校验两张表的必需列都存在且账号有 SELECT 权限：
	// 缺表/缺列/权限不足会让「每一次登录都失败并兜底」，而日志只有一句查询失败，
	// 运维几乎无法定位。放到启动阶段 fail fast，把必然故障提前暴露。
	if err := s.probeSchema(ctx, cfg); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// buildSQL 依据配置拼装全部 SQL。
//
// 表名来自环境变量，因此必须在 config.go 通过标识符白名单校验（见 isSafeIdentifier），
// 这里再包一层反引号。**绝不拼接任何来自请求的数据**——uid/mail 一律走占位符。
func (s *mysqlExternalStore) buildSQL(cfg *Config) {
	user := "`" + cfg.ExtUserTable + "`"
	sso := "`" + cfg.ExtSSOTable + "`"

	// 状态白名单已在 config 解析为 []int，这里转成字面量列表（纯整数，无注入面）。
	statuses := make([]string, 0, len(cfg.ExtAllowedStatuses))
	for _, st := range cfg.ExtAllowedStatuses {
		statuses = append(statuses, fmt.Sprintf("%d", st))
	}
	statusIn := strings.Join(statuses, ",")

	// LEFT JOIN：校方批量导入的用户在侧表没有行，此时 sso_state 为 NULL，
	// Lookup 统一按「有效」处理（见 Lookup 实现），避免要求校方为全员预建侧表行。
	s.lookupSQL = fmt.Sprintf(
		"SELECT u.`uid`, u.`mail`, u.`status`, u.`role`, s.`sso_state` "+
			"FROM %s u LEFT JOIN %s s ON s.`uid` = u.`uid` WHERE u.`uid` = ?",
		user, sso)

	// 回写三个条件缺一不可：
	//   uid = ?            定位到唯一行（主键）
	//   TRIM(mail) = ''    只填空，绝不覆盖校方批量维护的值。
	//                      用 TRIM 而非 mail = ''：校方可能写入纯空白字符，
	//                      若只判等号会永远匹配不上、导致无限重复扫码。
	//   status IN (...)    状态已变更（离职/退学）时不再写入
	s.writeSQL = fmt.Sprintf(
		"UPDATE %s SET `mail` = ? WHERE `uid` = ? AND TRIM(`mail`) = '' AND `status` IN (%s)",
		user, statusIn)

	s.authorizeSQL = fmt.Sprintf(
		"INSERT INTO %s (`uid`, `sso_state`, `auth_time`, `updated_at`, `last_check`, `fail_count`) "+
			"VALUES (?, 1, NOW(), NOW(), NOW(), 0) "+
			"ON DUPLICATE KEY UPDATE `sso_state` = 1, `updated_at` = NOW(), `last_check` = NOW(), `fail_count` = 0",
		sso)

	// 换登录链接失败只累加 fail_count，**绝不改 sso_state**。
	//
	// 用 INSERT ... ON DUPLICATE KEY UPDATE 而非纯 UPDATE：校方批量导入的用户
	// 在侧表没有行，纯 UPDATE 会静默影响 0 行、失败计数永远停在 0，运维查不出问题。
	//
	// 插入时 sso_state 显式给 1（有效）：本模式不再有「自动置失效」的语义，
	// 默认值必须是有效，否则新用户会被无意义地推去扫码。
	s.recordFailureSQL = fmt.Sprintf(
		"INSERT INTO %s (`uid`, `sso_state`, `updated_at`, `fail_count`) "+
			"VALUES (?, 1, NOW(), 1) "+
			"ON DUPLICATE KEY UPDATE `updated_at` = NOW(), `fail_count` = `fail_count` + 1",
		sso)

	s.lastCheckSQL = fmt.Sprintf(
		"UPDATE %s SET `last_check` = NOW() WHERE `uid` = ?", sso)
}

// probeSchema 校验两张表的必需列存在，且账号具备**读与写**所需权限。
//
// 读探测刻意用 LIMIT 1 的真实列查询而非 information_schema：
// 后者只证明「表存在」，不证明「账号能读这些列」——列级授权场景下两者结论可能不同。
//
// 写探测为什么必要：只授 SELECT 时服务能正常启动，但**每一个 mail 为空的用户**
// 扫码后回写都会失败并兜底，表现为「个别人一直进不去邮箱」，日志只有一句
// 「回写中间库邮箱失败」，运维极难定位。把必然故障提前到启动阶段 fail fast。
//
// 写探测的安全性：两条 UPDATE 都用**不可能存在的 uid** 且赋原值（`mail` = `mail`），
// 命中 0 行、不改动任何数据。MySQL 在解析阶段就做权限校验，
// 因此缺 UPDATE 权限会立即报 1142，而不会因为「0 行」而漏判。
//
// 刻意**不探测侧表 INSERT**：那需要真实插入再回滚，会在门户库留下 binlog 与锁开销，
// 代价高于收益。侧表 INSERT 权限由 docs/05 的验证 SQL 交校方自行确认。
func (s *mysqlExternalStore) probeSchema(ctx context.Context, cfg *Config) error {
	user := "`" + cfg.ExtUserTable + "`"
	sso := "`" + cfg.ExtSSOTable + "`"

	readProbes := []struct {
		what string
		sql  string
	}{
		{fmt.Sprintf("中间库 %s 表（需可读 uid/mail/status/role 四列）", cfg.ExtUserTable),
			fmt.Sprintf("SELECT `uid`, `mail`, `status`, `role` FROM %s LIMIT 1", user)},
		{fmt.Sprintf("SSO 侧表 %s（需可读 uid/sso_state 两列）", cfg.ExtSSOTable),
			fmt.Sprintf("SELECT `uid`, `sso_state` FROM %s LIMIT 1", sso)},
	}
	for _, p := range readProbes {
		rows, err := s.db.QueryContext(ctx, p.sql)
		if err != nil {
			return fmt.Errorf("%s 不可用: %w（请确认表已创建且账号已获授权）", p.what, err)
		}
		// 必须关闭 rows 归还连接；探测本身不关心数据内容。
		_ = rows.Close()
	}

	// 写探测：uid 取一个不可能存在的值，赋原值，命中 0 行不改数据。
	const probeUID = "__mailcas_startup_probe__"
	writeProbes := []struct {
		what string
		sql  string
	}{
		{fmt.Sprintf("中间库 %s 表（需可写 mail 列）", cfg.ExtUserTable),
			fmt.Sprintf("UPDATE %s SET `mail` = `mail` WHERE `uid` = ?", user)},
		{fmt.Sprintf("SSO 侧表 %s（需可写 updated_at/fail_count 列）", cfg.ExtSSOTable),
			fmt.Sprintf("UPDATE %s SET `updated_at` = `updated_at` WHERE `uid` = ?", sso)},
	}
	for _, p := range writeProbes {
		if _, err := s.db.ExecContext(ctx, p.sql, probeUID); err != nil {
			return fmt.Errorf("%s 不可用: %w（请确认账号已获 UPDATE 授权，见 docs/05-中间库接入.md）", p.what, err)
		}
	}
	return nil
}

// Lookup 查询 uid 对应的 user 行（LEFT JOIN 侧表）。行不存在返回 false。
func (s *mysqlExternalStore) Lookup(ctx context.Context, uid string) (externalUser, bool, error) {
	var (
		u        externalUser
		mail     sql.NullString // 列虽为 NOT NULL，但校方后续若改为可空也不会扫描报错
		status   sql.NullInt64
		role     sql.NullInt64
		ssoState sql.NullInt64 // LEFT JOIN 未命中时为 NULL
	)
	err := s.db.QueryRowContext(ctx, s.lookupSQL, uid).
		Scan(&u.UID, &mail, &status, &role, &ssoState)
	if err == sql.ErrNoRows {
		return externalUser{}, false, nil
	}
	if err != nil {
		return externalUser{}, false, fmt.Errorf("查询中间库失败: %w", err)
	}

	u.Mail = mail.String
	u.Status = int(status.Int64)
	u.Role = int(role.Int64)
	if ssoState.Valid {
		u.HasSSO = true
		u.SSOState = int(ssoState.Int64)
	} else {
		// 侧表无此行：校方批量导入的用户默认视为有效，不强制预建侧表行。
		u.HasSSO = false
		u.SSOState = 1
	}
	return u, true, nil
}

// WriteBackMail 仅在 mail 为空时回写。返回是否真的写入。
//
// 返回 false 不是错误：表示该行 mail 已被校方并发填上，或状态已不在白名单内。
// 调用方必须重新 Lookup 并以校方值为准，不能直接用自己的值继续。
func (s *mysqlExternalStore) WriteBackMail(ctx context.Context, uid, mail string) (bool, error) {
	res, err := s.db.ExecContext(ctx, s.writeSQL, mail, uid)
	if err != nil {
		return false, fmt.Errorf("回写中间库邮箱失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		// 驱动不支持 RowsAffected 时无法判断是否写入，保守按「已写入」处理，
		// 避免调用方误判为「校方已填」而重新读取到旧值。
		return true, nil
	}
	return n > 0, nil
}

// MarkAuthorized 在侧表登记一次成功授权。
func (s *mysqlExternalStore) MarkAuthorized(ctx context.Context, uid string) error {
	if _, err := s.db.ExecContext(ctx, s.authorizeSQL, uid); err != nil {
		return fmt.Errorf("登记授权状态失败: %w", err)
	}
	return nil
}

// RecordFailure 在侧表累加一次换登录链接失败，只写侧表，绝不触碰 user 表。
func (s *mysqlExternalStore) RecordFailure(ctx context.Context, uid string) error {
	if _, err := s.db.ExecContext(ctx, s.recordFailureSQL, uid); err != nil {
		return fmt.Errorf("记录登录失败次数失败: %w", err)
	}
	return nil
}

// MarkLoginSuccess 更新侧表 last_check。未启用跟踪时直接跳过，
// 避免每次成功登录都对校方生产库产生一次无谓写入。
func (s *mysqlExternalStore) MarkLoginSuccess(ctx context.Context, uid string) error {
	if !s.trackChecks {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, s.lastCheckSQL, uid); err != nil {
		return fmt.Errorf("更新登录检查时间失败: %w", err)
	}
	return nil
}

// Ping 供运行期探活使用。
func (s *mysqlExternalStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close 释放连接池，供优雅退出调用。
func (s *mysqlExternalStore) Close() error {
	return s.db.Close()
}

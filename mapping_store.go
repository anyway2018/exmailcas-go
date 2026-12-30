package main

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	// MySQL 驱动：本项目唯一的第三方直接依赖（纯 Go，无 cgo）。
	// 仅在 MAIL_RESOLVER=wecom_oauth（默认）时实际建立连接；
	// 已失效的 wecom（通讯录）兼容模式下不打开任何数据库连接。
	_ "github.com/go-sql-driver/mysql"
)

// mailMapping 是映射表中的一条有效记录。
type mailMapping struct {
	Mail      string    // 企业邮箱登录账号（biz_mail）
	UpdatedAt time.Time // 最近一次授权/更新时间，用于可选的映射新鲜度检查
}

// mappingStore 是「企微userid -> 企业邮箱」映射的持久化抽象。
// 当前唯一实现为 MySQL（mysqlMappingStore）；测试用内存假实现注入。
//
// 实现约定：
//   - Lookup 未命中返回 (零值, false, nil)，不得把「未命中」当错误；
//   - Upsert 必须幂等（并发授权同一 userid 不得产生重复行）；
//   - Invalidate 用状态标记失效而非物理删除，便于追溯；
//   - 任何错误信息不得回显 DSN（含数据库密码）。
type mappingStore interface {
	Lookup(ctx context.Context, userid string) (mailMapping, bool, error)
	Upsert(ctx context.Context, userid, mail string) error
	Invalidate(ctx context.Context, userid string) error
	Ping(ctx context.Context) error
	Close() error
}

// mappingTableDDL 是映射表建表语句（启动时自动执行，IF NOT EXISTS 幂等）。
//
// 相对开发说明文档 V1.0 的 5.2 节做了三处修正：
//  1. 删除 INDEX idx_userid —— userid 已有 UNIQUE 约束，重复索引只浪费写入；
//  2. 不存 name（姓名）—— 属额外个人信息，映射排查用 userid 已足够；
//  3. 增加 updated_at —— 支撑可选的映射新鲜度检查（WXWORK_MAPPING_TTL_DAYS）。
const mappingTableDDL = `CREATE TABLE IF NOT EXISTS exmail_mapping (
	id         BIGINT AUTO_INCREMENT PRIMARY KEY,
	userid     VARCHAR(64)  NOT NULL COMMENT '企微userid(=CAS账号)',
	biz_mail   VARCHAR(128) NOT NULL COMMENT '企业邮箱地址',
	auth_time  DATETIME     NOT NULL COMMENT '首次授权时间',
	updated_at DATETIME     NOT NULL COMMENT '最近更新时间',
	last_check DATETIME     NULL COMMENT '最近校验时间',
	status     TINYINT      NOT NULL DEFAULT 1 COMMENT '1有效 0失效',
	UNIQUE KEY uk_userid (userid)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='企微userid与企业邮箱映射表'`

// mysqlMappingStore 是 mappingStore 的 MySQL 实现。
// MySQL 是映射的唯一可信源（不引入 Redis 热点层：单实例部署下每次登录
// 仅一条唯一键级 SELECT，收益不足以抵掉双写一致性成本）。
type mysqlMappingStore struct {
	db *sql.DB
}

// newMySQLMappingStore 打开连接池、试连并自动建表。
// 任一步失败都返回错误，由 newServer fail fast 拒绝启动——
// 映射库是 wecom_oauth 来源层的核心依赖，带病启动只会让所有登录兜底。
//
// 错误信息不回显 DSN：其中含数据库密码，绝不能进日志。
func newMySQLMappingStore(dsn string) (*mysqlMappingStore, error) {
	return newMappingStoreWithDriver("mysql", dsn)
}

// newMappingStoreWithDriver 允许测试注入假驱动，生产路径固定 mysql。
func newMappingStoreWithDriver(driverName, dsn string) (*mysqlMappingStore, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("MySQL DSN 无效: %w", err)
	}
	// 连接池按「单校网关、登录峰值数百并发、每请求 1~2 条 SQL」的量级设置。
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("MySQL 连接失败: %w", err)
	}
	if _, err := db.ExecContext(ctx, mappingTableDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("MySQL 映射表初始化失败: %w", err)
	}
	return &mysqlMappingStore{db: db}, nil
}

// Lookup 查询有效映射（status=1）。未命中返回 false。
func (s *mysqlMappingStore) Lookup(ctx context.Context, userid string) (mailMapping, bool, error) {
	var m mailMapping
	err := s.db.QueryRowContext(ctx,
		`SELECT biz_mail, updated_at FROM exmail_mapping WHERE userid = ? AND status = 1`,
		userid).Scan(&m.Mail, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		return mailMapping{}, false, nil
	}
	if err != nil {
		return mailMapping{}, false, fmt.Errorf("查询邮箱映射失败: %w", err)
	}
	return m, true, nil
}

// Upsert 写入/更新映射。INSERT ... ON DUPLICATE KEY UPDATE 保证并发授权幂等：
// 同一 userid 并发回调只会保留一行，auth_time 保留首次授权时间不被覆盖。
func (s *mysqlMappingStore) Upsert(ctx context.Context, userid, mail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO exmail_mapping (userid, biz_mail, auth_time, updated_at, last_check, status)
		 VALUES (?, ?, NOW(), NOW(), NOW(), 1)
		 ON DUPLICATE KEY UPDATE
		   biz_mail = VALUES(biz_mail), updated_at = NOW(), last_check = NOW(), status = 1`,
		userid, mail)
	if err != nil {
		return fmt.Errorf("写入邮箱映射失败: %w", err)
	}
	return nil
}

// Invalidate 将映射标记为失效（status=0），下次登录重新走授权。
// 用标记而非删除，便于追溯「谁在何时被自愈机制判定失效」。
func (s *mysqlMappingStore) Invalidate(ctx context.Context, userid string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE exmail_mapping SET status = 0, updated_at = NOW() WHERE userid = ?`,
		userid)
	if err != nil {
		return fmt.Errorf("失效邮箱映射失败: %w", err)
	}
	return nil
}

// Ping 供运行期探活使用。
func (s *mysqlMappingStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close 释放连接池，供优雅退出调用。
func (s *mysqlMappingStore) Close() error {
	return s.db.Close()
}

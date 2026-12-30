package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

// 本文件用「假 SQL 驱动」覆盖 mysqlExternalStore 的真实 SQL 路径，
// 不依赖真实 MariaDB 实例，也不引入 sqlmock 等额外测试依赖。
//
// 为什么必须测：external_store.go 是唯一直接读写校方生产库的代码，
// SQL 拼装错误、只填空条件失效、误写 user 表，都可能污染门户数据。
// 内存替身（external_test.go）验证不了这些，只有断言真实 SQL 文本才行。

// extFakeConn 记录收到的 SQL 与参数，并按注入的数据返回行。
type extFakeConn struct {
	mu sync.Mutex

	execs   []extFakeExec
	queries []extFakeExec

	pingErr  error
	execErr  error
	queryErr error

	// skipAffected 前 N 次 Exec 不消耗 affected 队列。
	// 启动期的写权限探测会先发 2 条 UPDATE，它们不关心影响行数，
	// 若不跳过就会吃掉测试为「回写」预置的 affected 值。
	skipAffected int

	// queryResults 按调用顺序返回结果；耗尽后返回空结果集。
	queryResults []extFakeResult
	// affected 按调用顺序返回 RowsAffected；耗尽后默认 1。
	affected []int64
}

type extFakeExec struct {
	query string
	args  []driver.Value
}

type extFakeResult struct {
	cols []string
	rows [][]driver.Value
}

func (c *extFakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("未实现") }
func (c *extFakeConn) Close() error                        { return nil }
func (c *extFakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("未实现") }
func (c *extFakeConn) Ping(context.Context) error          { return c.pingErr }

func (c *extFakeConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.execs = append(c.execs, extFakeExec{query: q, args: vals})
	if c.execErr != nil {
		return nil, c.execErr
	}
	if c.skipAffected > 0 {
		c.skipAffected--
		return driver.RowsAffected(0), nil
	}
	n := int64(1)
	if len(c.affected) > 0 {
		n = c.affected[0]
		c.affected = c.affected[1:]
	}
	return driver.RowsAffected(n), nil
}

func (c *extFakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queries = append(c.queries, extFakeExec{query: q, args: vals})
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	var res extFakeResult
	if len(c.queryResults) > 0 {
		res = c.queryResults[0]
		c.queryResults = c.queryResults[1:]
	}
	return &extFakeRows{cols: res.cols, rows: res.rows}, nil
}

type extFakeRows struct {
	cols []string
	rows [][]driver.Value
	pos  int
}

func (r *extFakeRows) Columns() []string { return r.cols }
func (r *extFakeRows) Close() error      { return nil }
func (r *extFakeRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.pos])
	r.pos++
	return nil
}

// extFakeFactory 由每个测试注入自己的连接实例（测试串行执行）。
var extFakeFactory func() *extFakeConn

type extFakeDriver struct{}

func (extFakeDriver) Open(string) (driver.Conn, error) { return extFakeFactory(), nil }

func init() { sql.Register("mailcas_fake_extdb", extFakeDriver{}) }

// startupWriteProbes 是启动期写权限探测发出的 UPDATE 条数（user 表 + 侧表各 1 条）。
// 探测命中 0 行、不改数据，但会占用假驱动的 affected 队列，需在夹具里跳过。
const startupWriteProbes = 2

// newFakeExtStore 构造假存储。probeSchema 会消耗 2 次查询（user 表 + 侧表）
// 与 startupWriteProbes 次 Exec，因此 queryResults 的前两项预留给读探测。
func newFakeExtStore(t *testing.T, conn *extFakeConn, extra ...extFakeResult) *mysqlExternalStore {
	t.Helper()
	extFakeFactory = func() *extFakeConn { return conn }
	// 探测查询不关心结果，给空结果集即可
	conn.queryResults = append([]extFakeResult{{}, {}}, extra...)
	conn.skipAffected = startupWriteProbes
	s, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1},
	})
	if err != nil {
		t.Fatalf("初始化假存储失败: %v", err)
	}
	return s
}

// lookupCols 是 Lookup 的期望列顺序。
var lookupCols = []string{"uid", "mail", "status", "role", "sso_state"}

// ----------------------------------------------------------------------------
// 启动探测：不执行任何 DDL
// ----------------------------------------------------------------------------

// TestExtStoreProbeWritePermFailsFast 验证只授 SELECT（缺 UPDATE）时拒绝启动。
//
// 为什么必须探测：缺写权限时服务能正常启动，但**每一个 mail 为空的用户**扫码后
// 回写都会失败并兜底，表现为「个别人一直进不去邮箱」，日志只有一句
// 「回写中间库邮箱失败」，运维极难定位。
func TestExtStoreProbeWritePermFailsFast(t *testing.T) {
	extFakeFactory = func() *extFakeConn {
		return &extFakeConn{
			// 读探测通过、写探测报 1142（与 MySQL 缺 UPDATE 权限的真实表现一致）
			execErr: errors.New("Error 1142: UPDATE command denied to user 'mailcas'@'10.0.0.8' for table 'user'"),
		}
	}
	_, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1},
	})
	if err == nil {
		t.Fatal("缺 UPDATE 权限应拒绝启动（fail fast）")
	}
	if !strings.Contains(err.Error(), "UPDATE") {
		t.Fatalf("错误信息应指明是写权限问题，实际: %v", err)
	}
}

// TestExtStoreProbeNeverMutatesData 验证写权限探测**绝不改动任何数据**：
// 两条 UPDATE 都用不可能存在的 uid 且赋原值，命中 0 行。
func TestExtStoreProbeNeverMutatesData(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	if len(conn.execs) != startupWriteProbes {
		t.Fatalf("启动探测应恰好发出 %d 条写探测，实际 %d", startupWriteProbes, len(conn.execs))
	}
	for _, e := range conn.execs {
		upper := strings.ToUpper(e.query)
		if !strings.HasPrefix(upper, "UPDATE") {
			t.Fatalf("写探测只能是 UPDATE（不得 INSERT/DELETE）: %s", e.query)
		}
		// 必须赋原值：SET x = x，不产生任何实际改动
		if !strings.Contains(e.query, "= `mail`") && !strings.Contains(e.query, "= `updated_at`") {
			t.Fatalf("写探测必须赋原值（不得写入新数据）: %s", e.query)
		}
		// uid 必须是探测专用值，绝不能是真实学工号
		if len(e.args) != 1 || e.args[0] != "__mailcas_startup_probe__" {
			t.Fatalf("写探测必须用专用占位 uid，实际: %v", e.args)
		}
	}
}

// TestExtStoreNeverRunsDDL 验证外部库模式**绝不执行任何 DDL**。
// 校方表由门户维护，程序建表/改表会污染生产库，且账号通常也没有该权限。
func TestExtStoreNeverRunsDDL(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	for _, e := range conn.execs {
		upper := strings.ToUpper(e.query)
		for _, kw := range []string{"CREATE", "ALTER", "DROP", "TRUNCATE", "INSERT INTO `USER`"} {
			if strings.Contains(upper, kw) {
				t.Fatalf("外部库模式不得执行 DDL 或向 user 表插入，检测到: %s", e.query)
			}
		}
	}
}

// TestExtStoreProbeFailsFast 验证表/列不可用时拒绝启动，
// 而不是让「每次登录都失败并兜底」而日志只有一句查询失败。
func TestExtStoreProbeFailsFast(t *testing.T) {
	extFakeFactory = func() *extFakeConn {
		return &extFakeConn{queryErr: errors.New("Error 1146: Table 'portal8.exmail_sso' doesn't exist")}
	}
	_, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1},
	})
	if err == nil {
		t.Fatal("侧表缺失应拒绝启动（fail fast）")
	}
	if !strings.Contains(err.Error(), "exmail_sso") {
		t.Fatalf("错误信息应指明是哪张表不可用，实际: %v", err)
	}
}

// TestExtStorePingFailsFast 验证连不上库时拒绝启动。
func TestExtStorePingFailsFast(t *testing.T) {
	extFakeFactory = func() *extFakeConn {
		return &extFakeConn{pingErr: errors.New("dial tcp: connection refused")}
	}
	if _, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1},
	}); err == nil {
		t.Fatal("连接失败应拒绝启动")
	}
}

// ----------------------------------------------------------------------------
// Lookup：SQL 形态与三态语义
// ----------------------------------------------------------------------------

// TestExtLookupSQLShape 验证 Lookup 的 SQL 只读必需列、用 LEFT JOIN、不含敏感列。
func TestExtLookupSQLShape(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn, extFakeResult{
		cols: lookupCols,
		rows: [][]driver.Value{{"24548", "shi@nfu.edu.cn", int64(1), int64(2), int64(1)}},
	})
	defer s.Close()

	if _, _, err := s.Lookup(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	q := conn.queries[len(conn.queries)-1].query

	// 必须 LEFT JOIN：校方批量导入的用户在侧表没有行
	if !strings.Contains(q, "LEFT JOIN") {
		t.Fatalf("必须用 LEFT JOIN（侧表可能无此行），实际: %s", q)
	}
	// 必须回引号包裹 user（MySQL 保留字）
	if !strings.Contains(q, "`user`") || !strings.Contains(q, "`exmail_sso`") {
		t.Fatalf("表名必须反引号包裹，实际: %s", q)
	}
	// 绝不能 SELECT *（会读出 id_card/phone 等敏感列，且列级授权下会直接报错）
	if strings.Contains(q, "SELECT *") || strings.Contains(q, "SELECT u.*") {
		t.Fatalf("不得使用 SELECT *（会触碰敏感列），实际: %s", q)
	}
	for _, sensitive := range []string{"id_card", "phone", "name"} {
		if strings.Contains(q, sensitive) {
			t.Fatalf("SQL 不得触碰敏感列 %s，实际: %s", sensitive, q)
		}
	}
	// uid 必须走占位符
	if !strings.Contains(q, "WHERE u.`uid` = ?") || len(conn.queries[len(conn.queries)-1].args) != 1 {
		t.Fatalf("uid 必须走占位符，实际: %s args=%v", q, conn.queries[len(conn.queries)-1].args)
	}
}

// TestExtLookupHit 验证命中时各字段正确解析。
func TestExtLookupHit(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn, extFakeResult{
		cols: lookupCols,
		rows: [][]driver.Value{{"24548", "shi@nfu.edu.cn", int64(1), int64(2), int64(1)}},
	})
	defer s.Close()

	u, ok, err := s.Lookup(context.Background(), "24548")
	if err != nil || !ok {
		t.Fatalf("应命中: ok=%v err=%v", ok, err)
	}
	if u.UID != "24548" || u.Mail != "shi@nfu.edu.cn" || u.Status != 1 || u.Role != 2 {
		t.Fatalf("字段解析不符: %+v", u)
	}
	if !u.HasSSO || u.SSOState != 1 {
		t.Fatalf("侧表有行时应 HasSSO=true sso_state=1: %+v", u)
	}
}

// TestExtLookupMiss 验证行不存在返回 (零值, false, nil)，不当作错误。
func TestExtLookupMiss(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn, extFakeResult{cols: lookupCols}) // 无行
	defer s.Close()

	u, ok, err := s.Lookup(context.Background(), "nobody")
	if err != nil {
		t.Fatalf("未命中不得返回错误: %v", err)
	}
	if ok {
		t.Fatalf("未命中应 ok=false: %+v", u)
	}
}

// TestExtLookupSideTableAbsent 验证侧表无此行（sso_state 为 NULL）时按「有效」处理，
// 不强制校方为全员预建侧表行。
func TestExtLookupSideTableAbsent(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn, extFakeResult{
		cols: lookupCols,
		rows: [][]driver.Value{{"24548", "shi@nfu.edu.cn", int64(1), int64(2), nil}},
	})
	defer s.Close()

	u, ok, err := s.Lookup(context.Background(), "24548")
	if err != nil || !ok {
		t.Fatalf("应命中: ok=%v err=%v", ok, err)
	}
	if u.HasSSO {
		t.Fatalf("sso_state 为 NULL 时 HasSSO 应为 false: %+v", u)
	}
	if u.SSOState != 1 {
		t.Fatalf("侧表无行应按有效（1）处理，实际 %d", u.SSOState)
	}
}

// TestExtLookupSideStateZero 验证侧表标记失效被正确读出。
func TestExtLookupSideStateZero(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn, extFakeResult{
		cols: lookupCols,
		rows: [][]driver.Value{{"24548", "shi@nfu.edu.cn", int64(1), int64(2), int64(0)}},
	})
	defer s.Close()

	u, _, err := s.Lookup(context.Background(), "24548")
	if err != nil {
		t.Fatal(err)
	}
	if !u.HasSSO || u.SSOState != 0 {
		t.Fatalf("应读出 sso_state=0: %+v", u)
	}
}

// TestExtLookupErrorWrapped 验证查询失败被包装且不回显 DSN。
func TestExtLookupErrorWrapped(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()
	conn.queryErr = errors.New("连接断开")

	_, _, err := s.Lookup(context.Background(), "24548")
	if err == nil || !strings.Contains(err.Error(), "查询中间库失败") {
		t.Fatalf("应包装为可读错误: %v", err)
	}
	if strings.Contains(err.Error(), "fake-dsn") {
		t.Fatalf("错误信息泄露了 DSN: %v", err)
	}
}

// ----------------------------------------------------------------------------
// WriteBackMail：只填空，绝不覆盖、绝不插入
// ----------------------------------------------------------------------------

// TestExtWriteBackOnlyFillsEmpty 验证回写 SQL 的三个必要条件齐全。
func TestExtWriteBackOnlyFillsEmpty(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	if _, err := s.WriteBackMail(context.Background(), "24548", "shi@nfu.edu.cn"); err != nil {
		t.Fatal(err)
	}
	e := conn.execs[len(conn.execs)-1]

	// ① 必须是 UPDATE，绝不能是 INSERT（uid 行由门户维护）
	upper := strings.ToUpper(e.query)
	if !strings.HasPrefix(upper, "UPDATE") {
		t.Fatalf("回写必须是 UPDATE，不得 INSERT，实际: %s", e.query)
	}
	if strings.Contains(upper, "INSERT") || strings.Contains(upper, "REPLACE") {
		t.Fatalf("回写绝不得插入新行: %s", e.query)
	}
	// ② 只填空：必须带 TRIM(mail) = ''（用 TRIM 而非等号，兼容纯空白值）
	if !strings.Contains(e.query, "TRIM(`mail`) = ''") {
		t.Fatalf("必须只在 mail 为空时写入（且用 TRIM 兼容空白值），实际: %s", e.query)
	}
	// ③ 状态白名单
	if !strings.Contains(e.query, "`status` IN (1)") {
		t.Fatalf("必须限定状态白名单，实际: %s", e.query)
	}
	// ④ 只写 mail 一列，绝不触碰 status / updated_at 等门户列
	if strings.Contains(e.query, "`status` =") || strings.Contains(e.query, "`updated_at`") {
		t.Fatalf("回写只能改 mail 列，不得改其他列: %s", e.query)
	}
	// ⑤ 参数顺序：mail 在前，uid 在后
	if len(e.args) != 2 || e.args[0] != "shi@nfu.edu.cn" || e.args[1] != "24548" {
		t.Fatalf("参数顺序不符: %v", e.args)
	}
}

// TestExtWriteBackNotOverwritten 验证校方已填时（RowsAffected=0）返回 false 而非错误。
func TestExtWriteBackNotOverwritten(t *testing.T) {
	conn := &extFakeConn{affected: []int64{0}}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	written, err := s.WriteBackMail(context.Background(), "24548", "shi@nfu.edu.cn")
	if err != nil {
		t.Fatalf("校方已填不应是错误: %v", err)
	}
	if written {
		t.Fatal("RowsAffected=0 时应返回 false（未写入）")
	}
}

// TestExtWriteBackMultipleStatuses 验证多状态白名单正确拼进 SQL。
func TestExtWriteBackMultipleStatuses(t *testing.T) {
	conn := &extFakeConn{}
	extFakeFactory = func() *extFakeConn { return conn }
	conn.queryResults = []extFakeResult{{}, {}}
	conn.skipAffected = startupWriteProbes
	s, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1, 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.WriteBackMail(context.Background(), "24548", "shi@nfu.edu.cn"); err != nil {
		t.Fatal(err)
	}
	// 取最后一条：前 startupWriteProbes 条是启动期写权限探测。
	e := conn.execs[len(conn.execs)-1]
	if !strings.Contains(e.query, "`status` IN (1,4)") {
		t.Fatalf("多状态白名单拼装不符: %s", e.query)
	}
}

// TestExtWriteBackErrorWrapped 验证回写失败被包装。
func TestExtWriteBackErrorWrapped(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()
	conn.execErr = errors.New("磁盘满")

	if _, err := s.WriteBackMail(context.Background(), "u", "m@x.com"); err == nil ||
		!strings.Contains(err.Error(), "回写中间库邮箱失败") {
		t.Fatalf("应包装为可读错误: %v", err)
	}
}

// ----------------------------------------------------------------------------
// 侧表：自愈只写侧表，绝不动 user 表
// ----------------------------------------------------------------------------

// TestExtRecordFailureNeverInvalidates 验证记录失败只写侧表、只累加 fail_count，
// **绝不把 sso_state 置 0**——本模式置失效会形成「每次登录都扫码且必然失败」的死循环。
func TestExtRecordFailureNeverInvalidates(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	if err := s.RecordFailure(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	e := conn.execs[len(conn.execs)-1]

	if !strings.Contains(e.query, "`exmail_sso`") {
		t.Fatalf("记录失败必须写侧表: %s", e.query)
	}
	if strings.Contains(e.query, "`user`") {
		t.Fatalf("绝不得触碰 user 表: %s", e.query)
	}
	// 核心断言：UPDATE 分支不得改 sso_state，插入分支也不得写 0。
	if strings.Contains(e.query, "`sso_state` = 0") {
		t.Fatalf("本模式绝不得置 sso_state=0（会导致死循环重扫）: %s", e.query)
	}
	if !strings.Contains(e.query, "ON DUPLICATE KEY UPDATE") {
		t.Fatalf("必须用 upsert（侧表可能无此行）: %s", e.query)
	}
	if !strings.Contains(e.query, "`fail_count` = `fail_count` + 1") {
		t.Fatalf("应累加失败计数供运维排查: %s", e.query)
	}
	// 插入新行时 sso_state 必须是 1（有效），否则新用户会被无意义地推去扫码。
	if !strings.Contains(e.query, "VALUES (?, 1,") {
		t.Fatalf("插入侧表行时 sso_state 必须为 1（有效）: %s", e.query)
	}
}

// TestExtMarkAuthorizedUpsert 验证授权成功登记用 upsert 且只写侧表。
func TestExtMarkAuthorizedUpsert(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	if err := s.MarkAuthorized(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	e := conn.execs[len(conn.execs)-1]

	if !strings.Contains(e.query, "`exmail_sso`") || strings.Contains(e.query, "`user`") {
		t.Fatalf("授权登记只能写侧表: %s", e.query)
	}
	if !strings.Contains(e.query, "ON DUPLICATE KEY UPDATE") {
		t.Fatalf("必须用 upsert: %s", e.query)
	}
	if !strings.Contains(e.query, "`sso_state` = 1") || !strings.Contains(e.query, "`fail_count` = 0") {
		t.Fatalf("应置有效并清零失败计数: %s", e.query)
	}
}

// TestExtMarkLoginSuccessDisabledByDefault 验证默认不写 last_check，
// 避免每次成功登录都对校方生产库产生一次无谓写入。
func TestExtMarkLoginSuccessDisabledByDefault(t *testing.T) {
	conn := &extFakeConn{}
	s := newFakeExtStore(t, conn)
	defer s.Close()

	before := len(conn.execs)
	if err := s.MarkLoginSuccess(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	if len(conn.execs) != before {
		t.Fatalf("未启用跟踪时不得写库，实际新增 %d 条 SQL", len(conn.execs)-before)
	}
}

// TestExtMarkLoginSuccessWhenEnabled 验证启用后确实更新 last_check。
func TestExtMarkLoginSuccessWhenEnabled(t *testing.T) {
	conn := &extFakeConn{}
	extFakeFactory = func() *extFakeConn { return conn }
	conn.queryResults = []extFakeResult{{}, {}}
	conn.skipAffected = startupWriteProbes
	s, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "user",
		ExtSSOTable:        "exmail_sso",
		ExtAllowedStatuses: []int{1},
		ExtTrackLastCheck:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.MarkLoginSuccess(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	e := conn.execs[len(conn.execs)-1]
	if !strings.Contains(e.query, "`last_check` = NOW()") || !strings.Contains(e.query, "`exmail_sso`") {
		t.Fatalf("应更新侧表 last_check: %s", e.query)
	}
	if strings.Contains(e.query, "`user`") {
		t.Fatalf("不得触碰 user 表: %s", e.query)
	}
}

// ----------------------------------------------------------------------------
// 表名隔离：侧表名与 user 表名不同时 SQL 正确拼装
// ----------------------------------------------------------------------------

// TestExtCustomTableNames 验证自定义表名正确拼装且被反引号包裹。
func TestExtCustomTableNames(t *testing.T) {
	conn := &extFakeConn{}
	extFakeFactory = func() *extFakeConn { return conn }
	conn.queryResults = []extFakeResult{{}, {}}
	conn.skipAffected = startupWriteProbes
	s, err := newExternalStoreWithDriver("mailcas_fake_extdb", &Config{
		ExtDBDSN:           "fake-dsn",
		ExtUserTable:       "portal_user",
		ExtSSOTable:        "sso_state_tbl",
		ExtAllowedStatuses: []int{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, _, err := s.Lookup(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	q := conn.queries[len(conn.queries)-1].query
	if !strings.Contains(q, "`portal_user`") || !strings.Contains(q, "`sso_state_tbl`") {
		t.Fatalf("自定义表名拼装不符: %s", q)
	}
	if strings.Contains(q, "`user`") || strings.Contains(q, "`exmail_sso`") {
		t.Fatalf("不应残留默认表名: %s", q)
	}
}

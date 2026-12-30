package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// 本文件用「假 SQL 驱动」覆盖 mysqlMappingStore 的真实 SQL 路径，
// 不依赖真实 MySQL 实例，也不引入 sqlmock 等额外测试依赖。
// 假驱动记录收到的 SQL 与参数，并按注入的数据返回行。

type fakeSQLConn struct {
	execs     []fakeExec
	queries   []fakeExec
	pingErr   error
	execErr   error
	queryErr  error
	rowCols   []string
	rowValues [][]driver.Value
}

type fakeExec struct {
	query string
	args  []driver.Value
}

func (c *fakeSQLConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("未实现") }
func (c *fakeSQLConn) Close() error                        { return nil }
func (c *fakeSQLConn) Begin() (driver.Tx, error)           { return nil, errors.New("未实现") }

func (c *fakeSQLConn) Ping(context.Context) error { return c.pingErr }

func (c *fakeSQLConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.execs = append(c.execs, fakeExec{query: q, args: vals})
	if c.execErr != nil {
		return nil, c.execErr
	}
	return driver.RowsAffected(1), nil
}

func (c *fakeSQLConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.queries = append(c.queries, fakeExec{query: q, args: vals})
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	return &fakeSQLRows{cols: c.rowCols, rows: c.rowValues}, nil
}

type fakeSQLRows struct {
	cols []string
	rows [][]driver.Value
	pos  int
}

func (r *fakeSQLRows) Columns() []string { return r.cols }
func (r *fakeSQLRows) Close() error      { return nil }
func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.pos])
	r.pos++
	return nil
}

// fakeConnFactory 由每个测试注入自己的连接实例（测试串行执行，无并发竞争）。
var fakeConnFactory func() *fakeSQLConn

type fakeSQLDriver struct{}

func (fakeSQLDriver) Open(string) (driver.Conn, error) { return fakeConnFactory(), nil }

func init() { sql.Register("mailcas_fake_mysql", fakeSQLDriver{}) }

func newFakeStore(t *testing.T, conn *fakeSQLConn) *mysqlMappingStore {
	t.Helper()
	fakeConnFactory = func() *fakeSQLConn { return conn }
	s, err := newMappingStoreWithDriver("mailcas_fake_mysql", "fake-dsn")
	if err != nil {
		t.Fatalf("初始化假存储失败: %v", err)
	}
	return s
}

func TestMySQLStoreInitCreatesTable(t *testing.T) {
	conn := &fakeSQLConn{}
	s := newFakeStore(t, conn)
	defer s.Close()

	if len(conn.execs) != 1 || !strings.Contains(conn.execs[0].query, "CREATE TABLE IF NOT EXISTS exmail_mapping") {
		t.Fatalf("启动应自动建表: %+v", conn.execs)
	}
	ddl := conn.execs[0].query
	if !strings.Contains(ddl, "UNIQUE KEY uk_userid") {
		t.Fatalf("userid 应有唯一约束: %s", ddl)
	}
	if strings.Contains(ddl, "INDEX idx_userid") {
		t.Fatalf("不应保留与 UNIQUE 重复的 idx_userid 索引")
	}
	if strings.Contains(ddl, "name ") {
		t.Fatalf("不应存储姓名（额外个人信息）")
	}
}

func TestMySQLStoreInitPingFail(t *testing.T) {
	fakeConnFactory = func() *fakeSQLConn { return &fakeSQLConn{pingErr: errors.New("连接拒绝")} }
	if _, err := newMappingStoreWithDriver("mailcas_fake_mysql", "fake-dsn"); err == nil {
		t.Fatal("Ping 失败应拒绝启动（fail fast）")
	}
}

func TestMySQLStoreLookupHitAndMiss(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	conn := &fakeSQLConn{
		rowCols:   []string{"biz_mail", "updated_at"},
		rowValues: [][]driver.Value{{"shi@example.edu.cn", now}},
	}
	s := newFakeStore(t, conn)
	defer s.Close()

	m, ok, err := s.Lookup(context.Background(), "24548")
	if err != nil || !ok || m.Mail != "shi@example.edu.cn" || !m.UpdatedAt.Equal(now) {
		t.Fatalf("命中不符: %+v ok=%v err=%v", m, ok, err)
	}
	q := conn.queries[len(conn.queries)-1]
	if !strings.Contains(q.query, "status = 1") || len(q.args) != 1 || q.args[0] != "24548" {
		t.Fatalf("Lookup SQL/参数不符: %+v", q)
	}

	// 未命中：返回 false 而非错误
	conn.rowValues = nil
	_, ok, err = s.Lookup(context.Background(), "nobody")
	if err != nil || ok {
		t.Fatalf("未命中应 (false, nil)，实际 ok=%v err=%v", ok, err)
	}
}

func TestMySQLStoreUpsertIdempotent(t *testing.T) {
	conn := &fakeSQLConn{}
	s := newFakeStore(t, conn)
	defer s.Close()

	if err := s.Upsert(context.Background(), "24548", "shi@example.edu.cn"); err != nil {
		t.Fatal(err)
	}
	q := conn.execs[len(conn.execs)-1]
	if !strings.Contains(q.query, "ON DUPLICATE KEY UPDATE") {
		t.Fatalf("Upsert 必须幂等（ON DUPLICATE KEY UPDATE）: %s", q.query)
	}
	if len(q.args) != 2 || q.args[0] != "24548" || q.args[1] != "shi@example.edu.cn" {
		t.Fatalf("Upsert 参数不符: %+v", q.args)
	}
	if !strings.Contains(q.query, "status = 1") {
		t.Fatalf("重新授权应把失效映射恢复为有效: %s", q.query)
	}
}

func TestMySQLStoreInvalidateMarksStatus(t *testing.T) {
	conn := &fakeSQLConn{}
	s := newFakeStore(t, conn)
	defer s.Close()

	if err := s.Invalidate(context.Background(), "24548"); err != nil {
		t.Fatal(err)
	}
	q := conn.execs[len(conn.execs)-1]
	if !strings.Contains(q.query, "UPDATE exmail_mapping SET status = 0") {
		t.Fatalf("失效应标记 status=0 而非物理删除: %s", q.query)
	}
	if strings.Contains(strings.ToUpper(q.query), "DELETE") {
		t.Fatalf("不得使用 DELETE: %s", q.query)
	}
}

func TestMySQLStoreErrorsWrapped(t *testing.T) {
	conn := &fakeSQLConn{}
	s := newFakeStore(t, conn)
	defer s.Close()
	// 初始化（建表）成功后再注入故障，模拟运行期数据库异常
	conn.execErr = errors.New("磁盘满")
	conn.queryErr = errors.New("连接断开")

	if err := s.Upsert(context.Background(), "u", "m@x.com"); err == nil || !strings.Contains(err.Error(), "写入邮箱映射失败") {
		t.Fatalf("Upsert 错误应包装: %v", err)
	}
	if _, _, err := s.Lookup(context.Background(), "u"); err == nil || !strings.Contains(err.Error(), "查询邮箱映射失败") {
		t.Fatalf("Lookup 错误应包装: %v", err)
	}
	if err := s.Invalidate(context.Background(), "u"); err == nil {
		t.Fatal("Invalidate 错误应返回")
	}
}

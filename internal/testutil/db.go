package testutil

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

var testSchemaSeq atomic.Int64

// MigrateOneForTest 在测试连接上按与生产一致的事务与校验和口径执行单条 SQL 迁移。
func MigrateOneForTest(ctx context.Context, conn *pgxpool.Conn, name, sqlText string) error {
	return platform.MigrateOne(ctx, conn, name, sqlText)
}

// NewTestPool 给每个集成测试建一个独立 schema 并跑完迁移，用完删掉。
// 没设 TEST_DATABASE_URL 就跳过：默认 go test 不碰数据库。
func NewTestPool(t *testing.T, migrationFS fs.FS) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL 未设置，跳过数据库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	schema := fmt.Sprintf("test_%d_%d", os.Getpid(), testSchemaSeq.Add(1))
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接 TEST_DATABASE_URL 失败: %v", err)
	}
	if _, err := admin.Exec(ctx, `create schema `+pgx.Identifier{schema}.Sanitize()); err != nil {
		admin.Close()
		t.Fatalf("建测试 schema 失败: %v", err)
	}
	admin.Close()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("解析 TEST_DATABASE_URL 失败: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("连接测试 schema 失败: %v", err)
	}
	if err := platform.Migrate(ctx, pool, migrationFS); err != nil {
		pool.Close()
		t.Fatalf("测试 schema 迁移失败: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if a, err := pgxpool.New(cctx, dsn); err == nil {
			a.Exec(cctx, `drop schema if exists `+pgx.Identifier{schema}.Sanitize()+` cascade`)
			a.Close()
		}
	})
	return pool
}

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 真实 ParadeDB 回归：只接受显式 test 管理库，并在独立可丢弃库运行。
// CI 必须提供 DSN；普通单元测试未配置时跳过，不连接业务数据库。
func TestParadeDBGeneratedQuestionExclusion(t *testing.T) {
	dsn := os.Getenv("WEKNORA_RETRIEVER_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated ParadeDB test database")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.Contains(t, strings.ToLower(cfg.Database), "test", "refuse non-test admin database")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	random := make([]byte, 8)
	_, err = rand.Read(random)
	require.NoError(t, err)
	name := "weknora_retrieval_test_" + hex.EncodeToString(random)
	quoted := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+quoted+" TEMPLATE template0")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, e := admin.Exec(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)")
		if e != nil {
			t.Errorf("drop isolated test database: %v", e)
		}
	})
	cfg.Database = name
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(ctx, `CREATE EXTENSION vector; CREATE EXTENSION pg_search;
      CREATE TABLE embeddings (
        id bigint PRIMARY KEY, content text, source_id text, source_type integer,
        chunk_id text, knowledge_id text, knowledge_base_id text, tag_id text, is_enabled boolean
      );
      INSERT INTO embeddings VALUES
        (1,'检验流程','c-1-q',0,'c-1','doc','kb-off','',true),
        (2,'检验流程','c-2',0,'c-2','doc','kb-off','',true),
        (3,'检验流程','c-3-q',0,'c-3','doc','kb-on','',true),
        (4,'检验流程','c-4',0,'c-4','doc','kb-outside','',true),
        (5,'检验流程','c-5-q',1,'c-5','doc','kb-off','',true),
        (6,'检验流程',NULL,0,NULL,'doc','kb-off','',true),
        (7,'检验流程','ordinary',0,'','doc','kb-off','',NULL),
        (8,'检验流程','c-8',0,'c-8','doc','kb-off','',false),
        (9,'检验流程','c-9-q',0,'c-9','doc','kb-off-two','',true),
        (10,'检验流程','c-10',0,'c-10','doc','kb-off-two','',true);
      CREATE INDEX embeddings_search_idx ON embeddings USING bm25
        (id, knowledge_base_id, content, knowledge_id, chunk_id)
        WITH (key_field='id', text_fields='{"content":{"tokenizer":{"type":"chinese_lindera"}}}');`)
	require.NoError(t, err)
	dbConn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = dbConn.Close() })
	var actualDatabase string
	require.NoError(t, dbConn.QueryRowContext(ctx, "select current_database()").Scan(&actualDatabase))
	require.Equal(t, name, actualDatabase)
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: dbConn}), &gorm.Config{})
	require.NoError(t, err)
	repo := NewPostgresRetrieveEngineRepository(gdb).(*pgRepository)
	results, err := repo.KeywordsRetrieve(ctx, types.RetrieveParams{
		Query: "检验", TopK: 20, KnowledgeBaseIDs: []string{"kb-off", "kb-off-two", "kb-on"},
		ExcludeGeneratedQuestionKBIDs: []string{"kb-off", "kb-off-two"},
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	chunks := make([]string, 0, len(results[0].Results))
	for _, result := range results[0].Results {
		chunks = append(chunks, result.ChunkID)
		require.Greater(t, result.Score, 0.0)
	}
	// 排除只作用于关闭生成问题的库；保留普通分块/其它来源/空chunk，
	// 不放回停用行、越界库或原谓词为 UNKNOWN 的行。
	require.ElementsMatch(t, []string{"c-2", "c-3", "c-5", "", "c-10"}, chunks)
}

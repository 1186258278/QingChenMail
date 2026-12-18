package database

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openTestDB(t testing.TB, withPerfIndexes bool) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	ConfigureSQLite(db)
	if err := db.AutoMigrate(AllModels()...); err != nil {
		t.Fatalf("automigrate failed: %v", err)
	}
	if withPerfIndexes {
		if err := EnsurePerformanceIndexes(db); err != nil {
			t.Fatalf("ensure performance indexes failed: %v", err)
		}
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func explainPlan(t testing.TB, db *gorm.DB, query string, args ...interface{}) string {
	t.Helper()
	type planRow struct {
		ID      int
		Parent  int
		NotUsed int
		Detail  string
	}
	var rows []planRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error; err != nil {
		t.Fatalf("explain query plan failed for %q: %v", query, err)
	}
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, r.Detail)
	}
	return strings.Join(parts, " | ")
}

func seedHistoricalQueueRows(t testing.TB, db *gorm.DB, total int) {
	t.Helper()
	completed := total * 96 / 100
	sql := fmt.Sprintf(`
WITH RECURSIVE cnt(x) AS (
	SELECT 1 UNION ALL SELECT x + 1 FROM cnt WHERE x < %d
)
INSERT INTO email_queues (created_at, updated_at, "from", "to", subject, body, status, retries, next_retry, campaign_id)
SELECT '2026-01-01 00:00:00', '2026-01-01 00:00:00', 'noreply@example.com', 'user@example.com', 'sub', 'body',
	CASE WHEN x <= %d THEN 'completed' ELSE 'dead' END,
	CASE WHEN x <= %d THEN 0 ELSE 3 END,
	'2026-01-01 00:00:00', 0
FROM cnt;`, total, completed, completed)
	if err := db.Exec(sql).Error; err != nil {
		t.Fatalf("seed %d queue rows failed: %v", total, err)
	}
}

func TestEnsurePerformanceIndexes_QueryPlansWithoutAnalyze(t *testing.T) {
	// 故意不执行 ANALYZE，验证仅靠部分索引即可在结构上免疫 sqlite_stat1 缺失/过期
	db := openTestDB(t, true)
	seedHistoricalQueueRows(t, db, 20000)

	now := time.Now()
	cases := []struct {
		name      string
		query     string
		args      []interface{}
		wantIndex string
		forbid    string
	}{
		{
			name:      "queue pending poll",
			query:     "SELECT * FROM email_queues WHERE status = 'pending' AND deleted_at IS NULL ORDER BY id ASC LIMIT 5",
			wantIndex: "idx_email_queues_pending_active",
			forbid:    "SCAN email_queues",
		},
		{
			name:      "queue failed retry poll",
			query:     "SELECT * FROM email_queues WHERE status = 'failed' AND retries < ? AND next_retry <= ? AND deleted_at IS NULL ORDER BY next_retry ASC, id ASC LIMIT 5",
			args:      []interface{}{3, now},
			wantIndex: "idx_email_queues_failed_retryable",
			forbid:    "SCAN email_queues",
		},
		{
			name:      "queue next retry peek",
			query:     "SELECT next_retry FROM email_queues WHERE status = 'failed' AND retries < ? AND deleted_at IS NULL ORDER BY next_retry ASC, id ASC LIMIT 1",
			args:      []interface{}{3},
			wantIndex: "idx_email_queues_failed_retryable",
			forbid:    "SCAN email_queues",
		},
		{
			name:      "queue campaign active completion check",
			query:     "SELECT id FROM email_queues WHERE campaign_id = ? AND status IN ('pending', 'processing', 'failed') AND (status != 'failed' OR retries < ?) AND deleted_at IS NULL LIMIT 1",
			args:      []interface{}{42, 3},
			wantIndex: "idx_email_queues_campaign_active",
			forbid:    "SCAN email_queues",
		},
		{
			name:      "queue startup processing recovery",
			query:     "SELECT id FROM email_queues WHERE status = 'processing' AND deleted_at IS NULL",
			wantIndex: "idx_email_queues_processing_active",
			forbid:    "SCAN email_queues",
		},
		{
			name:      "paused campaigns lookup",
			query:     "SELECT id FROM campaigns WHERE status = 'paused' AND deleted_at IS NULL",
			wantIndex: "idx_campaigns_paused_active",
			forbid:    "SCAN campaigns",
		},
		{
			name:      "scheduled campaigns lookup",
			query:     "SELECT * FROM campaigns WHERE status = 'scheduled' AND scheduled_at <= ? AND deleted_at IS NULL",
			args:      []interface{}{now},
			wantIndex: "idx_campaigns_scheduled_active",
			forbid:    "SCAN campaigns",
		},
		{
			name:      "email logs status group count",
			query:     "SELECT status, COUNT(*) FROM email_logs WHERE deleted_at IS NULL GROUP BY status",
			wantIndex: "idx_email_logs_deleted_status",
			forbid:    "SCAN email_logs",
		},
		{
			name:      "email logs latest sent time",
			query:     "SELECT created_at FROM email_logs WHERE deleted_at IS NULL ORDER BY created_at DESC LIMIT 1",
			wantIndex: "idx_email_logs_deleted_created",
			forbid:    "SCAN email_logs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(t, db, tc.query, tc.args...)
			t.Logf("plan: %s", plan)
			if !strings.Contains(plan, tc.wantIndex) {
				t.Errorf("expected query plan to use %q, got: %s", tc.wantIndex, plan)
			}
			if tc.forbid != "" && strings.Contains(plan, tc.forbid) {
				t.Errorf("query plan must not contain %q, got: %s", tc.forbid, plan)
			}
			if strings.Contains(plan, "USE TEMP B-TREE") {
				t.Errorf("query plan should not require temp B-tree sort, got: %s", plan)
			}
		})
	}
}

func TestGetStats_Accuracy(t *testing.T) {
	oldDB := DB
	DB = openTestDB(t, true)
	t.Cleanup(func() { DB = oldDB })

	now := time.Now()
	yesterday := now.Add(-36 * time.Hour)

	logs := []EmailLog{
		{CreatedAt: yesterday, Recipient: "a@example.com", Subject: "old ok", Status: "success"},
		{CreatedAt: now.Add(-10 * time.Minute), Recipient: "b@example.com", Subject: "today ok", Status: "success"},
		{CreatedAt: now.Add(-2 * time.Minute), Recipient: "c@example.com", Subject: "today fail", Status: "failed"},
	}
	if err := DB.Create(&logs).Error; err != nil {
		t.Fatalf("seed email logs failed: %v", err)
	}
	// 插入并软删除一条记录，验证统计不包含已软删除数据
	deletedLog := EmailLog{CreatedAt: now, Recipient: "d@example.com", Subject: "deleted", Status: "success"}
	if err := DB.Create(&deletedLog).Error; err != nil {
		t.Fatalf("create deleted log failed: %v", err)
	}
	if err := DB.Delete(&deletedLog).Error; err != nil {
		t.Fatalf("soft delete log failed: %v", err)
	}

	stats, err := GetStats()
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	if stats.TotalSent != 3 {
		t.Errorf("TotalSent = %d, want 3", stats.TotalSent)
	}
	if stats.SuccessCount != 2 {
		t.Errorf("SuccessCount = %d, want 2", stats.SuccessCount)
	}
	if stats.FailureCount != 1 {
		t.Errorf("FailureCount = %d, want 1", stats.FailureCount)
	}
	// 今日发送数量至少应包含刚插入的 2 条记录（跨午夜极短边界情况除外，此处均在 10 分钟内）
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wantToday := int64(0)
	for _, l := range logs {
		if !l.CreatedAt.Before(startOfDay) {
			wantToday++
		}
	}
	if stats.TodaySent != wantToday {
		t.Errorf("TodaySent = %d, want %d", stats.TodaySent, wantToday)
	}
	if stats.LastSentTime == nil {
		t.Fatalf("LastSentTime is nil, want non-nil")
	}
	if diff := stats.LastSentTime.Sub(logs[2].CreatedAt); diff < -time.Second || diff > time.Second {
		t.Errorf("LastSentTime = %v, want ~%v", stats.LastSentTime, logs[2].CreatedAt)
	}
	if len(stats.Trend) != 13 {
		t.Errorf("len(Trend) = %d, want 13", len(stats.Trend))
	}
}

func BenchmarkQueuePoll250kRows_OldORvsPartialIndex(b *testing.B) {
	b.Run("OldOR_NoPartialIndex_250kRows", func(b *testing.B) {
		db := openTestDB(b, false)
		seedHistoricalQueueRows(b, db, 250000)
		now := time.Now()

		plan := explainPlan(b, db,
			"SELECT * FROM email_queues WHERE ((status = 'pending') OR (status = 'failed' AND retries < ? AND next_retry <= ?)) AND deleted_at IS NULL LIMIT 5",
			3, now,
		)
		b.Logf("Old OR plan: %s", plan)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var tasks []EmailQueue
			if err := db.Where(
				"(status = 'pending') OR (status = 'failed' AND retries < ? AND next_retry <= ?)",
				3, now,
			).Limit(5).Find(&tasks).Error; err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("NewSplit_PartialIndex_250kRows", func(b *testing.B) {
		db := openTestDB(b, true)
		seedHistoricalQueueRows(b, db, 250000)
		now := time.Now()

		planPending := explainPlan(b, db,
			"SELECT * FROM email_queues WHERE status = 'pending' AND deleted_at IS NULL ORDER BY id ASC LIMIT 5",
		)
		planRetry := explainPlan(b, db,
			"SELECT * FROM email_queues WHERE status = 'failed' AND retries < ? AND next_retry <= ? AND deleted_at IS NULL ORDER BY next_retry ASC, id ASC LIMIT 5",
			3, now,
		)
		b.Logf("New pending plan: %s", planPending)
		b.Logf("New retry plan:   %s", planRetry)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var pending []EmailQueue
			if err := db.Where("status = 'pending'").Order("id ASC").Limit(5).Find(&pending).Error; err != nil {
				b.Fatal(err)
			}
			var retries []EmailQueue
			if err := db.Where("status = 'failed' AND retries < ? AND next_retry <= ?", 3, now).
				Order("next_retry ASC, id ASC").Limit(5 - len(pending)).Find(&retries).Error; err != nil {
				b.Fatal(err)
			}
		}
	})
}

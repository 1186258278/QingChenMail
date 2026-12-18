package mailer

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"goemail/internal/database"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupMailerTestDB(t *testing.T) func() {
	t.Helper()
	StopQueueWorker()

	dsn := filepath.Join(t.TempDir(), "mailer_test.db")
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open test sqlite failed: %v", err)
	}
	database.ConfigureSQLite(db)
	if err := db.AutoMigrate(database.AllModels()...); err != nil {
		t.Fatalf("automigrate failed: %v", err)
	}
	if err := database.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("ensure indexes failed: %v", err)
	}

	oldDB := database.DB
	database.DB = db

	return func() {
		StopQueueWorker()
		sendFuncMu.Lock()
		sendEmailFunc = SendEmail
		sendFuncMu.Unlock()
		database.DB = oldDB
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func setMockSendEmail(fn func(SendRequest) error) {
	sendFuncMu.Lock()
	sendEmailFunc = fn
	sendFuncMu.Unlock()
}

func TestFetchQueueTasks_OrderPausedAndRetries(t *testing.T) {
	cleanup := setupMailerTestDB(t)
	defer cleanup()

	now := time.Now()

	pausedCamp := database.Campaign{Name: "paused", Status: "paused"}
	activeCamp := database.Campaign{Name: "active", Status: "processing"}
	if err := database.DB.Create(&pausedCamp).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Create(&activeCamp).Error; err != nil {
		t.Fatal(err)
	}

	seed := []database.EmailQueue{
		{To: "completed@example.com", Status: "completed", NextRetry: now.Add(-time.Hour)},
		{To: "dead@example.com", Status: "dead", Retries: MaxRetries, NextRetry: now.Add(-time.Hour)},
		{To: "paused-pending@example.com", Status: "pending", CampaignID: pausedCamp.ID, NextRetry: now},
		{To: "paused-failed@example.com", Status: "failed", Retries: 1, CampaignID: pausedCamp.ID, NextRetry: now.Add(-time.Minute)},
		{To: "p1@example.com", Status: "pending", CampaignID: 0, NextRetry: now},
		{To: "p2@example.com", Status: "pending", CampaignID: activeCamp.ID, NextRetry: now},
		{To: "retry-future@example.com", Status: "failed", Retries: 1, NextRetry: now.Add(5 * time.Minute)},
		{To: "retry-exhausted@example.com", Status: "failed", Retries: MaxRetries, NextRetry: now.Add(-time.Minute)},
		{To: "retry-due-late@example.com", Status: "failed", Retries: 1, NextRetry: now.Add(-10 * time.Second)},
		{To: "retry-due-early@example.com", Status: "failed", Retries: 1, NextRetry: now.Add(-2 * time.Minute)},
	}
	for i := range seed {
		if err := database.DB.Create(&seed[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	tasks, pausedIDs, err := fetchQueueTasks(5, now)
	if err != nil {
		t.Fatalf("fetchQueueTasks failed: %v", err)
	}
	if len(pausedIDs) != 1 || pausedIDs[0] != pausedCamp.ID {
		t.Fatalf("pausedIDs = %v, want [%d]", pausedIDs, pausedCamp.ID)
	}

	wantOrder := []string{
		"p1@example.com",
		"p2@example.com",
		"retry-due-early@example.com",
		"retry-due-late@example.com",
	}
	if len(tasks) != len(wantOrder) {
		t.Fatalf("got %d tasks, want %d", len(tasks), len(wantOrder))
	}
	for i, wantTo := range wantOrder {
		if tasks[i].To != wantTo {
			t.Errorf("task[%d].To = %q, want %q", i, tasks[i].To, wantTo)
		}
	}
}

func TestNextRetryDelay_IgnoresPausedCampaigns(t *testing.T) {
	cleanup := setupMailerTestDB(t)
	defer cleanup()

	now := time.Now()
	pausedCamp := database.Campaign{Name: "paused", Status: "paused"}
	if err := database.DB.Create(&pausedCamp).Error; err != nil {
		t.Fatal(err)
	}

	// 暂停营销任务中有一条已到期失败记录，不应触发 100ms 忙等
	if err := database.DB.Create(&database.EmailQueue{
		To:         "paused-due@example.com",
		Status:     "failed",
		Retries:    1,
		CampaignID: pausedCamp.ID,
		NextRetry:  now.Add(-time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}

	delay := nextRetryDelay(now, []uint{pausedCamp.ID})
	if delay != idlePollInterval {
		t.Fatalf("delay with only paused failed task = %v, want %v", delay, idlePollInterval)
	}

	// 插入一条 2 秒后到期的活跃重试任务，应精确返回 ~2s
	if err := database.DB.Create(&database.EmailQueue{
		To:        "active-soon@example.com",
		Status:    "failed",
		Retries:   1,
		NextRetry: now.Add(2 * time.Second),
	}).Error; err != nil {
		t.Fatal(err)
	}

	delay = nextRetryDelay(now, []uint{pausedCamp.ID})
	if delay < 1500*time.Millisecond || delay > 2500*time.Millisecond {
		t.Fatalf("delay with active retry in 2s = %v, want ~2s", delay)
	}
}

func TestRecoverStaleProcessingTasks(t *testing.T) {
	cleanup := setupMailerTestDB(t)
	defer cleanup()

	rows := []database.EmailQueue{
		{To: "stuck@example.com", Status: "processing"},
		{To: "done@example.com", Status: "completed"},
		{To: "dead@example.com", Status: "dead", Retries: MaxRetries},
	}
	if err := database.DB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}

	recoverStaleProcessingTasks()

	var stuck database.EmailQueue
	if err := database.DB.First(&stuck, rows[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	if stuck.Status != "pending" {
		t.Errorf("stuck task status = %q, want pending", stuck.Status)
	}

	var done database.EmailQueue
	if err := database.DB.First(&done, rows[1].ID).Error; err != nil {
		t.Fatal(err)
	}
	if done.Status != "completed" {
		t.Errorf("completed task status = %q, want completed", done.Status)
	}
}

func TestQueueWorker_EventDrivenWakeupAndCampaignCompletion(t *testing.T) {
	cleanup := setupMailerTestDB(t)
	defer cleanup()

	var sentCount int32
	setMockSendEmail(func(req SendRequest) error {
		if req.To == "fail-permanent@example.com" {
			return errors.New("smtp rejected")
		}
		atomic.AddInt32(&sentCount, 1)
		return nil
	})

	StartQueueWorker()
	defer StopQueueWorker()

	// 1. 验证 SendEmailAsync 通过 NotifyQueueWorker 毫秒级唤醒（远低于 10s 空闲周期）
	start := time.Now()
	id, err := SendEmailAsync(SendRequest{
		From:    "noreply@example.com",
		To:      "fast@example.com",
		Subject: "instant wakeup",
		Body:    "hello",
	})
	if err != nil {
		t.Fatalf("SendEmailAsync failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		var row database.EmailQueue
		if err := database.DB.First(&row, id).Error; err == nil && row.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for event-driven delivery")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("event-driven delivery took %v, expected < 1s", elapsed)
	}

	// 2. 验证超过 WorkerPool(5) 的批量营销任务能无缝接力发送并自动标记 Campaign completed
	camp := database.Campaign{
		Name:       "batch-test",
		Status:     "processing",
		TotalCount: 9,
	}
	if err := database.DB.Create(&camp).Error; err != nil {
		t.Fatal(err)
	}

	batch := make([]database.EmailQueue, 0, 9)
	for i := 0; i < 8; i++ {
		batch = append(batch, database.EmailQueue{
			From:       "noreply@example.com",
			To:         fmt.Sprintf("user%d@example.com", i),
			Subject:    "camp",
			Body:       "body",
			Status:     "pending",
			CampaignID: camp.ID,
		})
	}
	// 1 条已重试 MaxRetries-1 次的失败任务，本次再失败将进入 dead 并计入 fail_count
	batch = append(batch, database.EmailQueue{
		From:       "noreply@example.com",
		To:         "fail-permanent@example.com",
		Subject:    "camp",
		Body:       "body",
		Status:     "failed",
		Retries:    MaxRetries - 1,
		NextRetry:  time.Now().Add(-time.Second),
		CampaignID: camp.ID,
	})
	if err := database.DB.Create(&batch).Error; err != nil {
		t.Fatal(err)
	}
	NotifyQueueWorker()

	deadline = time.Now().Add(3 * time.Second)
	for {
		var updated database.Campaign
		if err := database.DB.First(&updated, camp.ID).Error; err == nil && updated.Status == "completed" {
			if updated.SentCount != 9 || updated.SuccessCount != 8 || updated.FailCount != 1 {
				t.Fatalf("campaign stats = (sent:%d, ok:%d, fail:%d), want (9, 8, 1)",
					updated.SentCount, updated.SuccessCount, updated.FailCount)
			}
			break
		}
		if time.Now().After(deadline) {
			var updated database.Campaign
			_ = database.DB.First(&updated, camp.ID)
			t.Fatalf("timed out waiting for campaign completion; current status=%q sent=%d ok=%d fail=%d",
				updated.Status, updated.SentCount, updated.SuccessCount, updated.FailCount)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

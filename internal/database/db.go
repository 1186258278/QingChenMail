package database

import (
	"crypto/rand"
	"log"
	"math/big"
	"time"

	"github.com/glebarez/sqlite"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// generateInitialPassword 生成随机初始密码 (8位字母数字)
func generateInitialPassword() string {
	const letters = "0123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz"
	ret := make([]byte, 8)
	for i := 0; i < 8; i++ {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			ret[i] = letters[i%len(letters)]
			continue
		}
		ret[i] = letters[num.Int64()]
	}
	return string(ret)
}

var DB *gorm.DB

// HashPassword 生成 Bcrypt 哈希
func HashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), 14)
	return string(bytes), err
}

// CheckPasswordHash 验证密码
func CheckPasswordHash(password, hash string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
	return err == nil
}

// InitDB 初始化并校准数据库
func InitDB() {
	var err error
	
	// 1. 连接数据库
	// 使用自定义 Logger 以便在迁移时能看到关键信息
	newLogger := logger.New(
		log.New(log.Writer(), "\r\n", log.LstdFlags), // io writer
		logger.Config{
			SlowThreshold:             time.Second,   // Slow SQL threshold
			LogLevel:                  logger.Warn,   // Log level
			IgnoreRecordNotFoundError: true,          // Ignore ErrRecordNotFound error for logger
			ParameterizedQueries:      true,          // Don't include params in the SQL log
			Colorful:                  true,          // Disable color
		},
	)

	DB, err = gorm.Open(sqlite.Open("goemail.db"), &gorm.Config{
		Logger: newLogger,
	})
	if err != nil {
		log.Fatalf("[DB] Failed to connect: %v", err)
	}

	// 优化 SQLite 并发性能与内存缓存
	ConfigureSQLite(DB)

	log.Println("[DB] Connection established. Starting calibration...")

	// 2. 注册所有模型 (用于 AutoMigrate)
	models := AllModels()

	// 3. 执行基础结构校准 (AutoMigrate)
	// 这会创建不存在的表，添加缺失的列
	if err := DB.AutoMigrate(models...); err != nil {
		log.Fatalf("[DB] Schema calibration failed: %v", err)
	}
	log.Println("[DB] Schema structure calibrated.")

	// 4. 版本化迁移与数据清洗
	runMigrations()

	// 5. 确保关键部分索引与复合索引存在并校准统计信息
	if err := EnsurePerformanceIndexes(DB); err != nil {
		log.Printf("[DB] Warning: failed to ensure performance indexes: %v", err)
	}
	OptimizeDB()

	// 6. 数据种子 (Seeding)
	runSeeding()

	log.Println("[DB] Database ready.")
}

// AllModels 返回所有需要 AutoMigrate 注册的数据模型
func AllModels() []interface{} {
	return []interface{}{
		&SchemaVersion{}, // 核心版本控制表
		&User{},
		&SMTPConfig{},
		&Certificate{}, // 证书管理 (需要在 Domain 之前创建，因为 Domain 引用它)
		&Domain{},
		&Template{},
		&EmailLog{},
		&Sender{},
		&APIKey{},
		&EmailQueue{},
		&AttachmentFile{},
		&ForwardRule{},
		&ForwardLog{},
		&ContactGroup{},
		&Contact{},
		&Campaign{},
		&Inbox{},
	}
}

// ConfigureSQLite 为 SQLite 连接应用性能与并发参数
func ConfigureSQLite(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil {
		return
	}
	sqlDB.Exec("PRAGMA journal_mode=WAL")
	sqlDB.Exec("PRAGMA busy_timeout=5000")
	sqlDB.Exec("PRAGMA synchronous=NORMAL")
	sqlDB.Exec("PRAGMA cache_size=-16000") // 16MB 页缓存，降低热点表磁盘 IO
	sqlDB.Exec("PRAGMA temp_store=MEMORY") // 临时排序与聚合表放内存
	sqlDB.SetMaxOpenConns(1)               // SQLite 单写者模型
}

// EnsurePerformanceIndexes 创建关键部分索引(Partial Index)与复合索引。
// 部分索引仅包含活跃行，即使历史表累积百万级 completed/dead 记录，队列轮询仍保持 O(1) 毫秒级。
func EnsurePerformanceIndexes(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	stmts := []string{
		// 队列核心部分索引：以 status 为前导键并配合 WHERE 部分索引，既保证索引体积只含活跃行（空闲为 0），
		// 又让 SQLite 即使在无 sqlite_stat1 统计信息时也严格优于单列 idx_email_queues_status，且天然免排序
		`CREATE INDEX IF NOT EXISTS idx_email_queues_pending_active ON email_queues(status, id) WHERE deleted_at IS NULL AND status = 'pending'`,
		`CREATE INDEX IF NOT EXISTS idx_email_queues_failed_retryable ON email_queues(status, next_retry, id) WHERE deleted_at IS NULL AND status = 'failed'`,
		`CREATE INDEX IF NOT EXISTS idx_email_queues_campaign_active ON email_queues(campaign_id, status) WHERE deleted_at IS NULL AND status IN ('pending', 'processing', 'failed')`,
		`CREATE INDEX IF NOT EXISTS idx_email_queues_processing_active ON email_queues(status, id) WHERE deleted_at IS NULL AND status = 'processing'`,
		// 营销任务部分索引：无暂停/定时任务时索引体积接近 0，且覆盖 id/scheduled_at 免回表
		`CREATE INDEX IF NOT EXISTS idx_campaigns_paused_active ON campaigns(status, id) WHERE deleted_at IS NULL AND status = 'paused'`,
		`CREATE INDEX IF NOT EXISTS idx_campaigns_scheduled_active ON campaigns(status, scheduled_at, id) WHERE deleted_at IS NULL AND status = 'scheduled'`,
		// 发送日志统计与分页覆盖索引 (GetStats / LogsHandler)
		`CREATE INDEX IF NOT EXISTS idx_email_logs_deleted_created ON email_logs(deleted_at, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_email_logs_deleted_status ON email_logs(deleted_at, status)`,
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			return err
		}
	}
	return nil
}

// OptimizeDB 触发 SQLite 增量统计信息维护 (PRAGMA optimize)，避免长期运行后查询计划退化
func OptimizeDB() {
	if DB == nil {
		return
	}
	if err := DB.Exec("PRAGMA optimize").Error; err != nil {
		log.Printf("[DB] PRAGMA optimize warning: %v", err)
	}
}

// runMigrations 执行版本化迁移
func runMigrations() {
	// 定义迁移步骤
	// 每次代码更新涉及无法自动处理的变更时，在此添加新步骤
	migrations := []struct {
		Version     int
		Description string
		Action      func(*gorm.DB) error
	}{
		{
			Version:     1,
			Description: "Initial Setup",
			Action: func(db *gorm.DB) error {
				// 可以在这里执行一些初始化 SQL，或者什么都不做(因为 AutoMigrate 已经处理了基础结构)
				return nil
			},
		},
		{
			Version:     2,
			Description: "Clean Orphaned Forward Rules",
			Action: func(db *gorm.DB) error {
				// 示例：清理没有对应域名的孤儿转发规则
				result := db.Exec("DELETE FROM forward_rules WHERE domain_id NOT IN (SELECT id FROM domains)")
				if result.RowsAffected > 0 {
					log.Printf("[DB] Cleaned %d orphaned forward rules", result.RowsAffected)
				}
				return nil
			},
		},
		{
			Version:     3,
			Description: "Add Partial & Composite Indexes for O(1) Queue Polling and Refresh SQLite Stats",
			Action: func(db *gorm.DB) error {
				if err := EnsurePerformanceIndexes(db); err != nil {
					return err
				}
				if err := db.Exec("ANALYZE").Error; err != nil {
					log.Printf("[DB] ANALYZE warning: %v", err)
				}
				return nil
			},
		},
	}

	var currentVer SchemaVersion
	// 获取当前最新版本
	if err := DB.Order("version desc").First(&currentVer).Error; err != nil {
		// 如果没有记录，说明是新库或未初始化版本表
		currentVer.Version = 0
	}

	for _, m := range migrations {
		if m.Version > currentVer.Version {
			log.Printf("[DB] Applying migration v%d: %s...", m.Version, m.Description)
			if err := m.Action(DB); err != nil {
				log.Fatalf("[DB] Migration v%d failed: %v", m.Version, err)
			}
			
			// 记录新版本
			DB.Create(&SchemaVersion{
				Version:     m.Version,
				Description: m.Description,
				AppliedAt:   time.Now(),
			})
		}
	}
}

// runSeeding 填充/校准基础数据
func runSeeding() {
	// 1. 校准默认管理员
	var adminCount int64
	DB.Model(&User{}).Where("username = ?", "admin").Count(&adminCount)
	if adminCount == 0 {
		// 生成随机初始密码并打印到控制台
		defaultPass := generateInitialPassword()
		log.Println("[DB] Seeding default admin user...")
		log.Printf("╔══════════════════════════════════════════════╗")
		log.Printf("║  Default admin password: %-20s ║", defaultPass)
		log.Printf("║  Please change it after first login!        ║")
		log.Printf("╚══════════════════════════════════════════════╝")

		hashedPassword, err := HashPassword(defaultPass)
		if err != nil {
			log.Printf("[DB] Warning: Failed to hash default password: %v, using plain text", err)
			DB.Create(&User{Username: "admin", Password: defaultPass})
		} else {
			DB.Create(&User{Username: "admin", Password: hashedPassword})
		}
	}

	// 2. 校准示例模板
	var tplCount int64
	DB.Model(&Template{}).Count(&tplCount)
	if tplCount == 0 {
		log.Println("[DB] Seeding example templates...")
		DB.Create(&Template{
			Name:    "欢迎邮件 (示例)",
			Subject: "欢迎使用 QingChen Mail",
			Body:    "<h1>你好 {username},</h1><p>感谢选择 QingChen Mail 自建邮局系统。</p>",
		})
	}

	// 3. 数据完整性检查 (Data Integrity Check)
	// 检查是否有缺失文件的附件记录
	// var lostFiles int64
	// 这里只做统计，不贸然删除，以免误删
	// 实际生产中可以标记状态
	// DB.Model(&AttachmentFile{}).Where("file_path NOT LIKE ?", "http%").Count(&lostFiles)
	// if lostFiles > 0 {
	// 	log.Printf("[DB] Warning: Found %d attachment records. Please verify file storage.", lostFiles)
	// }
}

// GetStats 获取统计信息
func GetStats() (Stats, error) {
	var stats Stats
	var err error

	// 单次覆盖索引聚合统计总发送量、成功数与失败数 (替代 3 次全表扫描)
	type statusCountRow struct {
		Status string
		Count  int64
	}
	var statusRows []statusCountRow
	if err = DB.Model(&EmailLog{}).
		Select("status, COUNT(*) as count").
		Group("status").
		Scan(&statusRows).Error; err != nil {
		return stats, err
	}
	for _, row := range statusRows {
		stats.TotalSent += row.Count
		switch row.Status {
		case "success":
			stats.SuccessCount = row.Count
		case "failed":
			stats.FailureCount = row.Count
		}
	}

	// 今日发送量 (本地时区零点，而非 UTC 零点)
	now := time.Now()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if err = DB.Model(&EmailLog{}).Where("created_at >= ?", startOfDay).Count(&stats.TodaySent).Error; err != nil {
		return stats, err
	}

	// 最后发送时间 (仅查索引列 created_at + Take 避免回表加载正文 Body 及额外排序)
	var lastLog EmailLog
	if err = DB.Select("created_at").Order("created_at desc").Take(&lastLog).Error; err == nil {
		stats.LastSentTime = &lastLog.CreatedAt
	}

	// 趋势数据
	type TrendResult struct {
		Hour  string
		Count int64
	}
	var results []TrendResult

	startTime := now.Add(-12 * time.Hour)

	err = DB.Model(&EmailLog{}).
		Select("strftime('%H:00', created_at) as hour, count(*) as count").
		Where("created_at >= ?", startTime).
		Group("hour").
		Order("hour asc").
		Scan(&results).Error
	
	if err == nil {
		stats.Trend = make([]TrendPoint, 0)
		resultMap := make(map[string]int64)
		for _, r := range results {
			resultMap[r.Hour] = r.Count
		}

		for i := 12; i >= 0; i-- {
			t := now.Add(time.Duration(-i) * time.Hour)
			hourKey := t.Format("15:00")
			count := resultMap[hourKey]
			stats.Trend = append(stats.Trend, TrendPoint{
				Time:  hourKey,
				Count: count,
			})
		}
	}

	return stats, nil
}

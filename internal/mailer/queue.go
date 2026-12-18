package mailer

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"goemail/internal/database"

	"gorm.io/gorm"
)

const (
	MaxRetries       = 3
	RetryInterval    = 5 * time.Minute // 简单策略：失败后5分钟重试
	WorkerPool       = 5               // 并发 Worker 数量
	idlePollInterval = 10 * time.Second
	minRetryWakeWait = 100 * time.Millisecond
)

var (
	// workerSemaphore 控制最大并发 goroutine 数量
	workerSemaphore = make(chan struct{}, WorkerPool)
	// queueWakeCh 事件驱动唤醒通道：入队、恢复营销任务或 worker 释放槽位时毫秒级触发拉取
	queueWakeCh = make(chan struct{}, 1)

	workerMu      sync.Mutex
	workerRunning bool
	workerStopCh  chan struct{}
	workerDoneCh  chan struct{}
	workerWG      sync.WaitGroup

	sendFuncMu    sync.RWMutex
	sendEmailFunc = SendEmail
)

// NotifyQueueWorker 非阻塞唤醒后台队列 Worker 立即检查待发邮件
func NotifyQueueWorker() {
	select {
	case queueWakeCh <- struct{}{}:
	default:
	}
}

// SendEmailAsync 将邮件请求加入队列
func SendEmailAsync(req SendRequest) (uint, error) {
	// 序列化附件
	attachmentsJSON, err := json.Marshal(req.Attachments)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal attachments: %v", err)
	}

	task := database.EmailQueue{
		From:        req.From,
		To:          req.To,
		Subject:     req.Subject,
		Body:        req.Body,
		Attachments: string(attachmentsJSON),
		ChannelID:   req.ChannelID,
		Status:      "pending",
		Retries:     0,
		NextRetry:   time.Now(),
		TrackingID:  req.TrackingID,
	}

	if err := database.DB.Create(&task).Error; err != nil {
		return 0, err
	}
	NotifyQueueWorker()
	return task.ID, nil
}

// StartQueueWorker 启动后台队列处理器（事件驱动唤醒 + 低频兜底轮询）
func StartQueueWorker() {
	workerMu.Lock()
	if workerRunning {
		workerMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	workerStopCh = stopCh
	workerDoneCh = doneCh
	workerRunning = true
	workerMu.Unlock()

	log.Println("Starting Email Queue Worker...")

	// 启动恢复：把上次进程退出时遗留的 processing 任务重置为 pending
	// (进程在发送后、写回 completed 前崩溃会导致任务永久卡在 processing)
	recoverStaleProcessingTasks()

	go func() {
		defer close(doneCh)

		// 启动后立即检查一次队列，避免重启后等待首个空闲周期
		timer := time.NewTimer(0)
		defer timer.Stop()

		for {
			select {
			case <-stopCh:
				return
			case <-queueWakeCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				nextWait := runQueueCycle()
				timer.Reset(nextWait)
			case <-timer.C:
				nextWait := runQueueCycle()
				timer.Reset(nextWait)
			}
		}
	}()
}

// StopQueueWorker 优雅停止后台队列处理器并等待在途发送任务完成
func StopQueueWorker() {
	workerMu.Lock()
	if !workerRunning {
		workerMu.Unlock()
		return
	}
	close(workerStopCh)
	doneCh := workerDoneCh
	workerRunning = false
	workerMu.Unlock()

	<-doneCh
	workerWG.Wait()
}

// recoverStaleProcessingTasks 将崩溃遗留的 processing 任务重置为 pending
// 使用字面量 status = 'processing' 以命中部分索引 idx_email_queues_processing_active
func recoverStaleProcessingTasks() {
	result := database.DB.Model(&database.EmailQueue{}).
		Where("status = 'processing'").
		Update("status", "pending")
	if result.Error == nil && result.RowsAffected > 0 {
		log.Printf("[Queue] Recovered %d stale processing task(s) to pending", result.RowsAffected)
	}
}

func processQueue() {
	_ = runQueueCycle()
}

// runQueueCycle 执行一次队列拉取与分发，并返回下一次定时检查的等待时间
func runQueueCycle() time.Duration {
	available := WorkerPool - len(workerSemaphore)
	if available <= 0 {
		// 并发槽位已满，等待在途任务完成后通过 NotifyQueueWorker 立即唤醒
		return idlePollInterval
	}

	now := time.Now()
	tasks, pausedCampaignIDs, err := fetchQueueTasks(available, now)
	if err != nil {
		log.Printf("Error fetching queue tasks: %v", err)
		return idlePollInterval
	}

	if len(tasks) == 0 {
		return nextRetryDelay(now, pausedCampaignIDs)
	}

	dispatched := dispatchQueueTasks(tasks)
	if len(tasks) == available {
		if dispatched == available {
			// 已填满全部空闲槽位，待任意任务结束后由 NotifyQueueWorker 立即接力拉取
			return idlePollInterval
		}
		// 部分任务已被其他实例抢占，短暂间隔后重试避免空转
		return minRetryWakeWait
	}

	return nextRetryDelay(now, pausedCampaignIDs)
}

// fetchQueueTasks 拆分 OR 查询为两段精确命中 SQLite 部分索引的查询：
// 1) pending 任务按 FIFO (id ASC) 命中 idx_email_queues_pending_active
// 2) 余量槽位再拉取到期 failed 重试任务，命中 idx_email_queues_failed_retryable
// 即使历史表累积百万条 completed/dead 行，空闲与热路径查询始终为 O(1)。
func fetchQueueTasks(limit int, now time.Time) ([]database.EmailQueue, []uint, error) {
	if limit <= 0 {
		return nil, nil, nil
	}

	// 从部分索引 idx_campaigns_paused_active 获取暂停中的营销任务 ID
	var pausedCampaignIDs []uint
	if err := database.DB.Model(&database.Campaign{}).
		Where("status = 'paused'").
		Pluck("id", &pausedCampaignIDs).Error; err != nil {
		return nil, nil, err
	}

	tasks := make([]database.EmailQueue, 0, limit)

	// 1. 拉取待发送的 pending 任务 (必须用字面量 'pending' 保证 SQLite 编译期命中部分索引)
	pendingQuery := database.DB.Where("status = 'pending'")
	if len(pausedCampaignIDs) > 0 {
		pendingQuery = pendingQuery.Where("(campaign_id = 0 OR campaign_id NOT IN ?)", pausedCampaignIDs)
	}
	if err := pendingQuery.Order("id ASC").Limit(limit).Find(&tasks).Error; err != nil {
		return nil, pausedCampaignIDs, err
	}

	// 2. 若槽位仍有余量，拉取到达重试时间的 failed 任务
	remaining := limit - len(tasks)
	if remaining > 0 {
		var retryTasks []database.EmailQueue
		retryQuery := database.DB.Where("status = 'failed' AND retries < ? AND next_retry <= ?", MaxRetries, now)
		if len(pausedCampaignIDs) > 0 {
			retryQuery = retryQuery.Where("(campaign_id = 0 OR campaign_id NOT IN ?)", pausedCampaignIDs)
		}
		if err := retryQuery.Order("next_retry ASC, id ASC").Limit(remaining).Find(&retryTasks).Error; err != nil {
			return nil, pausedCampaignIDs, err
		}
		tasks = append(tasks, retryTasks...)
	}

	return tasks, pausedCampaignIDs, nil
}

// nextRetryDelay 从部分索引 idx_email_queues_failed_retryable 精确探测下一条重试任务的到期时间
func nextRetryDelay(now time.Time, pausedCampaignIDs []uint) time.Duration {
	var nextTask database.EmailQueue
	q := database.DB.Select("next_retry").
		Where("status = 'failed' AND retries < ?", MaxRetries)
	if len(pausedCampaignIDs) > 0 {
		q = q.Where("(campaign_id = 0 OR campaign_id NOT IN ?)", pausedCampaignIDs)
	}
	if err := q.Order("next_retry ASC, id ASC").Take(&nextTask).Error; err != nil {
		return idlePollInterval
	}

	wait := nextTask.NextRetry.Sub(now)
	if wait < minRetryWakeWait {
		return minRetryWakeWait
	}
	if wait > idlePollInterval {
		return idlePollInterval
	}
	return wait
}

func dispatchQueueTasks(tasks []database.EmailQueue) int {
	dispatched := 0
	for _, task := range tasks {
		// 使用原子更新防止竞争条件：只有当 status 仍为 pending/failed 时才更新为 processing
		result := database.DB.Model(&database.EmailQueue{}).
			Where("id = ? AND status IN ('pending', 'failed')", task.ID).
			Update("status", "processing")

		if result.Error != nil || result.RowsAffected == 0 {
			continue // 已经被其他 worker 抢占或更新出错
		}

		// 获取信号量槽位，限制最大并发数
		t := task
		workerSemaphore <- struct{}{}
		workerWG.Add(1)
		dispatched++
		go func(t database.EmailQueue) {
			defer func() {
				<-workerSemaphore
				workerWG.Done()
				// 槽位释放后唤醒主循环，如有积压立即无缝接力发送
				NotifyQueueWorker()
			}()
			if err := executeTask(t); err != nil {
				// 失败处理
				newRetries := t.Retries + 1
				status := "failed"
				isFinalFailure := false
				if newRetries >= MaxRetries {
					// 超过重试次数，永久失败
					status = "dead"
					isFinalFailure = true
				}

				database.DB.Model(&t).Updates(map[string]interface{}{
					"status":     status,
					"retries":    newRetries,
					"next_retry": time.Now().Add(RetryInterval * time.Duration(newRetries)),
					"error_msg":  err.Error(),
				})

				// 只有最终失败（超过重试次数）才计入统计
				if isFinalFailure && t.CampaignID > 0 {
					updateCampaignStats(t.CampaignID, false)
				}
			} else {
				// 成功
				database.DB.Model(&t).Updates(map[string]interface{}{
					"status":    "completed",
					"error_msg": "",
				})

				// 更新 Campaign 统计
				if t.CampaignID > 0 {
					updateCampaignStats(t.CampaignID, true)
				}
			}
		}(t)
	}
	return dispatched
}

func executeTask(task database.EmailQueue) error {
	// 反序列化附件
	var attachments []Attachment
	if task.Attachments != "" {
		if err := json.Unmarshal([]byte(task.Attachments), &attachments); err != nil {
			return fmt.Errorf("failed to unmarshal attachments: %v", err)
		}
	}

	req := SendRequest{
		From:        task.From,
		To:          task.To,
		Subject:     task.Subject,
		Body:        task.Body,
		Attachments: attachments,
		ChannelID:   task.ChannelID,
		TrackingID:  task.TrackingID,
		CampaignID:  task.CampaignID,
	}

	sendFuncMu.RLock()
	fn := sendEmailFunc
	sendFuncMu.RUnlock()

	// 调用同步发送逻辑
	return fn(req)
}

// updateCampaignStats 原子更新营销任务的统计数据（单次 UPDATE 替代两次写锁）
func updateCampaignStats(campaignID uint, success bool) {
	if campaignID == 0 {
		return
	}

	updates := map[string]interface{}{
		"sent_count": gorm.Expr("sent_count + 1"),
	}
	if success {
		updates["success_count"] = gorm.Expr("success_count + 1")
	} else {
		updates["fail_count"] = gorm.Expr("fail_count + 1")
	}

	database.DB.Model(&database.Campaign{}).
		Where("id = ?", campaignID).
		UpdateColumns(updates)

	// 检查是否所有邮件都已处理完成
	checkCampaignCompletion(campaignID)
}

// checkCampaignCompletion 检查营销任务是否已全部完成
func checkCampaignCompletion(campaignID uint) {
	var campaign database.Campaign
	if err := database.DB.Select("id, status").First(&campaign, campaignID).Error; err != nil {
		return
	}

	// 只有 processing 状态的任务才需要检查（paused 状态也不自动完成）
	if campaign.Status != "processing" {
		return
	}

	// 命中部分索引 idx_email_queues_campaign_active，仅检查是否存在至少 1 条未终结任务 (LIMIT 1)
	// 注意：failed 状态如果还有重试机会，不算完成；dead 状态才是最终失败
	var activeTask database.EmailQueue
	err := database.DB.Select("id").
		Where("campaign_id = ? AND status IN ('pending', 'processing', 'failed') AND (status != 'failed' OR retries < ?)", campaignID, MaxRetries).
		Take(&activeTask).Error
	if err == nil {
		return // 仍有待处理、处理中或可重试的任务
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		log.Printf("[Campaign] Error checking completion for campaign %d: %v", campaignID, err)
		return
	}

	// 原子将 processing 置为 completed，防止并发 worker 重复完成日志
	res := database.DB.Model(&database.Campaign{}).
		Where("id = ? AND status = 'processing'", campaignID).
		Update("status", "completed")
	if res.Error == nil && res.RowsAffected > 0 {
		if err := database.DB.First(&campaign, campaignID).Error; err == nil {
			log.Printf("[Campaign] Campaign %d completed: total=%d, success=%d, failed=%d",
				campaignID, campaign.TotalCount, campaign.SuccessCount, campaign.FailCount)
		}
	}
}

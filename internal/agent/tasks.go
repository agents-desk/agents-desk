package agent

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/schedule"
)

// RegisterTasks 在调度器中登记 AI 生成记录过期的定时任务。
func RegisterTasks(sched *schedule.Scheduler, db *bun.DB) {
	sched.Add("generations:expire", "* * * * *", schedule.Cleanup(func(ctx context.Context, limit int) (int, error) {
		return ExpireGenerations(ctx, db, time.Now().UTC(), limit)
	}, 500),
		schedule.Label("schedule.task.generations_expire.label"),
		schedule.Describe("schedule.task.generations_expire.description"))
}

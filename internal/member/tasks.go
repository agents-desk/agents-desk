package member

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/schedule"
)

// RegisterTasks 在调度器中登记成员空闲自动离开的定时任务；notify 为可选的状态变更推送回调。
func RegisterTasks(sched *schedule.Scheduler, db *bun.DB, notify func(ctx context.Context, tenantID, memberID string) error) {
	sched.Add("members:auto-away", "* * * * *", schedule.Cleanup(func(ctx context.Context, limit int) (int, error) {
		return ExpireIdleOnline(ctx, db, 5*time.Minute, limit, notify)
	}, 500),
		schedule.Label("schedule.task.members_auto_away.label"),
		schedule.Describe("schedule.task.members_auto_away.description"))
}

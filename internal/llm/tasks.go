package llm

import (
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/schedule"
)

// RegisterTasks 在调度器中登记模型调用日志清理的定时任务。
func RegisterTasks(sched *schedule.Scheduler, db *bun.DB) {
	sched.Add("llm:prune-calls", "30 3 * * *", schedule.Cleanup(CleanupCalls(db, 90*24*time.Hour), 500),
		schedule.Label("schedule.task.llm_prune_calls.label"),
		schedule.Describe("schedule.task.llm_prune_calls.description"))
}

package adminnotify

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/schedule"
)

// RegisterTasks 在调度器中登记系统运行环境健康巡检与主动告警任务。
func RegisterTasks(sched *schedule.Scheduler, db *bun.DB, notifier *AlertNotifier, runDoctor func(context.Context) doctor.DoctorReport) {
	sched.Add("system:health-monitor", "*/5 * * * *", func(ctx context.Context) error {
		return MonitorHealth(ctx, db, notifier, runDoctor, time.Now().UTC())
	},
		schedule.Label("schedule.task.system_health_monitor.label"),
		schedule.Describe("schedule.task.system_health_monitor.description"))
}

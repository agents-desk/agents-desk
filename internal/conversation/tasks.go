package conversation

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/schedule"
)

// RegisterTasks 在调度器中登记会话与媒体相关的定时任务。
func RegisterTasks(sched *schedule.Scheduler, db *bun.DB, files *filesystem.Service, down Downstream) {
	sched.Add("media:evict-cache", "@daily", func(ctx context.Context) error {
		_, err := EvictCachedMedia(ctx, db, files, time.Now().UTC().Add(-30*24*time.Hour), 200)
		return err
	},
		schedule.Label("schedule.task.media_evict_cache.label"),
		schedule.Describe("schedule.task.media_evict_cache.description"))

	expire := NewExpireSnoozes(db, down)
	sched.Add("conversations:unsnooze", "* * * * *", func(ctx context.Context) error {
		_, err := expire.Handle(ctx, time.Now())
		return err
	},
		schedule.Label("schedule.task.conversations_unsnooze.label"),
		schedule.Describe("schedule.task.conversations_unsnooze.description"))

	sched.Add("media:recover-fetching", "*/5 * * * *", schedule.Cleanup(func(ctx context.Context, limit int) (int, error) {
		return RecoverStaleMediaFetches(ctx, db, 5*time.Minute, limit)
	}, 500),
		schedule.Label("schedule.task.media_recover_fetching.label"),
		schedule.Describe("schedule.task.media_recover_fetching.description"))

	sched.Add("conversations:auto-close", "*/5 * * * *", schedule.Cleanup(func(ctx context.Context, limit int) (int, error) {
		return AutoCloseIdle(ctx, db, down, time.Now().UTC(), limit)
	}, 200),
		schedule.Label("schedule.task.conversations_auto_close.label"),
		schedule.Describe("schedule.task.conversations_auto_close.description"))

	sched.Add("conversations:sla-reassign", "* * * * *", schedule.Cleanup(func(ctx context.Context, limit int) (int, error) {
		return ReassignSLABreached(ctx, db, down, time.Now().UTC(), limit)
	}, 200),
		schedule.Label("schedule.task.conversations_sla_reassign.label"),
		schedule.Describe("schedule.task.conversations_sla_reassign.description"))
}

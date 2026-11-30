package bootstrap

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/lock/pglock"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/mail"
	"github.com/go-tenon/tenon/v2/notification"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"
	"github.com/go-tenon/tenon/v2/schedule"
	"github.com/go-tenon/tenon/v2/schedule/pgschedule"
	"github.com/go-tenon/tenon/v2/schedule/scheduleapi"

	"agents-desk/internal/adminnotify"
	"agents-desk/internal/agent"
	"agents-desk/internal/automation"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/emails"
	"agents-desk/internal/llm"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
	"agents-desk/internal/tenant"
	"agents-desk/internal/translation"
)

// worker 装配队列 worker：把业务事务中发布的任务转发到 JetStream 并处理，并拉起长连接类渠道运行器。
func (a *App) worker(*command.Daemon) (func(context.Context) error, error) {
	var opts []queue.WorkerOption
	if a.infra.tel != nil {
		opts = append(opts, queue.WithTelemetry(a.infra.tel.Meters, a.infra.tel.Tracers))
	}
	w := queue.NewWorker(a.infra.db, a.infra.nc, a.cfg.Queue, opts...)
	down := a.downstream()
	conversation.RegisterJobs(w, a.infra.db, a.channels.registry, down)
	translation.RegisterJobs(w, a.infra.db, a.infra.locker, a.ai.translator, down)
	automation.RegisterJobs(w, a.infra.db, a.infra.locker, down, a.settings.features)
	emails.RegisterJobs(w, a.notify.mailer, func(ctx context.Context, _ mail.Message, cause error) error {
		if a.notify.alertNotifier != nil {
			a.notify.alertNotifier.NotifyDeadJob(ctx, string(emails.SendTopic), cause)
		}
		return nil
	})
	agent.RegisterJobs(w, a.ai.agentSvc.Runner())
	tenant.RegisterJobs(w, a.infra.db, a.auth.memberLogins, tenant.Addresses{PublicURL: a.cfg.HTTP.PublicURL}, a.infra.hub, a.infra.exporter)
	contact.RegisterJobs(w, a.infra.db, a.infra.hub, a.infra.exporter)
	scheduleapi.HandleRunNow(w, a.tasks)
	return func(ctx context.Context) error {
		g, gctx := errgroup.WithContext(ctx)
		g.Go(func() error { return w.Run(gctx) })
		for _, runner := range a.channels.runners {
			if runner == nil {
				continue
			}
			r := runner
			g.Go(func() error { return r.Run(gctx) })
		}
		return g.Wait()
	}, nil
}

// tasks 创建调度器并注册全部定时任务：调度器进程、schedules 命令和管理员端定时任务面板共用这一份定义。
func (a *App) tasks() *schedule.Scheduler {
	opts := []schedule.SchedulerOption{schedule.WithObserver(scheduleapi.Observer(a.infra.db))}
	if a.infra.tel != nil {
		opts = append(opts, schedule.WithTelemetry(a.infra.tel.Meters, a.infra.tel.Tracers))
	}
	sched := schedule.New(pgschedule.New(a.infra.db), a.cfg.Schedule, opts...)

	// 框架内建存储表与后台记录的周期清理
	sched.Add("files:cleanup", "*/5 * * * *", schedule.Cleanup(a.infra.files.Cleanup, 500),
		schedule.Label("schedule.task.files_cleanup.label"),
		schedule.Describe("schedule.task.files_cleanup.description"))
	sched.Add("locks:cleanup", "@hourly", schedule.Cleanup(pglock.Cleanup(a.infra.db), 1000),
		schedule.Label("schedule.task.locks_cleanup.label"),
		schedule.Describe("schedule.task.locks_cleanup.description"))
	sched.Add("apitoken:cleanup", "@hourly", schedule.Cleanup(apitoken.Cleanup(a.infra.db), 1000),
		schedule.Label("schedule.task.apitoken_cleanup.label"),
		schedule.Describe("schedule.task.apitoken_cleanup.description"))
	sched.Add("login:cleanup", "@hourly", schedule.Cleanup(login.Cleanup(a.infra.db), 1000),
		schedule.Label("schedule.task.login_cleanup.label"),
		schedule.Describe("schedule.task.login_cleanup.description"))
	sched.Add("login:cleanup-events", "@daily", schedule.Cleanup(login.CleanupEvents(a.infra.db, 180*24*time.Hour), 1000),
		schedule.Label("schedule.task.login_cleanup_events.label"),
		schedule.Describe("schedule.task.login_cleanup_events.description"))
	sched.Add("ratelimit:cleanup", "@hourly", schedule.Cleanup(pglimit.Cleanup(a.infra.db), 1000),
		schedule.Label("schedule.task.ratelimit_cleanup.label"),
		schedule.Describe("schedule.task.ratelimit_cleanup.description"))
	sched.Add("queue:prune-failed", "@daily", schedule.Cleanup(queue.CleanupFailed(a.infra.db, 30*24*time.Hour), 1000),
		schedule.Label("schedule.task.queue_prune_failed.label"),
		schedule.Describe("schedule.task.queue_prune_failed.description"))
	sched.Add("schedule:prune-runs", "@daily", schedule.Cleanup(scheduleapi.Cleanup(a.infra.db, 7*24*time.Hour), 1000),
		schedule.Label("schedule.task.schedule_prune_runs.label"),
		schedule.Describe("schedule.task.schedule_prune_runs.description"))
	sched.Add("activity:cleanup", "@daily", schedule.Cleanup(activity.Cleanup(a.infra.db, 180*24*time.Hour), 1000),
		schedule.Label("schedule.task.activity_cleanup.label"),
		schedule.Describe("schedule.task.activity_cleanup.description"))
	sched.Add("notifications:cleanup", "@daily", schedule.Cleanup(notification.Cleanup(a.infra.db, 90*24*time.Hour), 1000),
		schedule.Label("schedule.task.notifications_cleanup.label"),
		schedule.Describe("schedule.task.notifications_cleanup.description"))
	sched.Add("operations:cleanup", "@daily", schedule.Cleanup(operation.Cleanup(a.infra.db, 30*24*time.Hour), 1000),
		schedule.Label("schedule.task.operations_cleanup.label"),
		schedule.Describe("schedule.task.operations_cleanup.description"))

	// 业务模块各自的定时任务
	llm.RegisterTasks(sched, a.infra.db)
	conversation.RegisterTasks(sched, a.infra.db, a.infra.files, a.downstream())
	agent.RegisterTasks(sched, a.infra.db)
	var notifyMemberStatus func(context.Context, string, string) error
	if a.infra.hub != nil {
		hub := a.infra.hub
		notifyMemberStatus = func(ctx context.Context, tenantID, memberID string) error {
			return push.Send(ctx, hub, tenantID, []string{memberID}, push.Event{Type: push.MemberStatus})
		}
	}
	member.RegisterTasks(sched, a.infra.db, notifyMemberStatus)
	adminnotify.RegisterTasks(sched, a.infra.db, a.notify.alertNotifier, func(c context.Context) doctor.DoctorReport {
		return doctor.Run(c, a.doctor()...)
	})
	return sched
}

// scheduler 装配定时任务。部署多个实例时，同一次触发只在一个实例上执行。
func (a *App) scheduler(*command.Daemon) (func(context.Context) error, error) {
	return a.tasks().Run, nil
}

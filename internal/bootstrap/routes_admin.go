package bootstrap

import (
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/doctor/doctorapi"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/mcpx"
	"github.com/go-tenon/tenon/v2/mcpx/opsmcp"
	"github.com/go-tenon/tenon/v2/notification/notificationapi"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/queue/queueapi"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"
	"github.com/go-tenon/tenon/v2/schedule/pgschedule"
	"github.com/go-tenon/tenon/v2/schedule/scheduleapi"

	"agents-desk/internal/agent"
	"agents-desk/internal/audit"
	"agents-desk/internal/auth"
	"agents-desk/internal/automation"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/emails"
	"agents-desk/internal/flags"
	"agents-desk/internal/llm"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/platformoverview"
	"agents-desk/internal/platformsettings"
	"agents-desk/internal/tenant"
	"agents-desk/internal/translation"
)

// registerAdminRoutes 登记平台管理员端（/admin/api）的全部路由：只接受平台管理员，会话 cookie 是 __Host-admin，
// 权限按平台的域加载；未配置 Impersonation，默认拒绝所有代为登录凭据。
func (a *App) registerAdminRoutes(router chi.Router, addr tenant.Addresses, memberHooks member.Hooks) {
	router.Route("/admin/api", func(r chi.Router) {
		r.Use(a.apiTimeout())
		if a.infra.db != nil {
			r.Use(authIPRateLimit(pglimit.New(a.infra.db, "http:admin:auth", ratelimit.Config{Rate: 30, Interval: 15 * time.Minute, Burst: 30})))
		}
		api := rest.New(r, rest.Options{
			Title: "agents-desk 管理员端", Version: "0.1.0", BasePath: "/admin/api",
			Validate:      a.auth.adminTokens.Validate,
			Accounts:      identity.Accounts{platformadmin.Type: platformadmin.Resolve(a.infra.db, a.auth.roles)},
			SessionCookie: platformadmin.SessionCookie,
			Credentials:   a.infra.creds,
			Permissions:   auth.Catalog,
		})
		require := func(perms ...auth.Permission) func(*huma.Operation) {
			return rest.RequirePermissions(api, perms...)
		}
		platformadmin.RegisterRoutes(api, require(), a.infra.db, a.auth.adminLogins, a.auth.adminTokens, a.infra.files, a.cfg.Filesystem.MaxUploadSize, a.cfg.AdminToken.Lifetime)
		platformadmin.RegisterManageRoutes(api, require(auth.PlatformAdminsManage), a.infra.db, a.auth.roles, a.auth.adminLogins, a.infra.creds)
		platformoverview.RegisterRoutes(api, require(), a.infra.db, a.infra.files, addr)
		notificationapi.Register(api, require(), a.infra.db, a.infra.hub)
		tenant.RegisterRoutes(api, require(auth.TenantsRead), require(auth.TenantsManage), require(auth.TenantsImpersonate), a.infra.db, a.auth.roles, a.auth.memberLogins, a.auth.memberTokens, addr, memberHooks, a.infra.creds)
		member.RegisterAdminRoutes(api, require(auth.TenantsManage), a.infra.db, a.auth.roles, a.auth.memberLogins, a.infra.creds)
		tenant.RegisterExportRoutes(api, require(auth.TenantsRead), a.infra.db, a.auth.memberLogins, addr, a.infra.exporter, a.infra.hub)
		platformsettings.RegisterPublicRoutes(api, a.settings.general, a.settings.attachments, a.infra.files, a.cfg.Filesystem.MaxUploadSize)
		platformsettings.RegisterRoutes(api, require(auth.PlatformSettingsManage), a.infra.db, a.settings.general, a.settings.mail, a.settings.attachments, a.infra.files, a.cfg.Filesystem.MaxUploadSize, platformsettings.TestMailDeps{
			Logins:    a.auth.adminLogins,
			Templates: a.notify.emailTemplates,
		})
		llm.RegisterRoutes(api, require(auth.PlatformSettingsManage), a.infra.db, a.settings.llm, a.ai.llmHTTP)
		flags.RegisterRoutes(api, require(auth.FeaturesManage), a.infra.db, a.settings.features)
		audit.RegisterRoutes(api, require(auth.AuditRead), a.infra.db)
		queueOpts := queueapi.Options{
			Admin: a.infra.queueAdmin,
			Topics: []queue.TopicMeta{
				conversation.DeliverTopic.Meta("queue.topic.conversation.deliver.label", "queue.topic.conversation.deliver.description"),
				conversation.MediaIngestTopic.Meta("queue.topic.conversation.media_ingest.label", "queue.topic.conversation.media_ingest.description"),
				conversation.VideoThumbTopic.Meta("queue.topic.conversation.video_thumb.label", "queue.topic.conversation.video_thumb.description"),
				translation.Topic.Meta("queue.topic.conversation.translate.label", "queue.topic.conversation.translate.description"),
				translation.FillTopic.Meta("queue.topic.translation.fill.label", "queue.topic.translation.fill.description"),
				translation.TicketBroadcastTopic.Meta("queue.topic.ticket.broadcast.label", "queue.topic.ticket.broadcast.description"),
				automation.Topic.Meta("queue.topic.conversation.automate.label", "queue.topic.conversation.automate.description"),
				agent.Topic.Meta("queue.topic.agent.generate.label", "queue.topic.agent.generate.description"),
				conversation.SearchIndex.SyncTopic().Meta("queue.topic.search.sync.conversation_items.label", "queue.topic.search.sync.conversation_items.description"),
				conversation.SearchIndex.ReindexTopic().Meta("queue.topic.search.reindex.conversation_items.label", "queue.topic.search.reindex.conversation_items.description"),
				tenant.ExportJob.Meta("queue.topic.tenants.export.label", "queue.topic.tenants.export.description"),
				contact.ExportJob.Meta("queue.topic.contacts.export.label", "queue.topic.contacts.export.description"),
				emails.SendTopic.Meta("queue.topic.mail.send.label", "queue.topic.mail.send.description"),
			},
		}
		queueapi.Register(api, require(auth.QueueManage), a.infra.db, queueOpts)
		scheduleapi.Register(api, require(auth.SchedulesManage), a.infra.db, a.tasks)
		doctorapi.Register(api, require(auth.SystemRead), a.doctor)
	})
}

// registerOpsMCP 挂载只读运维排障 MCP（/ops/mcp）：仅接受带 ops:read 权限的平台管理员 Bearer 令牌，供 AI 助手排查线上状态。
func (a *App) registerOpsMCP(router chi.Router) {
	if a.auth.adminTokens == nil || a.infra.db == nil {
		return
	}
	opsDB := a.infra.opsDB
	if opsDB == nil {
		opsDB = a.infra.db
	}
	var opsOpts []mcpx.ServerOption
	if a.infra.tel != nil {
		opsOpts = append(opsOpts, mcpx.WithTelemetry(a.infra.tel.Meters, a.infra.tel.Tracers))
	}
	opsSrv := mcpx.New(mcpx.Options{
		Name:         "agents-desk-ops",
		Instructions: "agents-desk 线上只读排障工具集：可查看自检、数据库表结构与只读 SQL、队列、定时任务及 NATS JetStream 状态。",
	}, opsOpts...)
	opsmcp.Register(opsSrv, opsmcp.Options{
		Permissions:         []string{string(auth.OpsRead)},
		Doctor:              a.doctor,
		DB:                  opsDB,
		RequireReadOnlyRole: a.cfg.OpsDSN != "",
		RedactColumns: []string{
			"session", "ciphertext", "encrypted",
			"settings", "payload", "value", "passcode", "secret", "token", "password", "credential", "hash",
		},
		QueueDB:    opsDB,
		QueueAdmin: a.infra.queueAdmin,
		Schedule:   pgschedule.New(opsDB),
		NATS:       a.infra.nc,
	})
	router.Handle("/ops/mcp", mcpx.Handler(opsSrv, mcpx.HandlerOptions{
		Validate:    a.auth.adminTokens.Validate,
		Accounts:    identity.Accounts{platformadmin.Type: platformadmin.Resolve(a.infra.db, a.auth.roles)},
		Permissions: []string{string(auth.OpsRead)},
	}))
}

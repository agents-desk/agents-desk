package bootstrap

import (
	"io/fs"

	"github.com/spf13/cobra"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/command/httpcmd"
	"github.com/go-tenon/tenon/v2/command/migratecmd"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/doctor/doctorcmd"
	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/lock/pglock"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/notification"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/queue/queuecmd"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"
	"github.com/go-tenon/tenon/v2/savedview"
	"github.com/go-tenon/tenon/v2/schedule/pgschedule"
	"github.com/go-tenon/tenon/v2/schedule/scheduleapi"
	"github.com/go-tenon/tenon/v2/schedule/schedulecmd"
	"github.com/go-tenon/tenon/v2/search"
	"github.com/go-tenon/tenon/v2/search/searchcmd"
	"github.com/go-tenon/tenon/v2/settings"
	"github.com/go-tenon/tenon/v2/sheet/exports"

	"agents-desk/internal/conversation"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/seed"
	"agents-desk/internal/tenant"
	"agents-desk/internal/widget"
	"agents-desk/locales"
	"agents-desk/migrations"
)

// Root 返回 agents-desk 的根命令树：serve、config、health、migrate、admin、doctor、queue、schedules、search、seed、dev 与文档命令。
func Root() *cobra.Command {
	root := command.Root("agents-desk", "agents-desk")
	root.AddCommand(
		command.Serve(OpenChecked, Parts),
		command.Config[Config](),
		httpcmd.Health(func(cfg Config) httpx.Config { return cfg.HTTP }),
		migrateCommand(),
	)
	// 只依赖数据库的运维命令：不连 NATS。
	root.AddCommand(command.Bind(OpenDB, func(a *App) []*cobra.Command {
		return []*cobra.Command{
			platformadmin.Commands(a.infra.db, a.auth.roles, a.auth.adminLogins, a.auth.adminTokens),
		}
	})...)
	// 需要数据库和 NATS 等全部资源的命令：声明时 App 是零值，执行其中一个命令时才调用 Open 装配。
	root.AddCommand(command.Bind(Open, func(a *App) []*cobra.Command {
		return []*cobra.Command{
			doctorcmd.New(a.doctor()...),
			queuecmd.New(a.infra.db, queuecmd.WithJetStream(a.infra.nc, a.cfg.Queue)),
			schedulecmd.New(a.tasks),
			searchcmd.New(a.infra.db, conversation.SearchIndex),
			seed.Command(seed.Deps{
				DB:           a.infra.db,
				Roles:        a.auth.roles,
				AdminLogins:  a.auth.adminLogins,
				MemberLogins: a.auth.memberLogins,
				Files:        a.infra.files,
				Crypt:        a.auth.crypt,
				Addresses:    tenant.Addresses{PublicURL: a.cfg.HTTP.PublicURL},
				Channels:     a.channels.registry,
				Downstream:   a.downstream(),
			}),
			devCommands(a),
		}
	})...)
	// openapi、routes、client 用默认配置和没有打开资源的 App 构造同一套路由，从中读取路由表和接口定义；
	// 翻译文件交给 client 命令，枚举、资源和权限的显示文字来自其中。
	root.AddCommand(httpcmd.Commands(DocRouter, httpcmd.Translations(locales.FS))...)
	return root
}

// devCommands 返回开发用的命令组 dev：以客户的身份发消息（dev message），签名聊天插件的用户身份（dev user-token）。
func devCommands(a *App) *cobra.Command {
	dev := conversation.Commands(a.infra.db, a.channels.registry, a.downstream())
	dev.AddCommand(widget.UserTokenCommand(a.infra.db, a.auth.crypt))
	return dev
}

// migrateCommand 返回 migrate 命令：up、status、down、make，发布框架自带的迁移的 publish，
// 以及检查框架的迁移是否都已发布、与框架一致的 verify。
func migrateCommand() *cobra.Command {
	cmd := migratecmd.New(migrations.FS, func(cfg Config) database.Config { return cfg.Database },
		migratecmd.Check(func(_ Config, db *bun.DB) []doctor.Group {
			return []doctor.Group{database.Doctor(db), queue.Doctor(db, nil)}
		}))
	sources := []fs.FS{
		login.Migrations(),
		pglimit.Migrations(),
		apitoken.Migrations(),
		authz.Migrations(),
		settings.Migrations(),
		savedview.Migrations(),
		feature.Migrations(),
		activity.Migrations(),
		notification.Migrations(),
		operation.Migrations(),
		exports.Migrations(),
		queue.Migrations(),
		pgschedule.Migrations(),
		scheduleapi.Migrations(),
		search.Migrations(),
		filesystem.Migrations(),
		pglock.Migrations(),
	}
	cmd.AddCommand(migratecmd.Publish(sources...), migratecmd.Verify(sources...))
	return cmd
}

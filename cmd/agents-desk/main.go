// Command agents-desk 是应用的入口：serve 运行 HTTP 服务、队列 worker 与定时任务，migrate 管理数据库迁移，admin 管理平台管理员，
// health 供 systemd 等存活探针使用，openapi、routes、client 供 go tool tenon 生成文档和客户端。
package main

import (
	"io/fs"
	// 程序内嵌时区数据：校验成员选的时区时，不依赖服务器（例如容器镜像）中有没有系统的时区文件。
	_ "time/tzdata"

	"github.com/spf13/cobra"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/command/httpcmd"
	"github.com/go-tenon/tenon/v2/command/migratecmd"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/doctor/doctorcmd"
	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/hashing"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/imgproxy"
	"github.com/go-tenon/tenon/v2/lock/pglock"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/natsx"
	"github.com/go-tenon/tenon/v2/notification"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/queue/queuecmd"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"
	"github.com/go-tenon/tenon/v2/savedview"
	"github.com/go-tenon/tenon/v2/schedule"
	"github.com/go-tenon/tenon/v2/schedule/pgschedule"
	"github.com/go-tenon/tenon/v2/schedule/scheduleapi"
	"github.com/go-tenon/tenon/v2/schedule/schedulecmd"
	"github.com/go-tenon/tenon/v2/search"
	"github.com/go-tenon/tenon/v2/search/searchcmd"
	"github.com/go-tenon/tenon/v2/settings"
	"github.com/go-tenon/tenon/v2/sheet/exports"
	"github.com/go-tenon/tenon/v2/telemetry"

	"agents-desk/internal/conversation"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/tenant"
	"agents-desk/internal/widget"
	"agents-desk/locales"
	"agents-desk/migrations"
)

// Config 是应用的配置：config/app.yaml。
type Config struct {
	HTTP         httpx.Config      `yaml:"http"`
	Logs         logging.Config    `yaml:"logs"`
	Telemetry    telemetry.Config  `yaml:"telemetry"`
	Database     database.Config   `yaml:"database"`
	OpsDSN       string            `yaml:"ops_dsn"` // 可选：只读排障数据库连接串（建议使用 pg_read_all_data 角色）；留空时复用主库并在只读事务中执行
	NATS         natsx.Config      `yaml:"nats"`
	Queue        queue.Config      `yaml:"queue"`
	Crypt        crypt.Config      `yaml:"crypt"`
	Hashing      hashing.Config    `yaml:"hashing"`
	AdminToken   apitoken.Config   `yaml:"admin_token"`   // 平台管理员登录 token 的有效期
	MemberToken  apitoken.Config   `yaml:"member_token"`  // 工作区成员登录 token 的有效期
	ContactToken apitoken.Config   `yaml:"contact_token"` // 客户在聊天插件中的令牌的有效期
	Filesystem   filesystem.Config `yaml:"filesystem"`    // 上传的文件（头像、附件等）：本地目录或 S3
	Imgproxy     imgproxy.Config   `yaml:"imgproxy"`      // 图片缩略图服务，未配置 url 时返回原图地址
	Schedule     schedule.Config   `yaml:"schedule"`      // 定时任务
	DevServers   map[string]string `yaml:"dev_servers"`   // 各前端开发服务器的地址，按前端的名称（apps 中的目录名）；只在 tenon dev 时有值，它把地址写入 .tenon/dev.yaml，页面请求转给对应的开发服务器
}

// SetDefaults 给出开发时的对外地址与默认遥测服务名。
func (c *Config) SetDefaults() {
	if c.HTTP.PublicURL == "" {
		c.HTTP.PublicURL = "http://localhost:8081"
	}
	if c.Telemetry.Service == "" {
		c.Telemetry.Service = "agents-desk"
	}
}

// Validate 要求配置对外地址，格式由 httpx.Config.Validate 检查。
func (c Config) Validate() error {
	_, err := c.HTTP.BaseURL()
	return err
}

func main() {
	root := command.Root("agents-desk", "agents-desk")
	root.AddCommand(
		command.Serve(openChecked, parts),
		command.Config[Config](),
		httpcmd.Health(func(cfg Config) httpx.Config { return cfg.HTTP }),
		migrateCommand(),
	)
	// 只依赖数据库的运维命令：不连 NATS。
	root.AddCommand(command.Bind(openDB, func(a *App) []*cobra.Command {
		return []*cobra.Command{
			platformadmin.Commands(a.db, a.roles, a.adminLogins, a.adminTokens),
		}
	})...)
	// 需要数据库和 NATS 等全部资源的命令：声明时 App 是零值，执行其中一个命令时才调用 open 装配。
	root.AddCommand(command.Bind(open, func(a *App) []*cobra.Command {
		return []*cobra.Command{
			doctorcmd.New(a.doctor()...),
			queuecmd.New(a.db, queuecmd.WithJetStream(a.nc, a.cfg.Queue)),
			schedulecmd.New(a.tasks),
			searchcmd.New(a.db, conversation.SearchIndex),
			seedCommand(a.db, a.roles, a.adminLogins, a.memberLogins, a.files, a.crypt, tenant.Addresses{PublicURL: a.cfg.HTTP.PublicURL}, a.channels, a.downstream()),
			devCommands(a),
		}
	})...)
	// openapi、routes、client 用默认配置和没有打开资源的 App 构造同一套路由，从中读取路由表和接口定义；
	// 翻译文件交给 client 命令，枚举、资源和权限的显示文字来自其中。
	root.AddCommand(httpcmd.Commands(docRouter, httpcmd.Translations(locales.FS))...)
	// 命令失败时，业务错误按应用的翻译文件显示提示和错误码。
	command.Execute(root, command.Languages(i18n.MustNew("zh-CN", locales.FS)))
}

// devCommands 返回开发用的命令组 dev：以客户的身份发消息（dev message），签名聊天插件的用户身份（dev user-token）。
func devCommands(a *App) *cobra.Command {
	dev := conversation.Commands(a.db, a.channels, a.downstream())
	dev.AddCommand(widget.UserTokenCommand(a.db, a.crypt))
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

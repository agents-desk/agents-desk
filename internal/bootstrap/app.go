package bootstrap

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/nats-io/nats.go"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/natsbroadcast"
	"github.com/go-tenon/tenon/v2/cleanup"
	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/local"
	"github.com/go-tenon/tenon/v2/filesystem/s3"
	"github.com/go-tenon/tenon/v2/hashing"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/imgproxy"
	"github.com/go-tenon/tenon/v2/lock"
	"github.com/go-tenon/tenon/v2/lock/pglock"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/mail"
	"github.com/go-tenon/tenon/v2/natsx"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/outbound"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"
	"github.com/go-tenon/tenon/v2/realtime"
	"github.com/go-tenon/tenon/v2/realtime/natspresence"
	"github.com/go-tenon/tenon/v2/settings"
	"github.com/go-tenon/tenon/v2/sheet/exports"
	"github.com/go-tenon/tenon/v2/telemetry"

	"agents-desk/internal/adminnotify"
	"agents-desk/internal/agent"
	"agents-desk/internal/auth"
	"agents-desk/internal/automation"
	"agents-desk/internal/business"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/emails"
	"agents-desk/internal/file"
	"agents-desk/internal/flags"
	"agents-desk/internal/llm"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/platformsettings"
	"agents-desk/internal/telegram"
	"agents-desk/internal/tgaccount"
	"agents-desk/internal/translation"
	"agents-desk/internal/wecom"
	"agents-desk/internal/widget"
)

// infraDeps 聚合进程级基础设施依赖：数据库、NATS、广播、锁、文件存储、导出与可观测性。
type infraDeps struct {
	db          *bun.DB
	opsDB       *bun.DB                // 只读运维排障数据库连接池；未配置 ops_dsn 时与 db 相同
	nc          *nats.Conn             // NATS 连接
	tel         *telemetry.Providers   // OpenTelemetry 指标、链路和日志提供方；离线构造路由时为 nil
	hub         *broadcast.Hub         // 经 NATS 把消息送到每个实例：实时推送
	creds       *broadcast.Credentials // 凭据撤销、管理员停用时通知长连接立即复查
	presence    realtime.PresenceStore // 保存会话频道的在线成员（谁正在看），所有实例共用 NATS 存储
	locker      *lock.Locker           // 多实例分布式锁：协调翻译、自动化和长连接渠道的互斥执行
	files       *filesystem.Service    // 上传的文件：头像、会话附件与导出文件等
	images      *imgproxy.Proxy        // 图片缩略图地址生成；未配置 url 时返回原图地址
	ops         *operation.Service     // 后台长任务状态与进度
	exporter    *exports.Service       // 后台表格导出服务
	defaultDisk filesystem.Disk        // 默认文件存储磁盘，用于运行环境自检
	s3Disk      *s3.Disk               // S3 磁盘，用于检查 public_url、直传 CORS 与条件写入
	localDisk   *local.Disk            // 本地磁盘，在 /storage/ 下提供访问；未配置时为空
	queueAdmin  *queue.Admin           // JetStream 队列管理端；离线构造路由时为 nil
}

// authDeps 聚合认证、授权与加密依赖。
type authDeps struct {
	roles         *authz.Store    // 平台和各租户的角色与权限
	adminLogins   *login.Realm    // 平台管理员的邮箱和密码
	adminTokens   *apitoken.Store // 平台管理员的登录 token
	memberLogins  *login.Realm    // 工作区成员的邮箱和密码
	memberTokens  *apitoken.Store // 工作区成员的登录 token
	contactTokens *apitoken.Store // 客户（联系人）在聊天插件中的令牌
	crypt         *crypt.Crypt    // 应用密钥：加密保存聊天插件密钥与平台密钥设置
}

// settingsDeps 聚合平台和租户配置组及功能开关存储。
type settingsDeps struct {
	general        *settings.Group[platformsettings.General] // 平台常规设置
	mail           *settings.Group[platformsettings.Mail]    // 平台邮件服务设置
	attachments    *settings.Group[file.AttachmentPolicy]    // 平台附件大小与数量策略设置
	tgCredentials  *settings.Group[tgaccount.Credentials]    // 各工作区独立的 Telegram MTProto 凭据与代理设置
	llm            *settings.Group[llm.Settings]             // 模型接口的平台设置
	translation    *settings.Group[translation.Settings]     // 各工作区的翻译设置：语气、术语表
	businessPolicy *settings.Group[business.Policy]          // 各工作区的商务沟通默认策略与配额
	features       *feature.Store                            // 平台功能开关与灰度规则
}

// channelDeps 聚合渠道连接器、长连接渠道运行器与外部媒体并发拉取管理器。
type channelDeps struct {
	registry     channel.Registry                // 各种渠道的连接器
	runners      []channel.Runner                // 长连接类渠道的后台运行器（如 Telegram 个人号、企业微信智能机器人）
	telegram     *telegram.Client                // 调用 Telegram Bot API 的客户端
	tgAccounts   *tgaccount.Manager              // 成员 Telegram 个人号（纯 Go MTProto）管理器
	wecomBots    *wecom.Manager                  // 企业微信智能机器人（WebSocket 长连接）管理器
	mediaFetcher *conversation.MediaFetchManager // 托管的外部媒体按需并发下载管理器（支持实时进度与取消）
}

// aiDeps 聚合模型客户端、翻译服务与 AI Agent 运行时。
type aiDeps struct {
	llmHTTP    *http.Client            // 统一模型网关 HTTP 客户端（支持内网自托管与系统代理）
	translator *translation.Translator // 调用模型识别语言和翻译
	agentSvc   *agent.Service          // 统一托管于 tenon/ai/chat 的 AI Agent 运行时服务
}

// notifyDeps 聚合邮件模板、动态发信器、限流器与平台管理员告警通知器。
type notifyDeps struct {
	emailTemplates     *mail.Templates                 // 嵌入的双语邮件模板
	mailer             *platformsettings.DynamicMailer // 动态读取 Resend 设置的邮件发送器
	offlineMailLimiter ratelimit.Limiter               // 离线访客回复邮件提醒冷却限流器
	alertNotifier      *adminnotify.AlertNotifier      // 平台管理员主动告警通知器（含冷却防风暴）
}

// App 是进程中各部分共用的资源，每个进程只装配一次。
type App struct {
	cfg      Config
	infra    infraDeps
	auth     authDeps
	settings settingsDeps
	channels channelDeps
	ai       aiDeps
	notify   notifyDeps
	down     conversation.Downstream // 会话变更下游通知与投递配置，在 Open 中一次性装配
}

// buildDownstream 构造会话变更时通知的下游配置：消息外发、翻译、自动化、AI 触发、成员推送、客户推送、离线邮件提醒与渠道扩展回调。
func (a *App) buildDownstream() conversation.Downstream {
	down := conversation.Downstream{
		Sinks: []conversation.Sink{
			{Topic: conversation.DeliverTopic, Accept: conversation.Delivers},
			{Topic: translation.Topic, Accept: translation.Accepts, OnEdit: true},
			{Topic: translation.TicketBroadcastTopic, Accept: translation.Broadcasts},
			{Topic: automation.Topic, Accept: automation.Accepts},
			{Topic: agent.Topic, Accept: agent.Triggers},
		},
		Hub:      a.infra.hub,
		Roles:    a.auth.roles,
		Registry: a.channels.registry,
		Media: conversation.Media{
			Files:           a.infra.files,
			Images:          a.infra.images,
			Attachments:     a.settings.attachments,
			ServerMaxUpload: a.cfg.Filesystem.MaxUploadSize,
		},
	}
	if a.infra.hub != nil {
		down.ContactPush = widget.Push(a.infra.hub)
	}
	if a.infra.db != nil && a.notify.mailer != nil && a.notify.emailTemplates != nil {
		down.NotifyOfflineReply = widget.NewOfflineReplyNotifier(widget.OfflineReplyDeps{
			Mailer:    a.notify.mailer,
			Templates: a.notify.emailTemplates,
			General:   a.settings.general,
			Limiter:   a.notify.offlineMailLimiter,
			PublicURL: a.cfg.HTTP.PublicURL,
		})
	}
	if a.auth.contactTokens != nil {
		tokens := a.auth.contactTokens
		down.RevokeContactTokens = func(ctx context.Context, tx database.Tx, _ string, contactID string) error {
			_, err := tokens.WithDB(tx).RevokeSubject(ctx, identity.Ref{Type: contact.Type, ID: contactID})
			return errors.Wrap(err, "revoke contact tokens")
		}
	}
	if a.notify.alertNotifier != nil {
		down.OnDeadAlert = a.notify.alertNotifier.NotifyDeadJob
	}
	if a.ai.agentSvc != nil {
		down.OnGenerationCanceled = a.ai.agentSvc.CancelRun
	}
	if a.channels.tgAccounts != nil {
		down.HistoryLoader = a.channels.tgAccounts
		down.MuteSyncer = a.channels.tgAccounts
		down.BotCommandsLoader = a.channels.tgAccounts
	}
	if a.channels.mediaFetcher != nil {
		down.MediaFetcher = a.channels.mediaFetcher
	}
	if a.infra.db != nil && a.ai.translator != nil {
		down.AutoTranslate = translation.AutoTranslateFunc(a.infra.db, a.ai.translator, translation.NewIncoming(a.infra.db, a.infra.locker, a.ai.translator, down))
	}
	return down
}

// downstream 返回已装配的会话下游配置；离线构造路由（DocRouter）时按当前字段即时构造。
func (a *App) downstream() conversation.Downstream {
	if len(a.down.Sinks) > 0 {
		return a.down
	}
	return a.buildDownstream()
}

// openBase 安装可观测性与日志器并打开主数据库连接，供完整装配与纯数据库运维命令共用。
func openBase(ctx context.Context, cfg Config, stack *cleanup.Stack) (*telemetry.Providers, *bun.DB, error) {
	tel, err := telemetry.Open(ctx, cfg.Telemetry)
	if err != nil {
		return nil, nil, err
	}
	stack.MustAdd("telemetry", tel.Shutdown)
	slog.SetDefault(logging.New(cfg.Logs, logging.Export(tel.Logs)))

	db, err := database.Open(ctx, cfg.Database, database.WithTelemetry(tel.Meters, tel.Tracers))
	if err != nil {
		return nil, nil, err
	}
	stack.MustAdd("database", func(context.Context) error { return db.Close() })
	return tel, db, nil
}

// OpenDB 仅初始化数据库与平台管理员认证存储，不连 NATS，供创建平台管理员与签发排障令牌等命令使用。
func OpenDB(ctx context.Context, cfg Config, stack *cleanup.Stack) (*App, error) {
	tel, db, err := openBase(ctx, cfg, stack)
	if err != nil {
		return nil, err
	}
	keys := crypt.New(cfg.Crypt)
	hasher := hashing.New(cfg.Hashing)
	roles := authz.NewStore(db, auth.Catalog)
	if err := auth.EnsureRoles(ctx, roles); err != nil {
		return nil, err
	}
	every15 := ratelimit.Config{Rate: 5, Interval: 15 * time.Minute, Burst: 5}
	adminLogins := login.New(db, login.Options{
		Type:     platformadmin.Type,
		Hasher:   hasher,
		Crypt:    keys,
		Policy:   login.Policy{PasswordKinds: []string{login.KindEmail}},
		Resolve:  platformadmin.Resolve(db, roles),
		Attempts: pglimit.New(db, "login:platform_admin:attempts", every15),
		Sends:    pglimit.New(db, "login:platform_admin:sends", every15),
	})
	return &App{
		cfg:   cfg,
		infra: infraDeps{db: db, tel: tel},
		auth: authDeps{
			roles:       roles,
			adminLogins: adminLogins,
			adminTokens: apitoken.NewStore(db, cfg.AdminToken),
			crypt:       keys,
		},
	}, nil
}

// OpenChecked 打开全部运行资源后执行启动前自检，serve 命令用它，环境不满足要求时拒绝启动。
func OpenChecked(ctx context.Context, cfg Config, stack *cleanup.Stack) (*App, error) {
	app, err := Open(ctx, cfg, stack)
	if err != nil {
		return nil, err
	}
	return app, doctor.Require(ctx, app.doctor()...)
}

// Open 安装可观测性与日志器，连接 PostgreSQL 和 NATS，确保预置的角色存在，创建账号、权限和设置的存储。
// serve 和需要资源的命令执行时调用它，登记到 stack 的资源在进程退出时按相反顺序关闭。
func Open(ctx context.Context, cfg Config, stack *cleanup.Stack) (*App, error) {
	tel, db, err := openBase(ctx, cfg, stack)
	if err != nil {
		return nil, err
	}

	opsDB := db
	if cfg.OpsDSN != "" {
		opsDB, err = database.Open(ctx, database.Config{DSN: cfg.OpsDSN, MaxConns: 2},
			database.ReadOnly(), database.Name("ops"), database.WithTelemetry(tel.Meters, tel.Tracers))
		if err != nil {
			return nil, err
		}
		stack.MustAdd("ops_database", func(context.Context) error { return opsDB.Close() })
	}

	nc, err := natsx.Connect(cfg.NATS, "agents-desk")
	if err != nil {
		return nil, err
	}
	stack.MustAdd("nats", func(context.Context) error {
		nc.Close()
		return nil
	})
	// 广播：会话的变化经它推送给各实例上的实时连接。登记在 NATS 之后，退出时先于 NATS 关闭
	hub := broadcast.New(natsbroadcast.New(nc, "agents-desk.broadcast"))
	stack.MustAdd("broadcast", func(context.Context) error { return hub.Close() })
	creds := broadcast.NewCredentials(hub)
	presence, err := natspresence.New(ctx, nc, natspresence.Options{Bucket: "agents_desk_presence"})
	if err != nil {
		return nil, err
	}

	keys := crypt.New(cfg.Crypt) // 派生登录验证码的密钥，加密保存聊天插件密钥与平台密钥设置
	hasher := hashing.New(cfg.Hashing)
	roles := authz.NewStore(db, auth.Catalog, authz.Credentials(creds))
	if err := auth.EnsureRoles(ctx, roles); err != nil {
		return nil, err
	}
	emailTemplates, err := emails.NewTemplates()
	if err != nil {
		return nil, err
	}
	generalSettings := platformsettings.NewGeneralGroup(db)
	mailSettings := platformsettings.NewMailGroup(db, keys)
	attachmentsSettings := platformsettings.NewAttachmentsGroup(db)
	mailer := platformsettings.NewDynamicMailer(mailSettings)
	// 每个邮箱 15 分钟内最多输错 5 次密码，计数保存在数据库中，所有实例共享。两套账号各自计数。
	every15 := ratelimit.Config{Rate: 5, Interval: 15 * time.Minute, Burst: 5}
	sendCode := emails.NewResetCodeSender(emailTemplates, mailer, func(ctx context.Context) (string, string, error) {
		gen, err := generalSettings.Get(ctx)
		if err != nil {
			return "", "", err
		}
		return gen.SiteName, string(gen.DefaultLanguage), nil
	})
	issuerFor := func(ctx context.Context) string {
		gen, err := generalSettings.Get(ctx)
		if err != nil {
			return ""
		}
		return gen.SiteName
	}
	adminLogins := login.New(db, login.Options{
		Type:      platformadmin.Type,
		Hasher:    hasher,
		Crypt:     keys,
		Issuer:    platformsettings.GeneralDefaults.SiteName,
		IssuerFor: issuerFor,
		PolicyFor: func(ctx context.Context) (login.Policy, error) {
			gen, err := generalSettings.Get(ctx)
			if err != nil {
				return login.Policy{}, err
			}
			return login.Policy{
				PasswordKinds:    []string{login.KindEmail},
				RequireTwoFactor: gen.RequireAdminTwoFactor,
			}, nil
		},
		Send:     sendCode,
		Resolve:  platformadmin.Resolve(db, roles), // 登录成功、签发 token 之前检查停用
		Attempts: pglimit.New(db, "login:platform_admin:attempts", every15),
		Sends:    pglimit.New(db, "login:platform_admin:sends", every15),
	})
	memberLogins := login.New(db, login.Options{
		Type:      member.Type,
		Hasher:    hasher,
		Crypt:     keys,
		Issuer:    platformsettings.GeneralDefaults.SiteName,
		IssuerFor: issuerFor,
		PolicyFor: func(ctx context.Context) (login.Policy, error) {
			gen, err := generalSettings.Get(ctx)
			if err != nil {
				return login.Policy{}, err
			}
			return login.Policy{
				PasswordKinds:    []string{login.KindEmail},
				RequireTwoFactor: gen.RequireMemberTwoFactor,
			}, nil
		},
		Send:     sendCode,
		Resolve:  member.Resolve(db, roles), // 登录成功、签发 token 之前检查停用
		Attempts: pglimit.New(db, "login:member:attempts", every15),
		Sends:    pglimit.New(db, "login:member:sends", every15),
	})

	// 上传的文件：打开配置了的磁盘（本地目录、S3），交给文件服务。
	disks := map[string]filesystem.Disk{}
	var localDisk *local.Disk
	if cfg.Filesystem.Disks.Local.Root != "" {
		if localDisk, err = local.Open(cfg.Filesystem.Disks.Local); err != nil {
			return nil, err
		}
		stack.MustAdd("files:local", func(context.Context) error { return localDisk.Close() })
		disks["local"] = localDisk
	}
	var s3Disk *s3.Disk
	if cfg.Filesystem.Disks.S3.Bucket != "" {
		s3Disk, err = s3.Open(ctx, cfg.Filesystem.Disks.S3)
		if err != nil {
			return nil, err
		}
		disks["s3"] = s3Disk
	}
	files, err := filesystem.New(db, cfg.Filesystem, disks)
	if err != nil {
		return nil, err
	}
	images, err := imgproxy.New(cfg.Imgproxy)
	if err != nil {
		return nil, err
	}
	tgCredentials := tgaccount.NewCredentialsGroup(db, keys)
	llmSettings := llm.NewGroup(db, keys)
	translationSettings := translation.NewGroup(db)
	businessPolicy := business.NewPolicyGroup(db)
	featureStore := flags.NewStore(db)
	ops := operation.New(db)
	exporter := exports.New(db, ops, files)

	locker := lock.New(pglock.New(db))
	tgClient := telegram.NewClient(outbound.New(outbound.Options{Timeout: 2 * time.Minute}))
	bizGuard := business.NewPolicyGuard(db, businessPolicy, featureStore, tgCredentials)
	tgMgr := tgaccount.NewManager(db, keys, files, tgCredentials, nil,
		tgaccount.WithLocker(locker),
		tgaccount.WithNATS(nc),
		tgaccount.WithHub(hub),
		tgaccount.WithPolicyChecker(bizGuard.CheckConnectTelegram),
	)
	wecomMgr := wecom.NewManager(db, keys, files, locker, nc)
	// 模型网关由平台管理员配置，使用标准 HTTP 客户端（支持内网自托管网关、系统代理及流式 SSE 长响应，由调用上下文控制超时）
	llmHTTP := &http.Client{}
	llmClient := llm.NewClient(db, llmSettings, llmHTTP)
	tr := translation.NewTranslator(db, llmClient, translationSettings)
	tr.SetBusinessPolicy(businessPolicy)
	tr.SetFeatures(featureStore)
	agentSvc := agent.NewService(db, conversation.Downstream{}, hub, locker, llmClient, translationSettings)
	stack.MustAdd("ai", agentSvc.Shutdown)

	app := &App{
		cfg: cfg,
		infra: infraDeps{
			db: db, opsDB: opsDB, nc: nc, tel: tel, hub: hub, creds: creds, presence: presence, locker: locker,
			files: files, images: images, ops: ops, exporter: exporter,
			defaultDisk: disks[cfg.Filesystem.DefaultDisk], s3Disk: s3Disk, localDisk: localDisk,
			queueAdmin: queue.NewAdmin(nc, cfg.Queue),
		},
		auth: authDeps{
			roles:         roles,
			adminLogins:   adminLogins,
			adminTokens:   apitoken.NewStore(db, cfg.AdminToken, apitoken.Credentials(creds)),
			memberLogins:  memberLogins,
			memberTokens:  apitoken.NewStore(db, cfg.MemberToken, apitoken.Credentials(creds)),
			contactTokens: apitoken.NewStore(db, cfg.ContactToken, apitoken.Credentials(creds)),
			crypt:         keys,
		},
		settings: settingsDeps{
			general: generalSettings, mail: mailSettings, attachments: attachmentsSettings,
			tgCredentials: tgCredentials, llm: llmSettings, translation: translationSettings,
			businessPolicy: businessPolicy, features: featureStore,
		},
		channels: channelDeps{
			registry:   buildChannelRegistry(hub, keys, files, tgClient, tgMgr, wecomMgr),
			runners:    []channel.Runner{tgMgr, wecomMgr},
			telegram:   tgClient,
			tgAccounts: tgMgr,
			wecomBots:  wecomMgr,
		},
		ai: aiDeps{
			llmHTTP:    llmHTTP,
			translator: tr,
			agentSvc:   agentSvc,
		},
		notify: notifyDeps{
			emailTemplates:     emailTemplates,
			mailer:             mailer,
			offlineMailLimiter: pglimit.New(db, "mail:offline_reply", ratelimit.Config{Rate: 1, Interval: 15 * time.Minute, Burst: 1}),
			alertNotifier:      adminnotify.NewAlertNotifier(db, hub, pglimit.New(db, "admin:alert", ratelimit.Config{Rate: 1, Interval: 15 * time.Minute, Burst: 1})),
		},
	}
	app.down = app.buildDownstream()
	app.channels.mediaFetcher = conversation.NewMediaFetchManager(db, app.channels.registry, app.down, nc, 0)
	app.down.MediaFetcher = app.channels.mediaFetcher
	agentSvc.SetDownstream(app.down)
	recv := conversation.NewReceive(db, app.channels.registry, app.down)
	tgMgr.SetReceive(recv)
	wecomMgr.SetReceive(recv)
	return app, nil
}

// buildChannelRegistry 返回各种渠道的连接器：内置测试渠道、网页聊天插件、个人网页商务沟通链接、Telegram 机器人、Telegram 个人号和企业微信智能机器人。
func buildChannelRegistry(hub *broadcast.Hub, keys *crypt.Crypt, files *filesystem.Service, tgClient *telegram.Client, tgMgr *tgaccount.Manager, wecomMgr *wecom.Manager) channel.Registry {
	r := channel.DefaultRegistry()
	widgetConn := widget.NewConnector(hub)
	r[channel.Widget] = widgetConn
	r[channel.BusinessLink] = widgetConn
	r[channel.Telegram] = telegram.NewConnector(keys, files, tgClient)
	if tgMgr != nil {
		r[channel.TelegramAccount] = tgMgr.Connector()
	}
	if wecomMgr != nil {
		r[channel.WeCom] = wecomMgr.Connector()
	}
	return r
}

// Parts 是常驻进程的运行部分：serve 运行全部部分，serve http、serve worker、serve scheduler 只运行指定部分。
func Parts(a *App) []command.Part {
	return []command.Part{
		{Name: "http", Short: "接口和页面", Start: a.serveHTTP},
		{Name: "worker", Short: "处理队列任务", Start: a.worker},
		{Name: "scheduler", Short: "定时任务", Start: a.scheduler},
	}
}

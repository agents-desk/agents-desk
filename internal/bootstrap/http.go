package bootstrap

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/command/httpcmd"
	"github.com/go-tenon/tenon/v2/config"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/frontend"
	"github.com/go-tenon/tenon/v2/health"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/natsx"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/savedview"

	"agents-desk/apps"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/macro"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/team"
	"agents-desk/internal/tenant"
	"agents-desk/internal/widget"
	"agents-desk/locales"
)

// serveHTTP 装配 HTTP 服务，返回运行它的函数。apps 中的前端由 frontend.Host 按挂载路径提供：只在浏览器中渲染的前端
// 由 Go 直接返回页面；服务端渲染的前端由 Go 托管的 SSR 进程渲染，它们渲染时经内部 socket 调用同一组路由。
// /t/{slug}/realtime 是工作区端的实时连接（WebSocket），成员在其中订阅自己的个人频道；/w/{channel}/realtime 是聊天窗口的
// 实时连接，客户在其中订阅自己的频道，收到成员的回复。
func (a *App) serveHTTP(d *command.Daemon) (func(context.Context) error, error) {
	feOpts := frontend.Options{
		DevServers: a.cfg.DevServers,
		CSP:        a.pageCSP,
		Telemetry:  a.cfg.Telemetry,
	}
	if a.infra.tel != nil {
		feOpts.MeterProvider = a.infra.tel.Meters
	}
	pages, err := frontend.New(apps.Dist, feOpts)
	if err != nil {
		return nil, err
	}
	rt, err := a.newRealtime()
	if err != nil {
		return nil, err
	}
	widgetRT, err := a.newWidgetRealtime()
	if err != nil {
		return nil, err
	}
	router := a.routes(pages.Handler())
	router.With(tenant.Middleware(a.infra.db)).Handle("/t/{slug}/realtime", rt.Handler())
	router.With(widget.Middleware(a.infra.db)).Handle("/w/{channel}/realtime", widgetRT.Handler())
	pages.SetAPI(router)
	ln, err := d.Listen("tcp", a.cfg.HTTP.Addr)
	if err != nil {
		return nil, err
	}
	if a.channels.mediaFetcher != nil {
		if err := a.channels.mediaFetcher.StartCancelListener(); err != nil {
			return nil, err
		}
	}
	serveOpts := httpcmd.ServeOptions(d)
	return func(ctx context.Context) error {
		err := pages.Run(ctx, func(ctx context.Context) error {
			return httpx.Serve(ctx, a.cfg.HTTP, ln, router, serveOpts...)
		})
		var fetchShutdownErr error
		if a.channels.mediaFetcher != nil {
			shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			fetchShutdownErr = a.channels.mediaFetcher.Shutdown(shutCtx)
			cancel()
		}
		// 先排空在途媒体拉取并断开实时连接，广播随后在退出时关闭
		return errors.Join(err, fetchShutdownErr, rt.Shutdown(context.WithoutCancel(ctx)), widgetRT.Shutdown(context.WithoutCancel(ctx)))
	}, nil
}

// routes 是应用的全部路由：存活和就绪检查，/admin/api 下管理员端的接口，/api 下成员账号的接口，/t/{slug}/api 下
// 工作区的接口，/w/{channel}/api 下聊天窗口的接口，其余路径是页面（pages）。
// 它只保存 App 的字段、处理请求时才使用，所以 DocRouter 可以用没有打开资源的 App 调用它。
func (a *App) routes(pages http.Handler) chi.Router {
	router := chi.NewRouter()
	if a.infra.tel != nil {
		router.Use(httpx.Telemetry(a.infra.tel.Meters, a.infra.tel.Tracers))
	}
	router.Use(httpx.Defaults(a.cfg.HTTP,
		httpx.Languages(i18n.MustNew("zh-CN", locales.FS)),
		httpx.BodyLimitFor(a.bodyLimitFor),
		httpx.WithContext(database.TrackPrimary),
	)...)
	router.Get("/livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	router.Handle("/readyz", httpx.Ready(httpx.ReadyOptions{
		Checks: []health.Check{
			{Name: "database", Ping: func(ctx context.Context) error { return a.infra.db.PingContext(ctx) }},
			{Name: "nats", Ping: func(ctx context.Context) error { return natsx.Ping(a.infra.nc)(ctx) }},
		},
	}))

	addr := tenant.Addresses{PublicURL: a.cfg.HTTP.PublicURL}
	memberHooks := a.memberHooks()

	a.registerAdminRoutes(router, addr, memberHooks)
	a.registerOpsMCP(router)
	a.registerMemberRoutes(router, addr)
	a.registerTenantRoutes(router, memberHooks)
	a.registerWidgetRoutes(router)

	// 本地磁盘中上传的文件（头像等），地址是 filesystem.disks.local.public_url。
	if a.infra.localDisk != nil {
		router.Handle("/storage/*", a.infra.localDisk)
	}
	if pages != nil {
		router.Handle("/*", pages)
	}
	return router
}

// DocRouter 用默认配置和没有打开任何资源的 App 构造路由，openapi、routes、client 命令用它。
func DocRouter() chi.Routes {
	return (&App{cfg: config.Default[Config]()}).routes(nil)
}

// memberHooks 返回成员离开工作区后在同一事务中执行的清理钩子：交接未关闭会话、停用个人商务渠道、清理联系人归属、移出团队收件箱，
// 并一并清理个人快捷回复和个人视图。
func (a *App) memberHooks() member.Hooks {
	removeViews := func(ctx context.Context, tx database.Tx, tenantID, memberID string) error {
		return savedview.DeleteByOwner(ctx, tx, tenantID, identity.Ref{Type: member.Type, ID: memberID})
	}
	return member.Hooks{Removed: []member.RemovedHook{
		conversation.OnMemberLeft(a.downstream()),
		channel.OnMemberRemoved,
		contact.OnMemberRemoved,
		team.OnMemberRemoved,
		macro.OnMemberRemoved,
		removeViews,
	}}
}

// pageCSP 是页面的内容安全策略：从框架默认策略出发，放行本地预览（blob:）、imgproxy / 文件存储公开域名作为图片和音视频媒体来源，
// 以及 S3 客户端直传目标源作为 connect-src；聊天窗口的页面（/widget/?channel=<id>）按允许嵌入的网站生成 frame-ancestors。
func (a *App) pageCSP(r *http.Request, nonce string) string {
	p := frontend.DefaultPolicy(nonce)
	p.AddImgSrc("blob:", frontend.Origin(a.cfg.Imgproxy.URL))
	p.AddMediaSrc("'self'", "blob:")
	for _, origin := range a.cfg.Filesystem.MediaOrigins() {
		p.AddImgSrc(origin)
		p.AddMediaSrc(origin)
	}
	p.AddConnectSrc(a.cfg.Filesystem.UploadOrigins()...)
	p.AddTelemetry(a.cfg.Telemetry.Browser)
	if r.URL.Path != "/widget" && !strings.HasPrefix(r.URL.Path, "/widget/") {
		return p.String()
	}
	// 预览路由（/widget/preview）仅允许同源工作区设置工作台以 iframe 嵌入。
	if r.URL.Path == "/widget/preview" || r.URL.Path == "/widget/preview/" {
		p.FrameAncestors = []string{"'self'"}
		return p.String()
	}
	ancestors, err := widget.FrameAncestors(r.Context(), a.infra.db, r.URL.Query().Get("channel"))
	if err != nil {
		slog.ErrorContext(r.Context(), "load widget frame ancestors", "error", err)
		return p.String()
	}
	p.FrameAncestors = strings.Fields(ancestors)
	return p.String()
}

// apiTimeout 为普通接口应用配置超时，并为大文件上传/拉取与导出下载接口放宽请求上下文超时。
func (a *App) apiTimeout() func(http.Handler) http.Handler {
	normal := httpx.Timeout(a.cfg.HTTP.Timeout)
	longDur := max(a.cfg.HTTP.Timeout.Duration, 120*time.Second)
	long := httpx.Timeout(httpx.TimeoutConfig{Duration: longDur})
	return func(next http.Handler) http.Handler {
		nHandler := normal(next)
		lHandler := long(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isLongMediaOrExportRequest(r) {
				lHandler.ServeHTTP(w, r)
				return
			}
			nHandler.ServeHTTP(w, r)
		})
	}
}

// isLongMediaOrExportRequest 判断请求是否为耗时较长的文件上传或报表导出下载。
func isLongMediaOrExportRequest(r *http.Request) bool {
	p := r.URL.Path
	switch r.Method {
	case http.MethodPost:
		return strings.HasSuffix(p, "/files")
	case http.MethodGet:
		return strings.HasSuffix(p, "/reports/export")
	default:
		return false
	}
}

// bodyLimitFor 为文件上传接口（POST .../files）放宽请求体上限至 MaxUploadSize + 512 KiB，其余接口沿用默认 1 MiB 上限。
func (a *App) bodyLimitFor(r *http.Request) int64 {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files") {
		return int64(a.cfg.Filesystem.MaxUploadSize) + 512<<10
	}
	return 0
}

// memberImpersonation 返回工作区端允许平台管理员代为登录的策略：操作者必须未停用且在平台域拥有 tenants:impersonate 权限。
func (a *App) memberImpersonation() *identity.Impersonation {
	return &identity.Impersonation{
		Actors:      identity.Accounts{platformadmin.Type: platformadmin.Resolve(a.infra.db, a.auth.roles)},
		Permissions: []string{string(auth.TenantsImpersonate)},
	}
}

// authIPRateLimit 为登录、忘记密码与重设密码接口按客户端 IP 施加防撞库和防邮件轰炸限流。
func authIPRateLimit(limiter ratelimit.Limiter) func(http.Handler) http.Handler {
	limited := httpx.RateLimit(limiter, httpx.KeyByIP)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/auth/login") ||
				strings.HasSuffix(r.URL.Path, "/auth/login/two-factor") ||
				strings.HasSuffix(r.URL.Path, "/auth/login/enroll-two-factor") ||
				strings.HasSuffix(r.URL.Path, "/auth/password/forgot") ||
				strings.HasSuffix(r.URL.Path, "/auth/password/reset")) {
				limited(next).ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

package bootstrap

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"

	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/telegram"
	"agents-desk/internal/widget"
)

// registerWidgetRoutes 登记聊天窗口访客端接口（/w/{channel}/api）、商务短链跳转（/c/{code}）与 Telegram Webhook。
func (a *App) registerWidgetRoutes(router chi.Router) {
	down := a.downstream()

	// 聊天窗口接口：widget.Middleware 按路径中的渠道 ID 查出聊天插件与所属工作区，只接受联系人令牌，整组按客户端 IP 限流。
	router.Route("/w/{channel}/api", func(r chi.Router) {
		var widgetLimiter ratelimit.Limiter = ratelimit.NewMemory(a.cfg.HTTP.RateLimit)
		if a.infra.db != nil {
			widgetLimiter = pglimit.New(a.infra.db, "http:widget", a.cfg.HTTP.RateLimit)
		}
		r.Use(a.apiTimeout(), httpx.RateLimit(widgetLimiter, httpx.KeyByIP), widget.Middleware(a.infra.db))
		var passcodeLimiter ratelimit.Limiter
		if a.infra.db != nil {
			passcodeLimiter = pglimit.New(a.infra.db, "widget:passcode:attempts", ratelimit.Config{Rate: 10, Interval: 15 * time.Minute, Burst: 10})
			uploadLimit := httpx.RateLimit(pglimit.New(a.infra.db, "widget:visitor:uploads", ratelimit.Config{Rate: 30, Interval: time.Hour, Burst: 10}), httpx.KeyByIP)
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method == http.MethodPost && (strings.HasSuffix(req.URL.Path, "/files") || strings.HasSuffix(req.URL.Path, "/files/prepare")) {
						uploadLimit(next).ServeHTTP(w, req)
						return
					}
					next.ServeHTTP(w, req)
				})
			})
		}
		api := rest.New(r, rest.Options{
			Title: "agents-desk 聊天插件", Version: "0.1.0", BasePath: "/w/{channel}/api",
			Validate:    a.auth.contactTokens.Validate,
			Tenant:      widget.TenantFromRequest,
			Accounts:    identity.Accounts{contact.Type: widget.Resolve(a.infra.db)},
			Credentials: a.infra.creds,
		})
		widget.RegisterVisitorRoutes(api, api.RequireToken(), a.infra.db, a.auth.crypt, a.auth.contactTokens,
			conversation.NewReceive(a.infra.db, a.channels.registry, down), down, a.cfg.Filesystem.MaxUploadSize,
			widget.VisitorOptions{
				Features:        a.settings.features,
				PasscodeLimiter: passcodeLimiter,
				DefaultCompany: func(ctx context.Context, tenantID string) string {
					if a.settings.businessPolicy == nil {
						return ""
					}
					p, err := a.settings.businessPolicy.Tenant(tenantID).Get(ctx)
					if err != nil {
						return ""
					}
					return p.DefaultCompanyName
				},
			})
	})

	// 网页商务沟通短链：/c/{code} 302 跳转至对应启用中的商务链接聊天页。
	router.With(httpx.Timeout(a.cfg.HTTP.Timeout)).Get("/c/{code}", widget.ShortLinkHandler(a.infra.db))

	// Telegram 机器人 Webhook：接收 Telegram 官方直连或外部业务网关转发的 Update，使用渠道自己的 secret_token 鉴权。
	router.With(httpx.Timeout(a.cfg.HTTP.Timeout)).Post("/webhooks/telegram/{channel}",
		telegram.NewWebhook(a.infra.db, a.auth.crypt, conversation.NewReceive(a.infra.db, a.channels.registry, down), down).ServeHTTP)
}

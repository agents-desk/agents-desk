package bootstrap

import (
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/ratelimit/pglimit"

	"agents-desk/internal/audit"
	"agents-desk/internal/member"
	"agents-desk/internal/platformsettings"
	"agents-desk/internal/tenant"
)

// registerMemberRoutes 登记工作区端的账号级接口（/api）：成员登录、退出、当前账号和所属工作区。
// 只接受成员，会话 cookie 是 __Host-session（代登时优先读 __Host-impersonation），AccountScope 放行锁定在单个工作区的代登凭据并保留 Subject.BoundTenant。
func (a *App) registerMemberRoutes(router chi.Router, addr tenant.Addresses) {
	router.Route("/api", func(r chi.Router) {
		r.Use(a.apiTimeout())
		if a.infra.db != nil {
			r.Use(authIPRateLimit(pglimit.New(a.infra.db, "http:member:auth", ratelimit.Config{Rate: 30, Interval: 15 * time.Minute, Burst: 30})))
		}
		api := rest.New(r, rest.Options{
			Title: "agents-desk", Version: "0.1.0", BasePath: "/api",
			Validate:      a.auth.memberTokens.Validate,
			Accounts:      identity.Accounts{member.Type: member.Resolve(a.infra.db, a.auth.roles)},
			Impersonation: a.memberImpersonation(),
			AccountScope:  true,
			SessionCookie: member.SessionCookie,
			Credentials:   a.infra.creds,
		})
		requireMember := api.RequireToken()
		platformsettings.RegisterPublicRoutes(api, a.settings.general, a.settings.attachments, a.infra.files, a.cfg.Filesystem.MaxUploadSize)
		member.RegisterRoutes(api, requireMember, a.infra.db, a.auth.memberLogins, a.auth.memberTokens, a.infra.files, a.cfg.Filesystem.MaxUploadSize, a.cfg.MemberToken.Lifetime)
		audit.RegisterMemberRoutes(api, requireMember, a.infra.db)
		tenant.RegisterMemberRoutes(api, requireMember, a.infra.db, a.auth.roles, a.infra.files, addr)
	})
}

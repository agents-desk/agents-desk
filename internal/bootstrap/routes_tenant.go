package bootstrap

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/agent"
	"agents-desk/internal/attribute"
	"agents-desk/internal/audit"
	"agents-desk/internal/auth"
	"agents-desk/internal/automation"
	"agents-desk/internal/blockip"
	"agents-desk/internal/business"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/extgroup"
	"agents-desk/internal/file"
	"agents-desk/internal/hours"
	"agents-desk/internal/macro"
	"agents-desk/internal/member"
	"agents-desk/internal/organization"
	"agents-desk/internal/report"
	"agents-desk/internal/role"
	"agents-desk/internal/tag"
	"agents-desk/internal/team"
	"agents-desk/internal/telegram"
	"agents-desk/internal/tenant"
	"agents-desk/internal/tgaccount"
	"agents-desk/internal/tickettype"
	"agents-desk/internal/translation"
	"agents-desk/internal/wecom"
	"agents-desk/internal/widget"
)

// registerTenantRoutes 登记工作区接口（/t/{slug}/api）：tenant.Middleware 按路径中的 slug 查出工作区，业务代码只见到它的 ID（sub.Tenant）。
// 非成员（包括 slug 不存在）返回 404，工作区停用返回 403；权限按当前工作区的域加载。
func (a *App) registerTenantRoutes(router chi.Router, memberHooks member.Hooks) {
	router.Route("/t/{slug}/api", func(r chi.Router) {
		r.Use(a.apiTimeout(), tenant.Middleware(a.infra.db))
		api := rest.New(r, rest.Options{
			Title: "agents-desk 工作区", Version: "0.1.0", BasePath: "/t/{slug}/api",
			Validate:      a.auth.memberTokens.Validate,
			Tenant:        tenant.FromRequest,
			Accounts:      identity.Accounts{member.Type: tenant.Resolve(member.Resolve(a.infra.db, a.auth.roles))},
			Impersonation: a.memberImpersonation(),
			SessionCookie: member.SessionCookie,
			Credentials:   a.infra.creds,
			Permissions:   auth.Catalog,
		})
		require := func(perms ...auth.Permission) func(*huma.Operation) {
			return rest.RequirePermissions(api, perms...)
		}
		down := a.downstream()

		// 工作区基础配置、组织与成员
		tenant.RegisterTenantRoutes(api, require, a.infra.db, a.infra.files, a.settings.features)
		member.RegisterTenantRoutes(api, require, a.infra.db, a.auth.roles, a.auth.memberLogins, a.infra.files, memberHooks, member.TenantRouteOptions{
			Tokens: a.auth.memberTokens,
			Add: member.AddOptions{
				MailConfigured: func(ctx context.Context) (bool, error) {
					if a.notify.mailer == nil {
						return false, nil
					}
					return a.notify.mailer.Configured(ctx)
				},
				Templates: a.notify.emailTemplates,
				PublicURL: a.cfg.HTTP.PublicURL,
			},
		})
		role.RegisterRoutes(api, require, a.infra.db, a.auth.roles)
		hours.RegisterRoutes(api, require, a.infra.db)
		team.RegisterRoutes(api, require, a.infra.db, a.auth.roles, a.auth.memberLogins, a.infra.files)
		audit.RegisterTenantRoutes(api, require, a.infra.db)

		// 客户、标签、属性、工单类型与快捷回复
		contactHooks := conversation.OnContactMerge(down)
		contactHooks.OnNotesUpdated = translation.OnContactNotesUpdated
		contactHooks.Tokens = a.auth.contactTokens
		contact.RegisterRoutes(api, require, a.infra.db, a.infra.hub, a.auth.roles, a.infra.exporter, contactHooks)
		organization.RegisterRoutes(api, require, a.infra.db)
		tag.RegisterRoutes(api, require, a.infra.db)
		attribute.RegisterRoutes(api, require, a.infra.db)
		tickettype.RegisterRoutes(api, require, a.infra.db)
		macro.RegisterRoutes(api, require, a.infra.db, a.auth.roles)

		// 会话、附件、AI 助手、翻译、自动化与风控
		conversation.RegisterHandoverRoute(api, require, a.infra.db, a.auth.roles, memberHooks, down)
		conversation.RegisterRoutes(api, require, a.infra.db, a.channels.registry, down)
		agent.RegisterRoutes(api, require, a.infra.db, a.infra.hub, a.ai.agentSvc)
		file.RegisterAttachmentUpload(api, require(auth.ConversationsReply), a.infra.files, a.cfg.Filesystem.MaxUploadSize, file.AttachmentUploadOptions{
			AllowActive:   true,
			ResolveLimits: down.Media.MemberLimits,
		})
		translation.RegisterRoutes(api, require, a.infra.db, a.ai.translator, translation.NewIncoming(a.infra.db, a.infra.locker, a.ai.translator, down), a.settings.translation)
		automation.RegisterRoutes(api, require, a.infra.db)
		blockip.RegisterRoutes(api, require, a.infra.db)

		// 渠道接入与商务沟通
		channel.RegisterRoutes(api, require, a.infra.db, func(k channel.Kind) {
			if k == channel.WeCom && a.channels.wecomBots != nil {
				a.channels.wecomBots.Wake()
			}
		})
		var copyTranslator widget.CopyTranslator
		if a.ai.translator != nil {
			copyTranslator = a.ai.translator.TranslateFields
		}
		widget.RegisterRoutes(api, require, a.infra.db, a.auth.crypt, a.cfg.HTTP.PublicURL, copyTranslator)
		bizGuard := business.NewPolicyGuard(a.infra.db, a.settings.businessPolicy, a.settings.features, a.settings.tgCredentials)
		widget.RegisterBusinessLinkRoutes(api, require, a.infra.db, a.cfg.HTTP.PublicURL, widget.BusinessLinkHooks{
			CheckCreate: bizGuard.CheckCreateLink,
			DefaultIntake: func(ctx context.Context, tenantID string) bool {
				if a.settings.businessPolicy == nil {
					return false
				}
				p, err := a.settings.businessPolicy.Tenant(tenantID).Get(ctx)
				return err == nil && p.DefaultRequireIntake
			},
		})
		telegram.RegisterRoutes(api, require, a.infra.db, a.auth.crypt, a.channels.telegram, a.cfg.HTTP.PublicURL)
		wecom.RegisterRoutes(api, require, a.infra.db, a.auth.crypt, a.channels.wecomBots)
		extgroup.RegisterRoutes(api, require, a.infra.db)
		tgaccount.RegisterRoutes(api, require, a.infra.db, a.settings.tgCredentials, a.channels.tgAccounts)
		var onTGChanged func()
		if a.channels.tgAccounts != nil {
			onTGChanged = a.channels.tgAccounts.Wake
		}
		business.RegisterRoutes(api, require, a.infra.db, a.auth.roles, a.infra.files, a.settings.businessPolicy, a.settings.features, a.settings.tgCredentials, down, a.cfg.HTTP.PublicURL, onTGChanged)

		// 报表与导出
		report.RegisterRoutes(api, require, a.infra.db, a.auth.roles, a.infra.files)
		api.HandleHTTP(http.MethodGet, "/reports/export", func(w http.ResponseWriter, r *http.Request, sub identity.Subject) error {
			return report.NewExporter(a.infra.db, a.auth.roles, a.infra.files).ServeHTTP(w, r, sub)
		}, string(auth.ReportsRead))
	})
}

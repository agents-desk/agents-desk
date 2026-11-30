package bootstrap

import (
	"net/http"

	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/realtime"

	"agents-desk/internal/agent"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
	"agents-desk/internal/tenant"
	"agents-desk/internal/widget"
)

// newRealtime 创建工作区端的实时连接，挂在 /t/{slug}/realtime（前面是 tenant.Middleware）。它与工作区的接口使用
// 同一套成员 token、会话 cookie、租户、代为登录策略和权限；成员在其中订阅自己的个人频道（push.Register），以及能看到的会话的频道
// （conversation.RegisterRealtime：谁正在看、谁正在输入）。
func (a *App) newRealtime() (*realtime.Realtime, error) {
	opts := realtime.Options{
		Validate:      a.auth.memberTokens.Validate,
		Accounts:      identity.Accounts{member.Type: tenant.Resolve(member.Resolve(a.infra.db, a.auth.roles))},
		Impersonation: a.memberImpersonation(),
		SessionCookie: member.SessionCookie,
		Credentials:   a.infra.creds,
		Tenant:        func(r *http.Request) string { return tenant.IDFrom(r.Context()) },
		CheckTenant:   tenant.CheckEnabled(a.infra.db),
		Presence:      a.infra.presence,
	}
	if a.infra.tel != nil {
		opts.MeterProvider = a.infra.tel.Meters
	}
	rt, err := realtime.New(a.infra.hub, opts)
	if err != nil {
		return nil, err
	}
	push.Register(rt)
	conversation.RegisterRealtime(rt, a.infra.db)
	agent.RegisterRealtime(rt, a.infra.db)
	return rt, nil
}

// newWidgetRealtime 创建聊天窗口的实时连接，挂在 /w/{channel}/realtime（前面是 widget.Middleware）。它只接受联系人的令牌：
// 聊天窗口在第三方网站的页面中，令牌由 SDK 传入；客户只能订阅自己在这个聊天插件中的频道（widget.RegisterRealtime）。
func (a *App) newWidgetRealtime() (*realtime.Realtime, error) {
	opts := realtime.Options{
		Validate:    a.auth.contactTokens.Validate,
		Accounts:    identity.Accounts{contact.Type: widget.Resolve(a.infra.db)},
		Credentials: a.infra.creds,
		Tenant:      func(r *http.Request) string { return widget.TenantFrom(r.Context()) },
		CheckTenant: tenant.CheckEnabled(a.infra.db),
	}
	if a.infra.tel != nil {
		opts.MeterProvider = a.infra.tel.Meters
	}
	rt, err := realtime.New(a.infra.hub, opts)
	if err != nil {
		return nil, err
	}
	widget.RegisterRealtime(rt, a.infra.db)
	return rt, nil
}

package member

import (
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/account"
)

// RegisterRoutes 注册成员的登录、退出、当前账号、个人资料、修改密码和上传文件。files 保存上传的文件（头像），maxUpload 是单个文件的上限。requireMember 要求成员的登录凭据；lifetime 是浏览器保存会话 cookie 的时长。
func RegisterRoutes(api *rest.API, requireMember func(*huma.Operation), db *bun.DB, logins *login.Realm, tokens *apitoken.Store, files *filesystem.Service, maxUpload filesystem.ByteSize, lifetime time.Duration) {
	s := NewSession(db, logins, tokens, files, lifetime)

	op := huma.Operation{OperationID: "auth-login", Method: http.MethodPost, Path: "/auth/login", Summary: "用邮箱和密码登录"}
	rest.Public()(&op)
	rest.SameOrigin(api)(&op) // 只接受本站页面的登录，防止登录 CSRF
	rest.Register(api, op, s.Login)

	op = huma.Operation{OperationID: "auth-login-two-factor", Method: http.MethodPost, Path: "/auth/login/two-factor", Summary: "提交两步认证动态码或恢复码完成登录", DefaultStatus: http.StatusNoContent}
	rest.Public()(&op)
	rest.SameOrigin(api)(&op)
	rest.Register(api, op, s.LoginTwoFactor)

	op = huma.Operation{OperationID: "auth-login-enroll-two-factor", Method: http.MethodPost, Path: "/auth/login/enroll-two-factor", Summary: "确认首次强制绑定两步认证并完成登录"}
	rest.Public()(&op)
	rest.SameOrigin(api)(&op)
	rest.Register(api, op, s.LoginEnrollTwoFactor)

	op = huma.Operation{OperationID: "auth-logout", Method: http.MethodPost, Path: "/auth/logout", Summary: "退出登录", DefaultStatus: http.StatusNoContent}
	requireMember(&op)
	rest.AllowReadOnly()(&op)
	rest.Register(api, op, s.Logout)

	pr := account.NewPasswordReset(logins, tokens)
	op = huma.Operation{OperationID: "auth-password-forgot", Method: http.MethodPost, Path: "/auth/password/forgot", Summary: "发送重置密码验证码邮件"}
	rest.Public()(&op)
	rest.SameOrigin(api)(&op)
	rest.Register(api, op, pr.ForgotHTTP)

	op = huma.Operation{OperationID: "auth-password-reset", Method: http.MethodPost, Path: "/auth/password/reset", Summary: "凭邮箱验证码重设密码", DefaultStatus: http.StatusNoContent}
	rest.Public()(&op)
	rest.SameOrigin(api)(&op)
	rest.Register(api, op, pr.ResetHTTP)

	op = huma.Operation{OperationID: "auth-me", Method: http.MethodGet, Path: "/me", Summary: "当前登录的成员"}
	requireMember(&op)
	rest.Register(api, op, s.Me)

	// 个人资料、修改密码、偏好设置和通知设置均只允许本人直接登录修改，拒绝代为登录凭据。
	op = huma.Operation{OperationID: "auth-profile-update", Method: http.MethodPut, Path: "/me", Summary: "修改个人资料"}
	requireMember(&op)
	rest.DirectOnly()(&op)
	rest.Register(api, op, NewUpdateProfile(db, logins, files).HTTP)

	op = huma.Operation{OperationID: "auth-password-change", Method: http.MethodPut, Path: "/me/password", Summary: "修改密码", DefaultStatus: http.StatusNoContent}
	requireMember(&op)
	rest.DirectOnly()(&op)
	rest.Register(api, op, account.NewChangePassword(db, logins, tokens).HTTP)

	requireDirectMember := func(op *huma.Operation) {
		requireMember(op)
		rest.DirectOnly()(op)
	}
	account.RegisterTwoFactorRoutes(api, requireMember, requireDirectMember, db, logins, tokens)

	op = huma.Operation{OperationID: "auth-preferences-update", Method: http.MethodPut, Path: "/me/preferences", Summary: "修改偏好设置"}
	requireMember(&op)
	rest.DirectOnly()(&op)
	rest.Register(api, op, NewUpdatePreferences(db, logins, files).HTTP)

	op = huma.Operation{OperationID: "auth-notifications-update", Method: http.MethodPut, Path: "/me/notifications", Summary: "修改通知设置"}
	requireMember(&op)
	rest.DirectOnly()(&op)
	rest.Register(api, op, NewUpdateNotifications(db, logins, files).HTTP)

	fileapi.Register(api, requireMember, files, maxUpload)
}

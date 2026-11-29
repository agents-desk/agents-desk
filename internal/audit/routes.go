package audit

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/httpx/rest"

	"agents-desk/internal/auth"
)

// RegisterRoutes 在管理员端 API 中注册平台操作日志与登录日志接口，requireRead 要求 audit:read 权限。
func RegisterRoutes(api *rest.API, requireRead func(*huma.Operation), db *bun.DB) {
	op := huma.Operation{
		OperationID: "audit-list",
		Method:      http.MethodGet,
		Path:        "/audit",
		Summary:     "平台操作日志",
		Tags:        []string{"audit"},
	}
	requireRead(&op)
	rest.Register(api, op, NewList(db).HTTP)

	loginOp := huma.Operation{
		OperationID: "audit-login-logs",
		Method:      http.MethodGet,
		Path:        "/login-logs",
		Summary:     "平台登录日志",
		Tags:        []string{"audit"},
	}
	requireRead(&loginOp)
	rest.Register(api, loginOp, NewLoginLogList(db).HTTP)
}

// RegisterTenantRoutes 在工作区 API（/t/{slug}/api）中注册工作区操作日志与成员登录日志接口，要求 tenant-settings:manage 权限。
func RegisterTenantRoutes(api *rest.API, require func(...auth.Permission) func(*huma.Operation), db *bun.DB) {
	op := huma.Operation{
		OperationID: "tenant-audit-list",
		Method:      http.MethodGet,
		Path:        "/audit-logs",
		Summary:     "工作区操作日志",
		Tags:        []string{"audit"},
	}
	require(auth.TenantSettingsManage)(&op)
	rest.Register(api, op, NewTenantList(db).HTTP)

	loginOp := huma.Operation{
		OperationID: "tenant-login-logs",
		Method:      http.MethodGet,
		Path:        "/login-logs",
		Summary:     "工作区成员登录日志",
		Tags:        []string{"audit"},
	}
	require(auth.TenantSettingsManage)(&loginOp)
	rest.Register(api, loginOp, NewTenantLoginLogList(db).HTTP)
}

// RegisterMemberRoutes 在账号级 API（/api）中注册成员个人登录日志查询接口，仅允许本人直接登录访问。
func RegisterMemberRoutes(api *rest.API, requireMember func(*huma.Operation), db *bun.DB) {
	op := huma.Operation{
		OperationID: "auth-login-logs",
		Method:      http.MethodGet,
		Path:        "/me/login-logs",
		Summary:     "我的登录记录",
	}
	requireMember(&op)
	rest.DirectOnly()(&op)
	rest.Register(api, op, NewMyLoginLogList(db).HTTP)
}

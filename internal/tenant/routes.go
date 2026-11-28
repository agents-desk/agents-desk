package tenant

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/member"
)

// RegisterRoutes 注册平台管理员管理租户的接口，并把租户声明为管理员端的资源。
// requireRead 要求 tenants:read，requireManage 要求 tenants:manage，requireImpersonate 要求 tenants:impersonate；
// logins 是成员的 login.Realm；hooks 是更换主管理员时原主管理员离开租户之后其他模块跟着做的事；creds 非 nil 时在停用工作区后通知长连接立即复查。
func RegisterRoutes(api *rest.API, requireRead, requireManage, requireImpersonate func(*huma.Operation), db *bun.DB, roles *authz.Store, logins *login.Realm, memberTokens *apitoken.Store, addr Addresses, hooks member.Hooks, creds ...identity.CredentialRechecker) {
	route := func(access func(*huma.Operation), id, method, path, summary string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary}
		access(&op)
		return op
	}
	create := route(requireManage, "tenant-create", http.MethodPost, "/tenants", "新建工作区")
	create.DefaultStatus = http.StatusCreated

	rest.Register(api, route(requireRead, "tenant-list", http.MethodGet, "/tenants", "工作区列表"), NewList(db, logins, addr).HTTP)
	rest.Register(api, route(requireRead, "tenant-get", http.MethodGet, "/tenants/{id}", "读取工作区"), NewGet(db, logins, addr).HTTP)
	rest.Register(api, create, NewCreate(db, roles, logins, addr).HTTP)
	rest.Register(api, route(requireManage, "tenant-update", http.MethodPut, "/tenants/{id}", "修改工作区"), NewUpdate(db, logins, addr).HTTP)
	rest.Register(api, route(requireManage, "tenant-disable", http.MethodPost, "/tenants/{id}/disable", "停用工作区"), NewDisable(db, logins, addr, creds...).HTTP)
	rest.Register(api, route(requireManage, "tenant-enable", http.MethodPost, "/tenants/{id}/enable", "启用工作区"), NewEnable(db, logins, addr).HTTP)
	rest.Register(api, route(requireManage, "tenant-change-owner", http.MethodPut, "/tenants/{id}/owner", "更换主管理员"), NewChangeOwner(db, roles, logins, addr, hooks).HTTP)
	rest.Register(api, route(requireImpersonate, "tenant-members", http.MethodGet, "/tenants/{id}/members", "工作区可代为登录的成员列表"), NewListMembers(db, roles, logins).HTTP)
	rest.Register(api, route(requireImpersonate, "tenant-impersonate", http.MethodPost, "/tenants/{id}/impersonate", "以工作区成员身份代为登录"), NewImpersonate(db, roles, memberTokens).HTTP)

	api.Resource(rest.Resource{
		Name:       "tenant",
		List:       "tenant-list",
		Get:        "tenant-get",
		Create:     "tenant-create",
		Update:     "tenant-update",
		Columns:    []string{"name", "slug", "owner_name", "owner_email", "status", "created_at"},
		Filters:    []string{"name", "status"},
		CreateForm: []string{"name", "slug", "owner_email", "owner_name", "owner_password"},
		Actions: []rest.Action{
			// 停用只在正常的工作区上显示，启用只在已停用的上显示
			{Name: "disable", Operation: "tenant-disable", Confirm: true, Danger: true, When: map[string][]string{"status": {string(Active)}}},
			{Name: "enable", Operation: "tenant-enable", Confirm: true, When: map[string][]string{"status": {string(Disabled)}}},
		},
	})
}

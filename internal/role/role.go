// Package role 是工作区的角色：管理员创建的一组权限，包括会话的可见范围和可以做的操作。每位成员在一个工作区中有一个角色。
// 角色保存在 authz 中，域是工作区的 ID；主管理员是代码中预置的全局角色，见 auth.Owner，不在这里管理。
package role

import (
	"context"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/i18n"

	"agents-desk/internal/auth"
)

// 初始角色在 authz 中的稳定标识，与 locales 中的 role.<code>.name / role.<code>.description 对应。
const (
	CodeAdmin = "admin" // 初始管理员角色
	CodeAgent = "agent" // 初始坐席角色
)

var (
	// ErrNotFound 是角色不存在，或者不是这个工作区自己的角色（例如主管理员、别的工作区的角色）。
	ErrNotFound = errorx.Define(errorx.NotFound, "role.not_found")
	// ErrNameTaken 是同一个工作区中已经有同名的角色。
	ErrNameTaken = errorx.Define(errorx.Conflict, "role.name_taken")
	// ErrInUse 是还有成员使用这个角色，不能删除。
	ErrInUse = errorx.Define(errorx.Conflict, "role.in_use")
)

// Params 是角色的内容：名称、说明、会话的可见范围和勾选的操作权限。
type Params struct {
	Name              string                  `json:"name" minLength:"1" maxLength:"30"`
	Description       string                  `json:"description,omitempty" maxLength:"200"`
	ConversationScope auth.ConversationScope  `json:"conversation_scope" doc:"能看到哪些会话"`
	Permissions       []auth.TenantPermission `json:"permissions,omitempty" maxItems:"20" doc:"可以做的操作，不勾选时为空"`
}

// RoleDTO 是接口中的角色，带有使用它的人数。
type RoleDTO struct {
	ID                string                  `json:"id"`
	Name              string                  `json:"name"`
	Description       string                  `json:"description"`
	ConversationScope auth.ConversationScope  `json:"conversation_scope" doc:"能看到哪些会话"`
	Permissions       []auth.TenantPermission `json:"permissions" doc:"可以做的操作"`
	MemberCount       int                     `json:"member_count" doc:"使用这个角色的人数"`
}

// RoleOutput 是返回一个角色的响应。
type RoleOutput struct {
	Body RoleDTO
}

// IDInput 是指定一个角色的请求：路径中的角色 ID。
type IDInput struct {
	ID string `path:"id" format:"uuid"`
}

// DefaultRole 是新建工作区时通过 authz.SeedRole 初始化的默认角色模板：
// 使用语言无关的稳定标识 Code，Name 与 Description 在数据库中留空，展示时按当前请求语言从翻译文件读取；
// 工作区后续改名、改说明、调整权限或删除均正常生效。
type DefaultRole struct {
	Code              string                  // 稳定标识（如 admin、agent）
	ConversationScope auth.ConversationScope  // 默认会话可见范围
	Permissions       []auth.TenantPermission // 默认操作权限
}

// Defaults 是新建工作区时创建的初始角色：管理员看到全部会话、可以做全部操作；坐席看到所在团队收件箱的会话。
// 它们是普通的角色，工作区可以修改和删除。
var Defaults = []DefaultRole{
	{Code: CodeAdmin, ConversationScope: auth.ScopeAll, Permissions: auth.TenantPermissions.Values()},
	{Code: CodeAgent, ConversationScope: auth.ScopeTeam, Permissions: []auth.TenantPermission{}},
}

// CreateDefaults 通过 roles 为工作区 tenant 幂等初始化默认角色 Defaults，新建工作区时调用。
func CreateDefaults(ctx context.Context, roles *authz.Store, tenant string) error {
	for _, d := range Defaults {
		if _, err := roles.SeedRole(ctx, authz.Role{
			Tenant:      tenant,
			Code:        d.Code,
			Permissions: auth.RolePermissions(d.ConversationScope, d.Permissions),
		}); err != nil {
			return err
		}
	}
	return nil
}

// DisplayName 返回角色 r 在当前请求语言下给人看的名称：
// 全局主管理员取翻译文件中的 role.owner；租户角色已设置自定义 Name 时返回 Name，否则按稳定标识 Code 读取 role.<code>.name。
func DisplayName(ctx context.Context, r authz.Role) string {
	if auth.IsOwner(r) {
		return i18n.T(ctx, "role.owner", nil)
	}
	if r.Name != "" {
		return r.Name
	}
	if r.Code != "" {
		return i18n.T(ctx, "role."+r.Code+".name", nil)
	}
	return ""
}

// DisplayDescription 返回角色 r 在当前请求语言下给人看的说明：
// 已设置自定义 Description 时返回 Description，否则按稳定标识 Code 读取 role.<code>.description。
func DisplayDescription(ctx context.Context, r authz.Role) string {
	if r.Description != "" {
		return r.Description
	}
	if r.Code != "" {
		return i18n.T(ctx, "role."+r.Code+".description", nil)
	}
	return ""
}

// Find 返回工作区 tenant 自己的角色 id；角色不存在、或者不是这个工作区自己的角色（例如主管理员、别的工作区的角色）时
// 返回 ErrNotFound，带上 opts，例如指向请求中的字段。分配和删除角色时的并发安全由框架的 authz 保证。
func Find(ctx context.Context, roles *authz.Store, tenant, id string, opts ...errorx.Option) (authz.Role, error) {
	r, err := roles.Role(ctx, id, tenant)
	if errors.Is(err, authz.ErrRoleNotFound) || (err == nil && r.Tenant != tenant) {
		return authz.Role{}, ErrNotFound.New(opts...)
	}
	return r, err
}

// checkDisplayNameUnique 检查工作区 tenant 中除 excludeID 外的其他角色在当前语言下是否已有同名角色。
func checkDisplayNameUnique(ctx context.Context, roles *authz.Store, tenant, excludeID, name string) error {
	all, err := roles.Roles(ctx, tenant)
	if err != nil {
		return err
	}
	for _, other := range all {
		if other.Tenant != tenant || other.ID == excludeID {
			continue
		}
		if DisplayName(ctx, other) == name {
			return ErrNameTaken.New(errorx.Field("name"), errorx.Public("name", name))
		}
	}
	return nil
}

// toRole 把工作区 tenant 的角色内容 p 转换为 authz 中的角色：权限是基本权限、可见范围对应的权限和勾选的操作权限。
func toRole(tenant string, p Params) authz.Role {
	return authz.Role{Tenant: tenant, Name: p.Name, Description: p.Description, Permissions: auth.RolePermissions(p.ConversationScope, p.Permissions)}
}

// toDTO 把 authz 中的角色 r 转换为接口中的角色，按当前请求语言填充展示名称与说明，count 是使用它的人数。
func toDTO(ctx context.Context, r authz.Role, count int) RoleDTO {
	scope, ops := auth.SplitPermissions(r.Permissions)
	return RoleDTO{
		ID:                r.ID,
		Name:              DisplayName(ctx, r),
		Description:       DisplayDescription(ctx, r),
		ConversationScope: scope,
		Permissions:       ops,
		MemberCount:       count,
	}
}

// nameTaken 把 authz 的同名错误转换为 ErrNameTaken，指向字段 name；其他错误原样返回。
func nameTaken(err error, name string) error {
	if errors.Is(err, authz.ErrRoleExists) {
		return ErrNameTaken.New(errorx.Field("name"), errorx.Public("name", name))
	}
	return err
}

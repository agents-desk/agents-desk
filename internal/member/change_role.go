package member

import (
	"context"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/auth"
	"agents-desk/internal/role"
)

// RoleChange 是修改角色的请求。
type RoleChange struct {
	RoleID string `json:"role_id" format:"uuid" doc:"新的角色：这个工作区自己的角色"`
}

// ChangeRoleInput 是修改角色的 HTTP 请求。
type ChangeRoleInput struct {
	ID   string `path:"id" format:"uuid"`
	Body RoleChange
}

// ChangeRole 修改当前工作区中一个成员的角色。
type ChangeRole struct {
	db     *bun.DB
	roles  *authz.Store
	logins *login.Realm
	files  *filesystem.Service
}

// NewChangeRole 返回修改角色的动作。
func NewChangeRole(db *bun.DB, roles *authz.Store, logins *login.Realm, files *filesystem.Service) *ChangeRole {
	return &ChangeRole{db: db, roles: roles, logins: logins, files: files}
}

// Handle 在 sub 所在的工作区中把成员 id 的角色原子替换为 roleID，并记录操作日志。不能修改自己（ErrSelf）和主管理员
// （ErrOwnerProtected）；他不是这个工作区的成员时返回 ErrNotFound；roleID 不是这个工作区自己的角色时返回
// role.ErrNotFound（字段 role_id）；目标角色权限超出 sub 自身权限时返回 authz.ErrExceedsPermissions。
func (a *ChangeRole) Handle(ctx context.Context, sub identity.Subject, id, roleID string) (*TenantMember, error) {
	if id == sub.ID {
		return nil, ErrSelf.New()
	}
	ref := identity.Ref{Type: Type, ID: id}
	var next authz.Role
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		roles := a.roles.WithDB(tx)
		current, err := RoleOf(ctx, roles, ref, sub.Tenant)
		if err != nil {
			return err
		}
		if auth.IsOwner(current) {
			return ErrOwnerProtected.New()
		}
		if next, err = role.Find(ctx, roles, sub.Tenant, roleID, errorx.Field("role_id")); err != nil {
			return err
		}
		if err := roles.CheckGrant(sub, next.Permissions); err != nil {
			return err
		}
		if current.ID == next.ID {
			return nil
		}
		if err := roles.SetRoles(ctx, ref, sub.Tenant, next.ID); err != nil {
			if errors.Is(err, authz.ErrRoleNotFound) {
				return role.ErrNotFound.New(errorx.Field("role_id"))
			}
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: "member.role_changed", TargetType: string(Type), TargetID: id,
			Properties: map[string]any{"from": RoleName(ctx, current), "to": RoleName(ctx, next), "from_id": current.ID, "to_id": next.ID},
		})
	})
	if err != nil {
		return nil, err
	}
	m, err := Find(ctx, a.db, id)
	if err != nil {
		return nil, err
	}
	status, err := statusOf(ctx, a.db, sub.Tenant, id, false)
	if err != nil {
		return nil, err
	}
	item, err := toTenantMember(ctx, a.logins, a.files, sub, m, next, status.Status)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// HTTP 处理 PUT /t/{slug}/api/members/{id}。
func (a *ChangeRole) HTTP(ctx context.Context, in *ChangeRoleInput) (*TenantMemberOutput, error) {
	sub, _ := identity.FromContext(ctx)
	item, err := a.Handle(ctx, sub, in.ID, in.Body.RoleID)
	if err != nil {
		return nil, err
	}
	return &TenantMemberOutput{Body: *item}, nil
}

package role

import (
	"context"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"
)

// Delete 删除当前工作区的一个角色。还有成员使用它时不能删除：每位成员都要有一个角色。
type Delete struct {
	db    *bun.DB
	roles *authz.Store
}

// NewDelete 返回删除角色的动作。
func NewDelete(db *bun.DB, roles *authz.Store) *Delete { return &Delete{db: db, roles: roles} }

// Handle 删除 sub 所在工作区的角色 id 并记录操作日志。角色不存在、或者不是这个工作区自己的角色时返回 ErrNotFound；
// 还有成员使用它时返回 ErrInUse，带有人数 count。
func (a *Delete) Handle(ctx context.Context, sub identity.Subject, id string) error {
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		roles := a.roles.WithDB(tx)
		r, err := Find(ctx, roles, sub.Tenant, id)
		if err != nil {
			return err
		}
		if err := roles.DeleteRole(ctx, id, sub.Tenant, authz.RestrictInUse()); err != nil {
			if errors.Is(err, authz.ErrRoleNotFound) {
				return ErrNotFound.New()
			}
			if errors.Is(err, authz.ErrRoleInUse) {
				var ex *errorx.Error
				if errors.As(err, &ex) {
					if n, ok := ex.Public()["count"]; ok {
						return ErrInUse.New(errorx.Public("count", n))
					}
				}
				return ErrInUse.New()
			}
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: "role.deleted", TargetType: "role", TargetID: id, Properties: map[string]any{"name": DisplayName(ctx, r)},
		})
	})
}

// HTTP 处理 DELETE /t/{slug}/api/roles/{id}。
func (a *Delete) HTTP(ctx context.Context, in *IDInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	return nil, a.Handle(ctx, sub, in.ID)
}

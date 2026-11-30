package platformadmin

import (
	"context"
	"log/slog"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
)

// ResetTwoFactor 解除其他平台管理员的两步认证绑定，同时撤销其全部登录会话并记录操作日志；不能重置自己。
type ResetTwoFactor struct {
	db     *bun.DB
	logins *login.Realm
	creds  *broadcast.Credentials
}

// NewResetTwoFactor 返回重置平台管理员两步认证的动作。
func NewResetTwoFactor(db *bun.DB, logins *login.Realm, creds ...*broadcast.Credentials) *ResetTwoFactor {
	var c *broadcast.Credentials
	if len(creds) > 0 {
		c = creds[0]
	}
	return &ResetTwoFactor{db: db, logins: logins, creds: c}
}

// Handle 解除目标平台管理员 id 的两步认证并撤销其登录令牌；重置自己返回 ErrSelf，不存在返回 ErrNotFound。
func (a *ResetTwoFactor) Handle(ctx context.Context, subject identity.Subject, id string) (*Admin, error) {
	if subject.Type == Type && subject.ID == id {
		return nil, ErrSelf.New()
	}
	var admin *Admin
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		if admin, err = findLocked(ctx, tx, id, true); err != nil {
			return err
		}
		if err := a.logins.DisableTwoFactor(ctx, tx, admin.Ref()); err != nil {
			return err
		}
		if err := apitoken.Erase(ctx, tx, admin.Ref()); err != nil {
			return err
		}
		if a.creds != nil {
			ref := admin.Ref()
			tx.AfterCommit(func(ctx context.Context) error {
				if err := a.creds.RecheckSubject(ctx, ref); err != nil {
					slog.WarnContext(ctx, "recheck admin after two-factor reset failed", "admin_id", ref.ID, "error", err)
				}
				return nil
			})
		}
		return activity.Record(ctx, tx, subject, activity.Activity{
			Event: "platform_admin.two_factor_reset", TargetType: string(Type), TargetID: admin.ID,
			Properties: map[string]any{"name": admin.Name},
		})
	})
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "platform admin two-factor reset", "actor_id", subject.ID, "target_id", admin.ID)
	return admin, nil
}

// HTTP 处理 POST /admins/{id}/reset-two-factor。
func (a *ResetTwoFactor) HTTP(ctx context.Context, in *IDInput) (*AdminOutput, error) {
	sub, _ := identity.FromContext(ctx)
	admin, err := a.Handle(ctx, sub, in.ID)
	if err != nil {
		return nil, err
	}
	dto, err := toDTO(ctx, a.logins, admin, sub.ID)
	if err != nil {
		return nil, err
	}
	return &AdminOutput{Body: dto}, nil
}

package conversation

import (
	"context"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
)

// MuteBody 是设置会话静音免打扰状态的请求体。
type MuteBody struct {
	Muted bool `json:"muted" doc:"true 开启静音免打扰，false 恢复正常提醒与红标计数"`
}

// MuteInput 是设置会话静音免打扰的 HTTP 请求。
type MuteInput struct {
	ID   string `path:"id" format:"uuid"`
	Body MuteBody
}

// MuteOutput 是设置会话静音免打扰后的状态响应。
type MuteOutput struct {
	Body MuteBody
}

// SetMute 开启或关闭当前成员对指定会话（客服会话、工单、内部聊天或商务沟通）的静音免打扰状态。
type SetMute struct {
	db  *bun.DB
	hub *broadcast.Hub
}

// NewSetMute 返回设置会话静音状态的业务动作；hub 非空时同步推送到成员个人频道刷新多端红标。
func NewSetMute(db *bun.DB, hub *broadcast.Hub) *SetMute { return &SetMute{db: db, hub: hub} }

// Handle 为成员 sub 更新工作区内可见会话 id 的静音状态：
// 开启后该会话普通新消息不计入未读红标也不触发声音/桌面提醒，但明确的 @我 仍穿透静音。
func (a *SetMute) Handle(ctx context.Context, sub identity.Subject, id string, muted bool) error {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return err
	}
	if sub.Type != member.Type {
		return ErrForbidden.New()
	}
	c, err := findVisible(ctx, a.db, sub, id, false)
	if err != nil {
		return err
	}
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		if muted {
			_, err := tx.NewRaw(`INSERT INTO conversation_mutes (tenant_id, member_id, conversation_id, created_at)
				VALUES (?, ?, ?, ?) ON CONFLICT (member_id, conversation_id) DO NOTHING`,
				sub.Tenant, sub.ID, c.ID, database.Now()).Exec(ctx)
			if err != nil {
				return errors.Wrap(err, "mute conversation")
			}
		} else {
			_, err := tx.NewRaw(`DELETE FROM conversation_mutes WHERE tenant_id = ? AND member_id = ? AND conversation_id = ?`,
				sub.Tenant, sub.ID, c.ID).Exec(ctx)
			if err != nil {
				return errors.Wrap(err, "unmute conversation")
			}
		}
		if a.hub != nil {
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, a.hub, sub.Tenant, []string{sub.ID}, push.Event{Type: push.Read, ID: c.ID}), "push conversation mute")
			})
		}
		return nil
	})
}

// HTTP 处理 PUT /t/{slug}/api/conversations/{id}/mute。
func (a *SetMute) HTTP(ctx context.Context, in *MuteInput) (*MuteOutput, error) {
	sub, _ := identity.FromContext(ctx)
	if err := a.Handle(ctx, sub, in.ID, in.Body.Muted); err != nil {
		return nil, err
	}
	return &MuteOutput{Body: MuteBody{Muted: in.Body.Muted}}, nil
}

// mutedOf 批量返回成员 sub 在会话 ids 中已开启静音免打扰的集合；非成员调用时返回空映射。
func mutedOf(ctx context.Context, db bun.IDB, sub identity.Subject, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if sub.Type != member.Type || len(ids) == 0 {
		return out, nil
	}
	var muted []string
	err := db.NewSelect().Table("conversation_mutes").Column("conversation_id").
		Where("member_id = ? AND conversation_id IN (?)", sub.ID, bun.In(ids)).
		Scan(ctx, &muted)
	if err != nil {
		return nil, errors.Wrap(err, "load muted conversations")
	}
	for _, id := range muted {
		out[id] = true
	}
	return out, nil
}

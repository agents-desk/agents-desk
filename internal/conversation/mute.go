package conversation

import (
	"context"
	"database/sql"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
)

// ExternalMuteSyncer 由支持双向静音同步的个人商务渠道管理器（如 Telegram 个人号）实现，
// 渠道归属成员在工作区切换对应商务会话静音状态时同步写回外部客户端。
type ExternalMuteSyncer interface {
	SyncMute(ctx context.Context, ch *channel.Channel, chat *ChatMeta, muted bool) error
}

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
	db   *bun.DB
	down Downstream
}

// NewSetMute 返回设置会话静音状态的业务动作；通过 down 同步推送多端红标，并在外部个人渠道支持时双向写回静音状态。
func NewSetMute(db *bun.DB, down Downstream) *SetMute { return &SetMute{db: db, down: down} }

// Handle 为成员 sub 更新工作区内可见会话 id 的静音状态：
// 开启后该会话普通新消息不计入未读红标也不触发声音/桌面提醒，但明确的 @我 仍穿透静音。
// 若会话为当前成员名下的个人外部商务聊天且下游装配了 MuteSyncer，先同步写回外部客户端再落库。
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
	if c.Kind == Chat && a.down.MuteSyncer != nil {
		var cm ChatMeta
		err := a.db.NewSelect().Model(&cm).
			Where("conversation_id = ? AND tenant_id = ?", c.ID, sub.Tenant).
			Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errors.Wrap(err, "load chat meta for mute sync")
		}
		if err == nil && cm.Scope == ChatExternal && cm.ChannelID != nil && *cm.ChannelID != "" {
			ch, err := channel.Find(ctx, a.db, sub.Tenant, *cm.ChannelID)
			if err != nil {
				return err
			}
			if ch.IsPersonal() && *ch.OwnerMemberID == sub.ID {
				if err := a.down.MuteSyncer.SyncMute(ctx, ch, &cm, muted); err != nil {
					return err
				}
			}
		}
	}
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		if _, err := applyMemberMute(ctx, tx, sub.Tenant, sub.ID, c.ID, muted); err != nil {
			return err
		}
		if a.down.Hub != nil {
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, a.down.Hub, sub.Tenant, []string{sub.ID}, push.Event{Type: push.Read, ID: c.ID}), "push conversation mute")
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

// applyMemberMute 在事务 tx 中幂等写入或移除成员对单条会话的静音记录，返回本地状态是否实际发生变化。
func applyMemberMute(ctx context.Context, tx database.Tx, tenantID, memberID, conversationID string, muted bool) (bool, error) {
	if muted {
		res, err := tx.NewRaw(`INSERT INTO conversation_mutes (tenant_id, member_id, conversation_id, created_at)
			VALUES (?, ?, ?, ?) ON CONFLICT (member_id, conversation_id) DO NOTHING`,
			tenantID, memberID, conversationID, database.Now()).Exec(ctx)
		if err != nil {
			return false, errors.Wrap(err, "mute conversation")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, errors.Wrap(err, "check muted conversation rows")
		}
		return n > 0, nil
	}
	res, err := tx.NewRaw(`DELETE FROM conversation_mutes WHERE tenant_id = ? AND member_id = ? AND conversation_id = ?`,
		tenantID, memberID, conversationID).Exec(ctx)
	if err != nil {
		return false, errors.Wrap(err, "unmute conversation")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, errors.Wrap(err, "check unmuted conversation rows")
	}
	return n > 0, nil
}

// SyncMemberMute 同步单条外部会话的静音状态到成员的本地静音表，仅在状态实际变化时推送前端刷新。
func SyncMemberMute(ctx context.Context, db *bun.DB, hub *broadcast.Hub, tenantID, memberID, conversationID string, muted bool) (bool, error) {
	n, err := SyncMemberMutes(ctx, db, hub, tenantID, memberID, map[string]bool{conversationID: muted})
	return n > 0, err
}

// SyncMemberMutes 在单个事务中批量同步成员对多条外部会话的静音状态，返回实际变更的会话数；
// 仅在存在实际变更且 hub 非空时，在提交后向该成员推送刷新事件，避免回环与无效推送。
func SyncMemberMutes(ctx context.Context, db *bun.DB, hub *broadcast.Hub, tenantID, memberID string, states map[string]bool) (int, error) {
	if len(states) == 0 {
		return 0, nil
	}
	var changed int
	var lastChangedID string
	err := database.RunInTx(ctx, db, nil, func(ctx context.Context, tx database.Tx) error {
		changed = 0
		lastChangedID = ""
		for convID, muted := range states {
			ok, err := applyMemberMute(ctx, tx, tenantID, memberID, convID, muted)
			if err != nil {
				return err
			}
			if ok {
				changed++
				lastChangedID = convID
			}
		}
		if changed > 0 && hub != nil {
			ev := push.Event{Type: push.Read}
			if changed == 1 {
				ev.ID = lastChangedID
			}
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, hub, tenantID, []string{memberID}, ev), "push synced conversation mutes")
			})
		}
		return nil
	})
	return changed, err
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

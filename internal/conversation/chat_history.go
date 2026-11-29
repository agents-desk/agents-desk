package conversation

import (
	"context"
	"database/sql"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/push"
)

// ExternalHistoryResult 是外部渠道按需加载更早历史消息的结果。
type ExternalHistoryResult struct {
	Imported  int  // 本次实际新增落库的历史消息条数
	Exhausted bool // 外部渠道是否已无更早历史消息
}

// ExternalHistoryLoader 由支持远程历史翻页的渠道连接器（如 Telegram 个人号）实现，供商务聊天上滚加载历史时调用。
type ExternalHistoryLoader interface {
	LoadOlderHistory(ctx context.Context, ch *channel.Channel, chat *ChatMeta, beforeExternalID string, limit int) (ExternalHistoryResult, error)
}

// LoadChatHistoryBody 是按需加载外部商务聊天更早历史消息的请求体。
type LoadChatHistoryBody struct {
	Limit int `json:"limit,omitempty" minimum:"1" maximum:"50" doc:"本次拉取的更早历史消息条数（1-50，默认 30）"`
}

// LoadChatHistoryInput 是按需加载外部商务聊天历史消息的 HTTP 请求。
type LoadChatHistoryInput struct {
	ID   string `path:"id" format:"uuid"`
	Body LoadChatHistoryBody
}

// LoadChatHistoryDTO 是按需加载更早历史消息的返回结果。
type LoadChatHistoryDTO struct {
	Imported  int       `json:"imported" doc:"本次新增同步的历史消息条数"`
	Exhausted bool      `json:"exhausted" doc:"外部渠道更早历史消息是否已全部同步完毕"`
	Items     []ItemDTO `json:"items" nullable:"false" doc:"本次新同步进来的更早时间线项（按序号从小到大）"`
}

// LoadChatHistoryOutput 是按需加载外部商务聊天历史消息的 HTTP 响应。
type LoadChatHistoryOutput struct {
	Body LoadChatHistoryDTO
}

// LoadChatHistory 为外部商务聊天（如 Telegram 个人号）按需向远端拉取更早的历史消息并回填到时间线前端。
type LoadChatHistory struct {
	db   *bun.DB
	down Downstream
}

// NewLoadChatHistory 返回按需加载外部商务聊天历史的动作。
func NewLoadChatHistory(db *bun.DB, down Downstream) *LoadChatHistory {
	return &LoadChatHistory{db: db, down: down}
}

// Handle 校验成员 sub 可见聊天 id，定位本地最早一条带外部编号的消息并向外部渠道拉取更早一页历史消息。
func (a *LoadChatHistory) Handle(ctx context.Context, sub identity.Subject, id string, limit int) (*LoadChatHistoryDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 50 {
		limit = 30
	}
	c, cm, err := findVisibleChat(ctx, a.db, sub, id, false)
	if err != nil {
		return nil, err
	}
	if cm.Scope != ChatExternal || cm.ChannelID == nil || *cm.ChannelID == "" {
		return &LoadChatHistoryDTO{Exhausted: true, Items: []ItemDTO{}}, nil
	}
	if cm.HistoryExhausted {
		return &LoadChatHistoryDTO{Exhausted: true, Items: []ItemDTO{}}, nil
	}
	if a.down.HistoryLoader == nil {
		return &LoadChatHistoryDTO{Exhausted: true, Items: []ItemDTO{}}, nil
	}
	ch, err := channel.Find(ctx, a.db, sub.Tenant, *cm.ChannelID)
	if err != nil {
		return nil, err
	}

	// 记录拉取前本地最早序号及最早一条来自该外部渠道的消息外部编号
	var hadItems bool
	var oldMinSeq int64
	if err := a.db.NewRaw(
		`SELECT count(*) > 0, COALESCE(MIN(seq), 0) FROM timeline_items WHERE tenant_id = ? AND conversation_id = ?`,
		sub.Tenant, c.ID,
	).Scan(ctx, &hadItems, &oldMinSeq); err != nil {
		return nil, errors.Wrap(err, "load min timeline seq before history fetch")
	}

	var oldestExtID string
	err = a.db.NewSelect().Table("timeline_items").Column("external_id").
		Where("tenant_id = ? AND conversation_id = ? AND channel_id = ? AND external_id IS NOT NULL AND external_id <> ''",
			sub.Tenant, c.ID, ch.ID).
		OrderExpr("seq ASC").Limit(1).Scan(ctx, &oldestExtID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, errors.Wrap(err, "load oldest external message id")
	}

	res, err := a.down.HistoryLoader.LoadOlderHistory(ctx, ch, cm, oldestExtID, limit)
	if err != nil {
		return nil, err
	}
	if res.Exhausted {
		if _, err := a.db.NewUpdate().Table("chats").
			Set("history_exhausted = ?", true).
			Set("updated_at = ?", database.Now()).
			Where("conversation_id = ? AND tenant_id = ?", c.ID, sub.Tenant).Exec(ctx); err != nil {
			return nil, errors.Wrap(err, "mark chat history exhausted")
		}
	}

	var newRows []Item
	q := a.db.NewSelect().Model(&newRows).Where("tenant_id = ? AND conversation_id = ?", sub.Tenant, c.ID)
	if hadItems {
		q = q.Where("seq < ?", oldMinSeq)
	}
	if err := q.OrderExpr("seq ASC").Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "load newly backfilled timeline items")
	}
	dtos, err := toItemDTOs(ctx, a.db, a.down.Media, newRows)
	if err != nil {
		return nil, err
	}
	language, err := MemberLanguage(ctx, a.db, sub)
	if err != nil {
		return nil, err
	}
	markUntranslated(dtos, sub.ID, language)
	return &LoadChatHistoryDTO{
		Imported:  res.Imported,
		Exhausted: res.Exhausted,
		Items:     dtos,
	}, nil
}

// HTTP 处理 POST /t/{slug}/api/chats/{id}/history。
func (a *LoadChatHistory) HTTP(ctx context.Context, in *LoadChatHistoryInput) (*LoadChatHistoryOutput, error) {
	sub, _ := identity.FromContext(ctx)
	res, err := a.Handle(ctx, sub, in.ID, in.Body.Limit)
	if err != nil {
		return nil, err
	}
	return &LoadChatHistoryOutput{Body: *res}, nil
}

// SetChatAutoTranslateBody 是切换外部商务聊天自动翻译开关的请求体。
type SetChatAutoTranslateBody struct {
	AutoTranslate bool `json:"auto_translate" doc:"是否开启该外部商务聊天的自动翻译"`
}

// SetChatAutoTranslateInput 是切换外部商务聊天自动翻译开关的 HTTP 请求。
type SetChatAutoTranslateInput struct {
	ID   string `path:"id" format:"uuid"`
	Body SetChatAutoTranslateBody
}

// SetChatAutoTranslate 切换单条外部商务聊天的自动翻译开关（Telegram 个人号默认关闭）。
type SetChatAutoTranslate struct {
	db   *bun.DB
	down Downstream
}

// NewSetChatAutoTranslate 返回切换外部商务聊天自动翻译开关的动作。
func NewSetChatAutoTranslate(db *bun.DB, down Downstream) *SetChatAutoTranslate {
	return &SetChatAutoTranslate{db: db, down: down}
}

// Handle 校验成员 sub 可见外部商务聊天 id 后更新 chats.auto_translate，并推送给当前参与者刷新。
func (a *SetChatAutoTranslate) Handle(ctx context.Context, sub identity.Subject, id string, enabled bool) (*ChatDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	var conv *Conversation
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if cm.Scope != ChatExternal {
			return ErrNotFound.New()
		}
		conv = c
		if cm.AutoTranslate == enabled {
			return nil
		}
		cm.AutoTranslate = enabled
		cm.UpdatedAt = database.Now()
		if _, err := tx.NewUpdate().Model(cm).Column("auto_translate", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "update chat auto_translate")
		}
		if a.down.Hub != nil {
			audience, err := chatParticipantMemberIDs(ctx, tx, c.ID)
			if err != nil {
				return err
			}
			hub, tenant, ev := a.down.Hub, c.TenantID, push.Event{Type: push.Chat, ID: c.ID, Seq: c.LastSeq}
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, hub, tenant, audience, ev), "push chat auto_translate updated")
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	dtos, err := toChatDTOs(ctx, a.db, a.down.Media.Files, sub, []Conversation{*conv}, true)
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// HTTP 处理 PUT /t/{slug}/api/chats/{id}/auto-translate。
func (a *SetChatAutoTranslate) HTTP(ctx context.Context, in *SetChatAutoTranslateInput) (*ChatOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.Body.AutoTranslate)
	if err != nil {
		return nil, err
	}
	return &ChatOutput{Body: *dto}, nil
}

// chatParticipantMemberIDs 返回聊天 id 中当前在场的成员 ID 列表，供实时推送使用。
func chatParticipantMemberIDs(ctx context.Context, db bun.IDB, conversationID string) ([]string, error) {
	var ids []string
	err := db.NewSelect().Table("conversation_participants").Column("participant_id").
		Where("conversation_id = ? AND participant_type = ? AND left_at IS NULL", conversationID, MemberActor).
		Scan(ctx, &ids)
	return ids, errors.Wrap(err, "load chat participant member ids")
}

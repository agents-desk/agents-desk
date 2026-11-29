package conversation

import (
	"context"
	"database/sql"
	"slices"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

// DeleteMessagesBody 是删除一条或多条消息的请求体。
type DeleteMessagesBody struct {
	ItemIDs []string            `json:"item_ids" minItems:"1" maxItems:"100" uniqueItems:"true" doc:"要删除的时间线项 ID 列表"`
	Scope   channel.DeleteScope `json:"scope,omitempty" doc:"删除作用范围：everyone 为双向或全员删除，self 为仅本端删除；留空默认 everyone"`
}

// DeleteMessagesInput 是删除消息的 HTTP 请求。
type DeleteMessagesInput struct {
	ID   string `path:"id" format:"uuid"`
	Body DeleteMessagesBody
}

// DeleteMessages 删除会话中的一条或多条消息或内部备注：
// 外部长连接/Webhook 渠道（如 Telegram 个人号、Telegram Bot）先同步调用远端删除接口，确认后在本地标记删除并隐藏；
// 内部聊天与网页渠道直接落库标记删除并实时推送给成员和网页访客。
type DeleteMessages struct {
	db       *bun.DB
	registry channel.Registry
	down     Downstream
}

// NewDeleteMessages 返回删除消息的动作；registry 用于查找外部渠道连接器，down 用于提交后通知成员与网页端推送。
func NewDeleteMessages(db *bun.DB, registry channel.Registry, down Downstream) *DeleteMessages {
	return &DeleteMessages{db: db, registry: registry, down: down}
}

// Handle 由成员 sub 删除会话 conversationID 中的一批时间线项；支持单条与批量，重复删除幂等。
func (a *DeleteMessages) Handle(ctx context.Context, sub identity.Subject, conversationID string, body DeleteMessagesBody) error {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return err
	}
	if len(body.ItemIDs) == 0 {
		return nil
	}
	scope := body.Scope
	if scope == "" {
		scope = channel.DeleteForEveryone
	}

	// 1. 只读预检：加载目标会话与待删时间线项，逐条校验权限与允许的删除范围
	c, err := findVisible(ctx, a.db, sub, conversationID, false)
	if err != nil {
		return err
	}
	if c.Kind != Chat {
		if err := authorize(sub, auth.ConversationsReply); err != nil {
			return err
		}
	}
	var items []Item
	if err := a.db.NewSelect().Model(&items).
		Where("id IN (?) AND tenant_id = ? AND conversation_id = ?", bun.In(body.ItemIDs), c.TenantID, c.ID).
		Scan(ctx); err != nil {
		return errors.Wrap(err, "load items for delete")
	}
	if len(items) != len(body.ItemIDs) {
		return ErrNotFound.New()
	}

	// 已经删除过的项直接跳过，保证批量删除幂等
	var alreadyDeleted []string
	if err := a.db.NewRaw(`SELECT item_id FROM message_deletions WHERE item_id IN (?)`, bun.In(body.ItemIDs)).
		Scan(ctx, &alreadyDeleted); err != nil {
		return errors.Wrap(err, "check existing message deletions")
	}
	deletedSet := make(map[string]bool, len(alreadyDeleted))
	for _, id := range alreadyDeleted {
		deletedSet[id] = true
	}
	pending := make([]Item, 0, len(items))
	for _, it := range items {
		if !deletedSet[it.ID] {
			pending = append(pending, it)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	mc, _, refsByItem, err := loadConversationMutationContext(ctx, a.db, a.registry, sub, c, pending)
	if err != nil {
		return err
	}

	type remoteBatchKey struct {
		channelID string
		scopeKey  string
	}
	type remoteBatch struct {
		ch             *channel.Channel
		mutator        channel.MessageMutator
		target         channel.DeliveryTarget
		itemIDs        []string
		externalMsgIDs []string
	}
	remoteBatches := map[remoteBatchKey]*remoteBatch{}
	notifyContact := false

	for i := range pending {
		it := &pending[i]
		ab := computeItemMutationAbility(it, mc)
		if !ab.CanDelete {
			if (it.Kind == Note || (c.Kind == Chat && mc.chatScope == ChatInternal)) &&
				(it.ActorType != MemberActor || it.ActorID != sub.ID) {
				return ErrMessageNotAuthor.New()
			}
			return ErrMessageNotDeletable.New()
		}
		if !slices.Contains(ab.DeleteModes, scope) {
			return ErrMessageNotDeletable.New()
		}

		// 内部备注、内部聊天或尚未送达的本地消息直接本地删除
		if it.Kind == Note || (c.Kind == Chat && mc.chatScope == ChatInternal) {
			continue
		}
		if delStatus, hasDelivery := mc.delivery[it.ID]; hasDelivery && delStatus != Delivered {
			continue
		}
		if it.ChannelID == nil {
			continue
		}
		ch := mc.channels[*it.ChannelID]
		if ch == nil {
			return ErrMessageNotDeletable.New()
		}
		conn, err := a.registry.Connector(ch.Kind)
		if err != nil {
			return err
		}
		if conn.Capabilities().Transport == channel.TransportRealtimeHub {
			notifyContact = true
			continue
		}
		mutator, ok := conn.(channel.MessageMutator)
		if !ok {
			return ErrMessageNotDeletable.New()
		}
		itemRefs := refsByItem[it.ID]
		if len(itemRefs) == 0 {
			return ErrMessageNotDeletable.New()
		}
		target, _, _, err := resolveDeliveryTarget(ctx, a.db, c, ch, it)
		if err != nil {
			return err
		}
		for _, r := range itemRefs {
			key := remoteBatchKey{channelID: ch.ID, scopeKey: r.ScopeKey}
			b := remoteBatches[key]
			if b == nil {
				b = &remoteBatch{ch: ch, mutator: mutator, target: target}
				remoteBatches[key] = b
			}
			b.itemIDs = append(b.itemIDs, it.ID)
			b.externalMsgIDs = append(b.externalMsgIDs, r.ExternalMsgID)
		}
	}

	// 2. 远端同步确认：按 (channel_id, scope_key) 批量调用外部渠道删除接口
	for key, b := range remoteBatches {
		if err := b.mutator.DeleteMessages(ctx, channel.DeleteMessagesRequest{
			Channel:          b.ch,
			ConversationID:   c.ID,
			ConversationKind: string(c.Kind),
			Target:           b.target,
			ItemIDs:          b.itemIDs,
			ScopeKey:         key.scopeKey,
			ExternalMsgIDs:   b.externalMsgIDs,
			Scope:            scope,
		}); err != nil {
			return err
		}
	}

	// 3. 本地事务落库：批量写入 message_deletions、更新全文索引并推送成员与网页访客
	at := database.Now()
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		lockedConv, err := findVisible(ctx, tx, sub, conversationID, true)
		if err != nil {
			return err
		}
		var maxSeq int64
		for i := range pending {
			var locked Item
			if err := tx.NewSelect().Model(&locked).
				Where("id = ? AND tenant_id = ? AND conversation_id = ?", pending[i].ID, lockedConv.TenantID, lockedConv.ID).
				For("UPDATE").Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return errors.Wrap(err, "lock item for delete commit")
			}
			if _, err := tx.NewRaw(`INSERT INTO message_deletions (item_id, tenant_id, conversation_id, actor_type, actor_id, scope, source, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (item_id) DO NOTHING`,
				locked.ID, lockedConv.TenantID, lockedConv.ID, string(actorOf(sub)), sub.ID, string(scope), mutationSourceLocal, at).Exec(ctx); err != nil {
				return errors.Wrap(err, "insert message deletion")
			}
			if err := SearchIndex.Sync(ctx, tx, locked.ID); err != nil {
				return err
			}
			if locked.Seq > maxSeq {
				maxSeq = locked.Seq
			}
		}
		if err := pushMemberMutation(ctx, tx, a.down, lockedConv, maxSeq); err != nil {
			return err
		}
		if notifyContact {
			pushContactMutation(ctx, tx, a.down, lockedConv, maxSeq)
		}
		return nil
	})
}

// HTTP 处理 POST /t/{slug}/api/conversations/{id}/items/delete。
func (a *DeleteMessages) HTTP(ctx context.Context, in *DeleteMessagesInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	return nil, a.Handle(ctx, sub, in.ID, in.Body)
}

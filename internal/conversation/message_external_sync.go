package conversation

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
)

// ExternalRefRow 是 timeline_item_external_refs 表的数据库记录，用于双向映射时间线项与外部渠道消息编号。
type ExternalRefRow struct {
	bun.BaseModel `bun:"table:timeline_item_external_refs,alias:ref"`

	ChannelID      string    `bun:"channel_id,pk"`
	ScopeKey       string    `bun:"scope_key,pk"`
	ExternalMsgID  string    `bun:"external_msg_id,pk"`
	TenantID       string    `bun:"tenant_id,notnull"`
	ConversationID string    `bun:"conversation_id,notnull"`
	ItemID         string    `bun:"item_id,notnull"`
	Seq            int       `bun:"seq,notnull"`
	CreatedAt      time.Time `bun:"created_at,notnull"`
}

// mutationSource 标记消息编辑或删除的来源。
const (
	mutationSourceLocal    = "local"    // 本平台工作台或网页访客端发起
	mutationSourceExternal = "external" // 外部渠道实时事件或历史同步写入
)

// insertExternalRefs 在事务 tx 中为时间线项 itemID 幂等写入一批外部渠道消息映射。
func insertExternalRefs(ctx context.Context, tx bun.IDB, tenantID, conversationID, channelID, itemID string, refs []channel.ExternalRef, at time.Time) error {
	if channelID == "" || len(refs) == 0 {
		return nil
	}
	for i, r := range refs {
		scopeKey := strings.TrimSpace(r.ScopeKey)
		msgID := strings.TrimSpace(r.MessageID)
		if scopeKey == "" || msgID == "" {
			continue
		}
		seq := r.Seq
		if seq == 0 && i > 0 {
			seq = i
		}
		if _, err := tx.NewRaw(`INSERT INTO timeline_item_external_refs (channel_id, scope_key, external_msg_id, tenant_id, conversation_id, item_id, seq, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (channel_id, scope_key, external_msg_id) DO NOTHING`,
			channelID, scopeKey, msgID, tenantID, conversationID, itemID, seq, at).Exec(ctx); err != nil {
			return errors.Wrap(err, "insert timeline item external ref")
		}
	}
	return nil
}

// loadExternalRefsByItems 批量读取一批时间线项的外部消息映射，按 item_id 聚合且保持 seq 升序。
func loadExternalRefsByItems(ctx context.Context, db bun.IDB, itemIDs []string) (map[string][]ExternalRefRow, error) {
	out := make(map[string][]ExternalRefRow, len(itemIDs))
	if len(itemIDs) == 0 {
		return out, nil
	}
	var rows []ExternalRefRow
	if err := db.NewSelect().Model(&rows).
		Where("item_id IN (?)", bun.In(itemIDs)).
		OrderExpr("item_id ASC, seq ASC").
		Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "load external refs by items")
	}
	for _, r := range rows {
		out[r.ItemID] = append(out[r.ItemID], r)
	}
	return out, nil
}

// itemMutationContext 汇总判定时间线项编辑与删除能力所需的会话、渠道与连接器信息。
type itemMutationContext struct {
	convKind  Kind
	chatScope ChatScope
	peerType  string // Telegram 个人号对端类型：user、chat 或 channel
	viewer    identity.Subject
	registry  channel.Registry
	channels  map[string]*channel.Channel
	hasRefs   map[string]bool
	delivery  map[string]DeliveryStatus
}

// itemMutationAbility 是后端计算并下发给前端的单条消息操作权限，前端据此渲染编辑、删除按钮与删除范围选项。
type itemMutationAbility struct {
	CanEdit     bool
	CanDelete   bool
	DeleteModes []channel.DeleteScope
}

// computeItemMutationAbility 计算单条时间线项 it 对当前查看者的编辑和删除能力。
func computeItemMutationAbility(it *Item, mc *itemMutationContext) itemMutationAbility {
	if mc == nil || it == nil {
		return itemMutationAbility{}
	}
	if it.Kind == Event {
		return itemMutationAbility{}
	}
	isOwnMember := mc.viewer.Type == member.Type && it.ActorType == MemberActor && it.ActorID == mc.viewer.ID
	if it.Kind == Note {
		if !isOwnMember {
			return itemMutationAbility{}
		}
		return itemMutationAbility{
			CanEdit:     true,
			CanDelete:   true,
			DeleteModes: []channel.DeleteScope{channel.DeleteForEveryone},
		}
	}
	// 内部聊天：作者本人随时可编辑和删除自己发出的消息
	if mc.convKind == Chat && mc.chatScope == ChatInternal {
		if !isOwnMember {
			return itemMutationAbility{}
		}
		return itemMutationAbility{
			CanEdit:     true,
			CanDelete:   true,
			DeleteModes: []channel.DeleteScope{channel.DeleteForEveryone},
		}
	}
	// 外部渠道消息（外部商务聊天或服务型会话）：按渠道能力声明判定
	if it.ChannelID == nil || *it.ChannelID == "" {
		return itemMutationAbility{}
	}
	ch := mc.channels[*it.ChannelID]
	if ch == nil || !ch.Enabled {
		return itemMutationAbility{}
	}
	var conn channel.Connector
	if mc.registry != nil {
		conn, _ = mc.registry.Connector(ch.Kind)
	}
	if conn == nil {
		return itemMutationAbility{}
	}
	caps := conn.Capabilities()

	// 尚未送达或发送失败的本地消息：不能编辑，但允许直接本地删除
	delStatus, hasDelivery := mc.delivery[it.ID]
	if hasDelivery && delStatus != Delivered {
		if !it.ActorType.IsExternal() {
			return itemMutationAbility{
				CanDelete:   true,
				DeleteModes: []channel.DeleteScope{channel.DeleteForEveryone},
			}
		}
		return itemMutationAbility{}
	}

	needsRemoteRef := caps.Transport == channel.TransportLongConnection || caps.Transport == channel.TransportWebhook
	hasRemoteRef := !needsRemoteRef || mc.hasRefs[it.ID]

	var ab itemMutationAbility
	if caps.SupportsEdit && hasRemoteRef && !it.ActorType.IsExternal() {
		ab.CanEdit = true
	}
	if caps.SupportsDelete && hasRemoteRef {
		switch ch.Kind {
		case channel.TelegramAccount:
			// Telegram 个人号单聊和普通群支持删双方消息且可选双向或仅自己删除；超级群固定为全员删除
			ab.CanDelete = true
			if mc.peerType == "channel" {
				ab.DeleteModes = []channel.DeleteScope{channel.DeleteForEveryone}
			} else {
				ab.DeleteModes = []channel.DeleteScope{channel.DeleteForEveryone, channel.DeleteForSelf}
			}
		case channel.Telegram:
			ab.CanDelete = true
			ab.DeleteModes = []channel.DeleteScope{channel.DeleteForEveryone}
		default:
			if !it.ActorType.IsExternal() {
				ab.CanDelete = true
				if caps.SupportsDeleteMode {
					ab.DeleteModes = []channel.DeleteScope{channel.DeleteForEveryone, channel.DeleteForSelf}
				} else {
					ab.DeleteModes = []channel.DeleteScope{channel.DeleteForEveryone}
				}
			}
		}
	}
	return ab
}

// pushContactMutation 在事务提交后通知网页端联系人刷新时间线（适用于网页聊天插件和商务沟通链接）。
func pushContactMutation(ctx context.Context, tx database.Tx, down Downstream, c *Conversation, seq int64) {
	if down.ContactPush == nil || c.ContactID == nil || c.ChannelID == nil {
		return
	}
	notify, chID, contactID := down.ContactPush, *c.ChannelID, *c.ContactID
	ev := push.Event{Type: pushType(c.Kind), ID: c.ID, Seq: seq}
	tx.AfterCommit(func(ctx context.Context) error {
		return errors.Wrap(notify(ctx, chID, contactID, ev), "push message mutation to contact")
	})
}

// pushMemberMutation 在事务提交后通知能看到会话的成员刷新时间线与列表。
func pushMemberMutation(ctx context.Context, tx database.Tx, down Downstream, c *Conversation, itemSeq int64) error {
	if down.Hub == nil {
		return nil
	}
	audience, err := audienceOf(ctx, tx, down.Roles, c, nil)
	if err != nil {
		return err
	}
	if len(audience) == 0 {
		return nil
	}
	hub, tenant, ev := down.Hub, c.TenantID, push.Event{
		Type: pushType(c.Kind), ID: c.ID, Seq: c.LastSeq, ItemSeq: itemSeq,
	}
	tx.AfterCommit(func(ctx context.Context) error {
		return errors.Wrap(push.Send(ctx, hub, tenant, audience, ev), "push message mutation to members")
	})
	return nil
}

// SyncExternalEditParams 是外部渠道推送的消息编辑同步参数。
type SyncExternalEditParams struct {
	TenantID      string
	ChannelID     string
	ScopeKey      string
	ExternalMsgID string
	Text          string
	EditedAt      time.Time
}

// SyncExternalEdit 把外部渠道（如 Telegram 客户端或 Bot Webhook）推送的消息编辑同步到本地时间线修订表，
// 清除旧的译文缓存并触发重新翻译、全文检索更新与成员实时推送。
type SyncExternalEdit struct {
	db   *bun.DB
	down Downstream
}

// NewSyncExternalEdit 返回外部编辑同步动作。
func NewSyncExternalEdit(db *bun.DB, down Downstream) *SyncExternalEdit {
	return &SyncExternalEdit{db: db, down: down}
}

// Handle 幂等写入外部编辑修订；找不到映射、已删除或该版正文与时间已应用过时返回 false。
func (a *SyncExternalEdit) Handle(ctx context.Context, p SyncExternalEditParams) (bool, error) {
	scopeKey := strings.TrimSpace(p.ScopeKey)
	extMsgID := strings.TrimSpace(p.ExternalMsgID)
	if p.ChannelID == "" || scopeKey == "" || extMsgID == "" {
		return false, nil
	}
	at := p.EditedAt
	if at.IsZero() {
		at = database.Now()
	}
	updated := false
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		var ref ExternalRefRow
		err := tx.NewSelect().Model(&ref).
			Where("channel_id = ? AND scope_key = ? AND external_msg_id = ?", p.ChannelID, scopeKey, extMsgID).
			Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "lookup external ref for edit sync")
		}
		if p.TenantID != "" && ref.TenantID != p.TenantID {
			return nil
		}
		c, err := find(ctx, tx, ref.TenantID, ref.ConversationID, true)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var item Item
		err = tx.NewSelect().Model(&item).
			Where("id = ? AND tenant_id = ? AND conversation_id = ?", ref.ItemID, c.TenantID, c.ID).
			For("UPDATE").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "lock item for external edit sync")
		}
		deleted, err := tx.NewSelect().Table("message_deletions").Where("item_id = ?", item.ID).Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "check deletion before external edit sync")
		}
		if deleted {
			return nil
		}

		// 检查最新修订：内容未变或远端编辑时间早于已有最新修订时幂等跳过（天然消除本端发起编辑的回声和乱序）
		var latest struct {
			Revision  int       `bun:"revision"`
			Text      string    `bun:"text"`
			CreatedAt time.Time `bun:"created_at"`
		}
		hasRev := true
		err = tx.NewRaw(`SELECT revision, text, created_at FROM message_revisions WHERE item_id = ? ORDER BY revision DESC LIMIT 1`, item.ID).
			Scan(ctx, &latest)
		if errors.Is(err, sql.ErrNoRows) {
			hasRev = false
		} else if err != nil {
			return errors.Wrap(err, "load latest revision for external edit sync")
		}
		newText := strings.TrimSpace(p.Text)
		if hasRev {
			if latest.Text == newText || at.Before(latest.CreatedAt) {
				return nil
			}
		} else if strings.TrimSpace(item.Content.Text) == newText {
			// 首版正文一致时，若带有外部编辑时间且此前没有修订，仅在需要补记编辑时间时写入
			return nil
		}

		nextRev := latest.Revision + 1
		if _, err := tx.NewRaw(`INSERT INTO message_revisions (item_id, revision, tenant_id, conversation_id, text, original_text, language, editor_type, editor_id, source, created_at)
			VALUES (?, ?, ?, ?, ?, '', '', ?, ?, ?, ?)`,
			item.ID, nextRev, c.TenantID, c.ID, newText, string(item.ActorType), item.ActorID, mutationSourceExternal, at).Exec(ctx); err != nil {
			return errors.Wrap(err, "insert external message revision")
		}

		if err := clearStaleTranslationsAndNotifyEdit(ctx, tx, a.down, c, &item, newText); err != nil {
			return err
		}
		updated = true
		return nil
	})
	return updated, err
}

// SyncExternalDeleteParams 是外部渠道推送的批量删除同步参数。
type SyncExternalDeleteParams struct {
	TenantID       string
	ChannelID      string
	ScopeKey       string
	ExternalMsgIDs []string
	DeletedAt      time.Time
}

// SyncExternalDelete 把外部渠道（如 Telegram 客户端）推送的消息删除事件同步到本地时间线删除表，
// 移除搜索索引并实时推送给相关工作区成员。
type SyncExternalDelete struct {
	db   *bun.DB
	down Downstream
}

// NewSyncExternalDelete 返回外部删除同步动作。
func NewSyncExternalDelete(db *bun.DB, down Downstream) *SyncExternalDelete {
	return &SyncExternalDelete{db: db, down: down}
}

// Handle 按 (channel_id, scope_key, external_msg_ids) 定位并幂等标记本地消息已删除，返回本次新标记的条目数。
func (a *SyncExternalDelete) Handle(ctx context.Context, p SyncExternalDeleteParams) (int, error) {
	scopeKey := strings.TrimSpace(p.ScopeKey)
	if p.ChannelID == "" || scopeKey == "" || len(p.ExternalMsgIDs) == 0 {
		return 0, nil
	}
	msgIDs := make([]string, 0, len(p.ExternalMsgIDs))
	for _, id := range p.ExternalMsgIDs {
		if id = strings.TrimSpace(id); id != "" {
			msgIDs = append(msgIDs, id)
		}
	}
	if len(msgIDs) == 0 {
		return 0, nil
	}
	at := p.DeletedAt
	if at.IsZero() {
		at = database.Now()
	}
	var refs []ExternalRefRow
	q := a.db.NewSelect().Model(&refs).
		Where("channel_id = ? AND scope_key = ? AND external_msg_id IN (?)", p.ChannelID, scopeKey, bun.In(msgIDs))
	if p.TenantID != "" {
		q = q.Where("tenant_id = ?", p.TenantID)
	}
	if err := q.Scan(ctx); err != nil {
		return 0, errors.Wrap(err, "lookup external refs for delete sync")
	}
	if len(refs) == 0 {
		return 0, nil
	}

	// 按会话分组处理，避免跨会话锁冲突
	type convKey struct {
		tenantID string
		convID   string
	}
	byConv := map[convKey][]string{}
	seenItem := map[string]bool{}
	for _, r := range refs {
		if seenItem[r.ItemID] {
			continue
		}
		seenItem[r.ItemID] = true
		k := convKey{tenantID: r.TenantID, convID: r.ConversationID}
		byConv[k] = append(byConv[k], r.ItemID)
	}

	totalDeleted := 0
	for k, itemIDs := range byConv {
		err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
			c, err := find(ctx, tx, k.tenantID, k.convID, true)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			changed := 0
			var lastSeq int64
			for _, itemID := range itemIDs {
				var it Item
				err := tx.NewSelect().Model(&it).
					Where("id = ? AND tenant_id = ? AND conversation_id = ?", itemID, c.TenantID, c.ID).
					For("UPDATE").Scan(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return errors.Wrap(err, "lock item for external delete sync")
				}
				res, err := tx.NewRaw(`INSERT INTO message_deletions (item_id, tenant_id, conversation_id, actor_type, actor_id, scope, source, created_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (item_id) DO NOTHING`,
					it.ID, c.TenantID, c.ID, string(SystemActor), "external:"+p.ChannelID, string(channel.DeleteForEveryone), mutationSourceExternal, at).Exec(ctx)
				if err != nil {
					return errors.Wrap(err, "insert external message deletion")
				}
				n, err := res.RowsAffected()
				if err != nil {
					return errors.Wrap(err, "check inserted external message deletion")
				}
				if n > 0 {
					changed++
					if it.Seq > lastSeq {
						lastSeq = it.Seq
					}
					if err := SearchIndex.Sync(ctx, tx, it.ID); err != nil {
						return err
					}
				}
			}
			if changed > 0 {
				totalDeleted += changed
				if err := pushMemberMutation(ctx, tx, a.down, c, lastSeq); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return totalDeleted, err
		}
	}
	return totalDeleted, nil
}

// EditMessageByContact 允许网页渠道访客编辑自己发出的消息，实时同步到坐席工作台并触发重译与索引更新。
type EditMessageByContact struct {
	db   *bun.DB
	down Downstream
}

// NewEditMessageByContact 返回网页访客编辑自己消息的动作。
func NewEditMessageByContact(db *bun.DB, down Downstream) *EditMessageByContact {
	return &EditMessageByContact{db: db, down: down}
}

// Handle 由联系人 sub 在渠道 channelID 中编辑自己发出的消息 itemID。
func (a *EditMessageByContact) Handle(ctx context.Context, sub identity.Subject, channelID, itemID, text string) (*ContactItemDTO, error) {
	if sub.Type != contact.Type {
		return nil, ErrForbidden.New()
	}
	text = strings.TrimSpace(text)
	var item Item
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		if err := tx.NewSelect().Model(&item).
			Where("id = ? AND tenant_id = ?", itemID, sub.Tenant).
			For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound.New()
			}
			return errors.Wrap(err, "load contact item for edit")
		}
		c, err := findForContact(ctx, tx, sub, channelID, item.ConversationID, true)
		if err != nil {
			return err
		}
		if item.Kind != Message || item.Visibility != Everyone || item.ActorType != ContactActor || item.ActorID != sub.ID {
			return ErrMessageNotAuthor.New()
		}
		deleted, err := tx.NewSelect().Table("message_deletions").Where("item_id = ?", item.ID).Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "check deletion before contact edit")
		}
		if deleted {
			return ErrMessageNotEditable.New()
		}
		hasAttachments, err := tx.NewSelect().Table("timeline_attachments").Where("item_id = ?", item.ID).Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "check attachments before contact edit")
		}
		if text == "" && !hasAttachments {
			return ErrEmptyMessage.New()
		}
		var next int
		if err := tx.NewRaw("SELECT coalesce(max(revision), 0) + 1 FROM message_revisions WHERE item_id = ?", item.ID).
			Scan(ctx, &next); err != nil {
			return errors.Wrap(err, "next contact message revision")
		}
		at := database.Now()
		if _, err := tx.NewRaw(`INSERT INTO message_revisions (item_id, revision, tenant_id, conversation_id, text, original_text, language, editor_type, editor_id, source, created_at)
			VALUES (?, ?, ?, ?, ?, '', '', ?, ?, ?, ?)`,
			item.ID, next, c.TenantID, c.ID, text, string(ContactActor), sub.ID, mutationSourceLocal, at).Exec(ctx); err != nil {
			return errors.Wrap(err, "insert contact message revision")
		}
		if err := clearStaleTranslationsAndNotifyEdit(ctx, tx, a.down, c, &item, text); err != nil {
			return err
		}
		pushContactMutation(ctx, tx, a.down, c, item.Seq)
		return nil
	})
	if err != nil {
		return nil, err
	}
	dtos, err := toContactItemDTOs(ctx, a.db, a.down.Media, channelID, []Item{item})
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// DeleteMessagesByContact 允许网页渠道访客删除自己发出的一条或多条消息，实时同步到坐席工作台与访客其他标签页。
type DeleteMessagesByContact struct {
	db   *bun.DB
	down Downstream
}

// NewDeleteMessagesByContact 返回网页访客删除自己消息的动作。
func NewDeleteMessagesByContact(db *bun.DB, down Downstream) *DeleteMessagesByContact {
	return &DeleteMessagesByContact{db: db, down: down}
}

// Handle 由联系人 sub 在渠道 channelID 中批量删除自己发出的消息 itemIDs。
func (a *DeleteMessagesByContact) Handle(ctx context.Context, sub identity.Subject, channelID string, itemIDs []string) error {
	if sub.Type != contact.Type {
		return ErrForbidden.New()
	}
	if len(itemIDs) == 0 {
		return nil
	}
	var items []Item
	if err := a.db.NewSelect().Model(&items).
		Where("id IN (?) AND tenant_id = ?", bun.In(itemIDs), sub.Tenant).
		Scan(ctx); err != nil {
		return errors.Wrap(err, "load contact items for delete")
	}
	if len(items) == 0 {
		return ErrNotFound.New()
	}
	byConv := map[string][]string{}
	for _, it := range items {
		byConv[it.ConversationID] = append(byConv[it.ConversationID], it.ID)
	}
	at := database.Now()
	for convID, ids := range byConv {
		err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
			c, err := findForContact(ctx, tx, sub, channelID, convID, true)
			if err != nil {
				return err
			}
			var lastSeq int64
			for _, id := range ids {
				var it Item
				if err := tx.NewSelect().Model(&it).
					Where("id = ? AND tenant_id = ? AND conversation_id = ?", id, c.TenantID, c.ID).
					For("UPDATE").Scan(ctx); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return ErrNotFound.New()
					}
					return errors.Wrap(err, "lock contact item for delete")
				}
				if it.Kind != Message || it.Visibility != Everyone || it.ActorType != ContactActor || it.ActorID != sub.ID {
					return ErrMessageNotAuthor.New()
				}
				if _, err := tx.NewRaw(`INSERT INTO message_deletions (item_id, tenant_id, conversation_id, actor_type, actor_id, scope, source, created_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (item_id) DO NOTHING`,
					it.ID, c.TenantID, c.ID, string(ContactActor), sub.ID, string(channel.DeleteForEveryone), mutationSourceLocal, at).Exec(ctx); err != nil {
					return errors.Wrap(err, "insert contact message deletion")
				}
				if err := SearchIndex.Sync(ctx, tx, it.ID); err != nil {
					return err
				}
				if it.Seq > lastSeq {
					lastSeq = it.Seq
				}
			}
			if err := pushMemberMutation(ctx, tx, a.down, c, lastSeq); err != nil {
				return err
			}
			pushContactMutation(ctx, tx, a.down, c, lastSeq)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// clearStaleTranslationsAndNotifyEdit 清除被编辑消息的旧译文缓存，通知订阅编辑事件的下游（如翻译）并更新搜索索引和成员推送。
func clearStaleTranslationsAndNotifyEdit(ctx context.Context, tx database.Tx, down Downstream, c *Conversation, item *Item, newText string) error {
	if item.Derived != nil {
		_, hasLang := item.Derived["language"]
		_, hasTr := item.Derived["translations"]
		_, hasVer := item.Derived["verified_language"]
		if hasLang || hasTr || hasVer {
			delete(item.Derived, "language")
			delete(item.Derived, "translations")
			delete(item.Derived, "verified_language")
			if _, err := tx.NewUpdate().Model((*Item)(nil)).Set("derived = ?", item.Derived).
				Where("id = ? AND tenant_id = ?", item.ID, c.TenantID).Exec(ctx); err != nil {
				return errors.Wrap(err, "clear stale translations on edit")
			}
		}
	}
	editedItem := *item
	editedItem.Content.Text = newText
	for _, sink := range down.Sinks {
		if sink.OnEdit && sink.accepts(&editedItem) {
			if err := sink.Topic.Publish(ctx, tx, Appended{TenantID: c.TenantID, ConversationID: c.ID, ItemID: item.ID, Seq: item.Seq}); err != nil {
				return err
			}
		}
	}
	if err := SearchIndex.Sync(ctx, tx, item.ID); err != nil {
		return err
	}
	return pushMemberMutation(ctx, tx, down, c, item.Seq)
}

package conversation

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

var (
	// ErrMessageNotAuthor 是不是作者本人编辑或删除这条消息。
	ErrMessageNotAuthor = errorx.Define(errorx.PermissionDenied, "conversation.message_not_author")
	// ErrMessageNotEditable 是这条消息当前不支持编辑（例如渠道不支持原地编辑、尚未送达或已删除）。
	ErrMessageNotEditable = errorx.Define(errorx.Conflict, "conversation.message_not_editable")
	// ErrMessageNotDeletable 是这条消息当前不支持删除（例如渠道不支持删除或超出权限）。
	ErrMessageNotDeletable = errorx.Define(errorx.Conflict, "conversation.message_not_deletable")
)

// EditMessageBody 是编辑消息的请求体：支持纯文本正文或媒体说明，外部渠道可选携带确认译文或服务端自动翻译参数。
type EditMessageBody struct {
	Text          string                `json:"text" maxLength:"10000" doc:"新的正文或媒体说明（纯文本消息不能为空，带附件消息可为空）"`
	Translation   *Translation          `json:"translation,omitempty" doc:"可选：成员确认后的对外译文"`
	AutoTranslate *AutoTranslateRequest `json:"auto_translate,omitempty" doc:"可选：由服务端先翻译后再发往外部渠道"`
}

// EditMessageInput 是编辑消息的 HTTP 请求。
type EditMessageInput struct {
	ID     string `path:"id" format:"uuid"`
	ItemID string `path:"item_id" format:"uuid"`
	Body   EditMessageBody
}

// EditMessage 原地编辑一条消息或内部备注：
// 内部聊天与网页渠道直接落库并实时推送；外部长连接/Webhook 渠道（如 Telegram 个人号、Telegram Bot）先同步调用远端编辑接口，确认后再写入修订。
type EditMessage struct {
	db       *bun.DB
	registry channel.Registry
	down     Downstream
}

// NewEditMessage 返回编辑消息的动作；registry 用于查找外部渠道连接器，down 用于提交后通知下游与成员/网页端推送。
func NewEditMessage(db *bun.DB, registry channel.Registry, down Downstream) *EditMessage {
	return &EditMessage{db: db, registry: registry, down: down}
}

// Handle 由成员 sub 编辑会话 conversationID 中的消息 itemID，返回编辑后的时间线项。
func (a *EditMessage) Handle(ctx context.Context, sub identity.Subject, conversationID, itemID string, body EditMessageBody) (*ItemDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	rawText := strings.TrimSpace(body.Text)

	// 1. 只读预检：加载会话、消息、附件、送达状态、外部映射与渠道能力，避免把网络 RPC 放进数据库事务里
	c, err := findVisible(ctx, a.db, sub, conversationID, false)
	if err != nil {
		return nil, err
	}
	if c.Kind != Chat {
		if err := authorize(sub, auth.ConversationsReply); err != nil {
			return nil, err
		}
	}
	var item Item
	if err := a.db.NewSelect().Model(&item).
		Where("id = ? AND tenant_id = ? AND conversation_id = ?", itemID, c.TenantID, c.ID).
		Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound.New()
		}
		return nil, errors.Wrap(err, "load item for edit")
	}
	deleted, err := a.db.NewSelect().Table("message_deletions").Where("item_id = ?", item.ID).Exists(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "check deletion before edit")
	}
	if deleted {
		return nil, ErrMessageNotEditable.New()
	}
	hasAttachments, err := a.db.NewSelect().Table("timeline_attachments").Where("item_id = ?", item.ID).Exists(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "check attachments before edit")
	}
	if rawText == "" && !hasAttachments {
		return nil, ErrEmptyMessage.New()
	}

	mc, ch, refs, err := a.loadItemMutationContext(ctx, sub, c, []Item{item})
	if err != nil {
		return nil, err
	}
	ab := computeItemMutationAbility(&item, mc)
	if !ab.CanEdit {
		if (item.Kind == Note || (c.Kind == Chat && mc.chatScope == ChatInternal)) &&
			(item.ActorType != MemberActor || item.ActorID != sub.ID) {
			return nil, ErrMessageNotAuthor.New()
		}
		return nil, ErrMessageNotEditable.New()
	}

	// 2. 计算实际对外部发出的正文与可选原文/目标语言
	outboundText := rawText
	originalText := ""
	language := ""
	isExternal := item.Kind == Message && ch != nil && !(c.Kind == Chat && mc.chatScope == ChatInternal)
	if isExternal && rawText != "" {
		if body.Translation != nil {
			outboundText = strings.TrimSpace(body.Translation.Text)
			originalText = rawText
			language = strings.TrimSpace(body.Translation.Language)
		} else if body.AutoTranslate != nil && a.down.AutoTranslate != nil {
			trCtx, cancel := context.WithTimeout(ctx, autoTranslateBudget)
			translated, resolvedLang, needed, trErr := a.down.AutoTranslate(trCtx, AutoTranslateJob{
				TenantID:       c.TenantID,
				ConversationID: c.ID,
				MemberID:       sub.ID,
				Text:           rawText,
				Language:       strings.TrimSpace(body.AutoTranslate.Language),
				Tone:           strings.TrimSpace(body.AutoTranslate.Tone),
			})
			cancel()
			if trErr != nil {
				return nil, ErrAutoTranslateFailed.Wrap(trErr)
			}
			if needed && strings.TrimSpace(translated) != "" {
				outboundText = strings.TrimSpace(translated)
				originalText = rawText
				language = strings.TrimSpace(resolvedLang)
			}
		}
	}

	// 3. 远端同步确认：对长连接/Webhook/虚拟外部渠道先调用 MessageMutator，确认后再提交本地数据库
	editedAt := database.Now()
	notifyContact := false
	if isExternal {
		conn, err := a.registry.Connector(ch.Kind)
		if err != nil {
			return nil, err
		}
		caps := conn.Capabilities()
		if caps.Transport == channel.TransportRealtimeHub {
			notifyContact = true
		} else {
			mutator, ok := conn.(channel.MessageMutator)
			if !ok {
				return nil, ErrMessageNotEditable.New()
			}
			target, _, _, err := resolveDeliveryTarget(ctx, a.db, c, ch, &item)
			if err != nil {
				return nil, err
			}
			itemRefs := refs[item.ID]
			if len(itemRefs) == 0 {
				return nil, ErrMessageNotEditable.New()
			}
			primaryRef := itemRefs[0]
			remoteAt, err := mutator.EditMessage(ctx, channel.EditMessageRequest{
				Channel:          ch,
				ConversationID:   c.ID,
				ConversationKind: string(c.Kind),
				Target:           target,
				ItemID:           item.ID,
				Seq:              item.Seq,
				ScopeKey:         primaryRef.ScopeKey,
				ExternalMsgID:    primaryRef.ExternalMsgID,
				HasMedia:         hasAttachments,
				Text:             outboundText,
				Mentions:         item.Content.ExternalMentions,
			})
			if err != nil {
				return nil, err
			}
			if !remoteAt.IsZero() {
				editedAt = remoteAt
			}
		}
	}

	// 4. 本地事务落库：追加新修订、清旧译文、通知下游、更新全文索引并推送成员与网页访客
	err = database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		lockedConv, err := findVisible(ctx, tx, sub, conversationID, true)
		if err != nil {
			return err
		}
		if err := tx.NewSelect().Model(&item).
			Where("id = ? AND tenant_id = ? AND conversation_id = ?", itemID, lockedConv.TenantID, lockedConv.ID).
			For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound.New()
			}
			return errors.Wrap(err, "lock item for edit commit")
		}
		deleted, err := tx.NewSelect().Table("message_deletions").Where("item_id = ?", item.ID).Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "check deletion in edit tx")
		}
		if deleted {
			return ErrMessageNotEditable.New()
		}
		var next int
		if err := tx.NewRaw("SELECT coalesce(max(revision), 0) + 1 FROM message_revisions WHERE item_id = ?", item.ID).
			Scan(ctx, &next); err != nil {
			return errors.Wrap(err, "next message revision")
		}
		if _, err := tx.NewRaw(`INSERT INTO message_revisions (item_id, revision, tenant_id, conversation_id, text, original_text, language, editor_type, editor_id, source, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, next, lockedConv.TenantID, lockedConv.ID, outboundText, originalText, language,
			string(actorOf(sub)), sub.ID, mutationSourceLocal, editedAt).Exec(ctx); err != nil {
			return errors.Wrap(err, "insert message revision")
		}
		if err := clearStaleTranslationsAndNotifyEdit(ctx, tx, a.down, lockedConv, &item, outboundText); err != nil {
			return err
		}
		if notifyContact {
			pushContactMutation(ctx, tx, a.down, lockedConv, item.Seq)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	dtos, err := toItemDTOsWithContext(ctx, a.db, a.down.Media, []Item{item}, mc)
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// loadItemMutationContext 加载计算一批时间线项编辑与删除能力所需的会话元数据、渠道、送达状态与外部消息映射。
func (a *EditMessage) loadItemMutationContext(ctx context.Context, sub identity.Subject, c *Conversation, items []Item) (*itemMutationContext, *channel.Channel, map[string][]ExternalRefRow, error) {
	return loadConversationMutationContext(ctx, a.db, a.registry, sub, c, items)
}

// loadConversationMutationContext 为会话 c 中的一批时间线项组装统一的编辑/删除权限计算上下文。
func loadConversationMutationContext(ctx context.Context, db bun.IDB, registry channel.Registry, sub identity.Subject, c *Conversation, items []Item) (*itemMutationContext, *channel.Channel, map[string][]ExternalRefRow, error) {
	mc := &itemMutationContext{
		convKind: c.Kind,
		viewer:   sub,
		registry: registry,
		channels: map[string]*channel.Channel{},
		hasRefs:  map[string]bool{},
		delivery: map[string]DeliveryStatus{},
	}
	if c.Kind == Chat {
		var meta struct {
			Scope    ChatScope      `bun:"scope"`
			PeerMeta map[string]any `bun:"peer_meta"`
		}
		if err := db.NewSelect().Table("chats").Column("scope", "peer_meta").
			Where("conversation_id = ?", c.ID).Scan(ctx, &meta); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, errors.Wrap(err, "load chat meta for mutation context")
		}
		mc.chatScope = meta.Scope
		if pt, _ := meta.PeerMeta["peer_type"].(string); pt != "" {
			mc.peerType = pt
		}
	}
	if len(items) == 0 {
		return mc, nil, map[string][]ExternalRefRow{}, nil
	}
	ids := make([]string, len(items))
	var chIDs []string
	seenCh := map[string]bool{}
	for i := range items {
		ids[i] = items[i].ID
		if items[i].ChannelID != nil && *items[i].ChannelID != "" && !seenCh[*items[i].ChannelID] {
			seenCh[*items[i].ChannelID] = true
			chIDs = append(chIDs, *items[i].ChannelID)
		}
	}
	if len(chIDs) > 0 {
		var rows []channel.Channel
		if err := db.NewSelect().Model(&rows).Where("id IN (?)", bun.In(chIDs)).Scan(ctx); err != nil {
			return nil, nil, nil, errors.Wrap(err, "load channels for mutation context")
		}
		for i := range rows {
			ch := rows[i]
			mc.channels[ch.ID] = &ch
		}
	}
	var deliveries []Delivery
	if err := db.NewSelect().Model(&deliveries).Where("item_id IN (?)", bun.In(ids)).Scan(ctx); err != nil {
		return nil, nil, nil, errors.Wrap(err, "load deliveries for mutation context")
	}
	for _, d := range deliveries {
		mc.delivery[d.ItemID] = d.Status
	}
	refs, err := loadExternalRefsByItems(ctx, db, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	for itemID, list := range refs {
		if len(list) > 0 {
			mc.hasRefs[itemID] = true
		}
	}
	var primaryCh *channel.Channel
	if len(items) == 1 && items[0].ChannelID != nil {
		primaryCh = mc.channels[*items[0].ChannelID]
	}
	return mc, primaryCh, refs, nil
}

// HTTP 处理 PATCH /t/{slug}/api/conversations/{id}/items/{item_id}。
func (a *EditMessage) HTTP(ctx context.Context, in *EditMessageInput) (*ItemOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.ItemID, in.Body)
	if err != nil {
		return nil, err
	}
	return &ItemOutput{Body: *dto}, nil
}

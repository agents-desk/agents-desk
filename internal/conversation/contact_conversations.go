package conversation

import (
	"context"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

// ListContactConversationsInput 是列出单个联系人全部可见会话的请求参数。
type ListContactConversationsInput struct {
	page.CursorParams
	ID string `path:"id" format:"uuid" doc:"联系人 ID"`
}

// ContactConversationDTO 是联系人名下的单条会话摘要，统一覆盖服务型会话与外部商务聊天，
// 用于联系人右侧档案和收件箱详情中的“历史会话”列表。
type ContactConversationDTO struct {
	ID                  string             `json:"id"`
	Kind                Kind               `json:"kind" doc:"会话类型：service（服务型会话）或 chat（外部商务聊天）"`
	Status              Status             `json:"status,omitempty" doc:"服务型会话的状态（open、snoozed 或 closed）；chat 为空"`
	ChatScope           ChatScope          `json:"chat_scope,omitempty" doc:"聊天范围（external 或 internal）；仅 kind=chat 时给出"`
	ChatMode            ChatMode           `json:"chat_mode,omitempty" doc:"聊天模式（direct 或 group）；仅 kind=chat 时给出"`
	Channel             *channel.Summary   `json:"channel,omitempty" doc:"会话所属渠道（个人商务渠道附带 owner_member_id）"`
	Rating              *Rating            `json:"rating,omitempty" doc:"客户最近一次的评价；仅服务型会话且已评价时给出"`
	Preview             string             `json:"preview" doc:"最近一条消息的文字摘要（非本人消息优先显示我的语言译文）"`
	PreviewAttachment   *PreviewAttachment `json:"preview_attachment,omitempty" doc:"最近一条消息附带图片或文件时的摘要"`
	PreviewItemID       string             `json:"preview_item_id,omitempty" doc:"最近一条消息的 ID，仅在还缺当前成员语言译文时给出"`
	PreviewUntranslated bool               `json:"preview_untranslated,omitempty" doc:"最近一条消息对当前成员是否还缺译文"`
	Unread              bool               `json:"unread" doc:"是否有当前成员尚未读到的消息或内部备注"`
	UnreadCount         int                `json:"unread_count" doc:"当前成员未读消息条数"`
	LastMessageAt       time.Time          `json:"last_message_at"`
	CreatedAt           time.Time          `json:"created_at"`
}

// ListContactConversationsOutput 是一页联系人会话摘要。
type ListContactConversationsOutput struct {
	Body page.Cursor[ContactConversationDTO]
}

// ListContactConversations 列出当前成员可见的某个联系人的全部会话（服务型会话与外部商务聊天），按最近活动时间倒序排列。
type ListContactConversations struct {
	db *bun.DB
}

// NewListContactConversations 返回联系人会话列表的动作。
func NewListContactConversations(db *bun.DB) *ListContactConversations {
	return &ListContactConversations{db: db}
}

// Handle 返回 sub 在当前工作区能看到的联系人 in.ID 名下的一页会话（含 service 与 chat，不含垃圾会话），
// 过滤口径与 contact.ContactDTO.ConversationCount 保持一致。
func (a *ListContactConversations) Handle(ctx context.Context, sub identity.Subject, in *ListContactConversationsInput) (*page.Cursor[ContactConversationDTO], error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	if in == nil {
		in = &ListContactConversationsInput{}
	}

	var rows []Conversation
	q := a.db.NewSelect().Model(&rows).
		Where("conversation.tenant_id = ? AND conversation.contact_id = ? AND conversation.kind IN (?, ?) AND conversation.spam_at IS NULL",
			sub.Tenant, in.ID, Service, Chat)
	q = visible(q, sub)
	q = q.OrderExpr("conversation.last_message_at DESC, conversation.id DESC").Limit(in.Limit())

	var after timeKey
	if ok, err := in.After(&after); err != nil {
		return nil, err
	} else if ok {
		q = q.Where("(conversation.last_message_at, conversation.id) < (?, ?)", after.At, after.ID)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "list contact conversations")
	}

	items, err := toContactConversationDTOs(ctx, a.db, sub, rows)
	if err != nil {
		return nil, err
	}
	p := page.NewCursor(items, in.CursorParams, func(d ContactConversationDTO) any {
		return timeKey{At: d.LastMessageAt, ID: d.ID}
	})
	return &p, nil
}

// HTTP 处理 GET /t/{slug}/api/contacts/{id}/conversations。
func (a *ListContactConversations) HTTP(ctx context.Context, in *ListContactConversationsInput) (*ListContactConversationsOutput, error) {
	sub, _ := identity.FromContext(ctx)
	p, err := a.Handle(ctx, sub, in)
	if err != nil {
		return nil, err
	}
	return &ListContactConversationsOutput{Body: *p}, nil
}

// toContactConversationDTOs 把联系人名下的会话批量转换为轻量的 ContactConversationDTO，
// 仅加载渠道、聊天元数据、最后一条消息摘要（含译文与附件）以及未读计数。
func toContactConversationDTOs(ctx context.Context, db bun.IDB, sub identity.Subject, convs []Conversation) ([]ContactConversationDTO, error) {
	out := make([]ContactConversationDTO, len(convs))
	if len(convs) == 0 {
		return out, nil
	}

	ids := make([]string, len(convs))
	var chatIDs []string
	channelIDSet := map[string]struct{}{}
	var channelIDs []string
	addCh := func(id *string) {
		if id == nil || *id == "" {
			return
		}
		if _, ok := channelIDSet[*id]; !ok {
			channelIDSet[*id] = struct{}{}
			channelIDs = append(channelIDs, *id)
		}
	}
	for i := range convs {
		ids[i] = convs[i].ID
		addCh(convs[i].ChannelID)
		if convs[i].Kind == Chat {
			chatIDs = append(chatIDs, convs[i].ID)
		}
	}

	// 聊天型会话补充 chats 元数据（scope、mode 与渠道 ID）
	metaByID := map[string]ChatMeta{}
	if len(chatIDs) > 0 {
		var metas []ChatMeta
		if err := db.NewSelect().Model(&metas).
			Where("tenant_id = ? AND conversation_id IN (?)", sub.Tenant, bun.In(chatIDs)).
			Scan(ctx); err != nil {
			return nil, errors.Wrap(err, "load contact conversation chat metas")
		}
		for _, m := range metas {
			metaByID[m.ConversationID] = m
			addCh(m.ChannelID)
		}
	}

	// 批量加载所属渠道概要
	channels := map[string]channel.Summary{}
	if len(channelIDs) > 0 {
		var chRows []channel.Channel
		if err := db.NewSelect().Model(&chRows).Where("id IN (?)", bun.In(channelIDs)).Scan(ctx); err != nil {
			return nil, errors.Wrap(err, "load contact conversation channels")
		}
		for i := range chRows {
			channels[chRows[i].ID] = chRows[i].Summary()
		}
	}

	// 批量加载最近一条未删除消息作为预览（支持译文、编辑修订与附件摘要）
	language, err := MemberLanguage(ctx, db, sub)
	if err != nil {
		return nil, err
	}
	var lasts []Item
	err = db.NewRaw(`SELECT DISTINCT ON (ti.conversation_id) ti.* FROM timeline_items ti
		WHERE ti.conversation_id IN (?) AND ti.kind = ?
			AND NOT EXISTS (SELECT 1 FROM message_deletions md WHERE md.item_id = ti.id)
		ORDER BY ti.conversation_id, (ti.actor_type = ?), ti.seq DESC`,
		bun.In(ids), Message, SystemActor).Scan(ctx, &lasts)
	if err != nil {
		return nil, errors.Wrap(err, "load contact conversation previews")
	}
	if err := applyPreviewRevisions(ctx, db, lasts); err != nil {
		return nil, err
	}
	previews := make(map[string]*Item, len(lasts))
	lastIDs := make([]string, 0, len(lasts))
	for i := range lasts {
		previews[lasts[i].ConversationID] = &lasts[i]
		lastIDs = append(lastIDs, lasts[i].ID)
	}
	previewAttachments, err := loadPreviewAttachments(ctx, db, lastIDs)
	if err != nil {
		return nil, err
	}

	unreadCounts, err := chatUnreadCounts(ctx, db, sub, ids)
	if err != nil {
		return nil, err
	}

	for i, c := range convs {
		uCount := unreadCounts[c.ID]
		d := ContactConversationDTO{
			ID:            c.ID,
			Kind:          c.Kind,
			Unread:        uCount > 0,
			UnreadCount:   uCount,
			LastMessageAt: c.LastMessageAt,
			CreatedAt:     c.CreatedAt,
		}
		if c.Kind == Chat {
			m := metaByID[c.ID]
			scope := m.Scope
			if scope == "" {
				scope = ChatInternal
			}
			d.ChatScope = scope
			d.ChatMode = m.Mode
			if m.ChannelID != nil {
				if s, ok := channels[*m.ChannelID]; ok {
					d.Channel = &s
				}
			} else if c.ChannelID != nil {
				if s, ok := channels[*c.ChannelID]; ok {
					d.Channel = &s
				}
			}
		} else {
			d.Status = c.Status
			d.Rating = c.rating()
			if c.ChannelID != nil {
				if s, ok := channels[*c.ChannelID]; ok {
					d.Channel = &s
				}
			}
		}
		if p := previews[c.ID]; p != nil {
			d.Preview = previewText(p, sub.ID, language)
			d.PreviewAttachment = previewAttachments[p.ID]
			if untranslated(p, sub.ID, language) {
				d.PreviewItemID = p.ID
				d.PreviewUntranslated = true
			}
		}
		out[i] = d
	}
	return out, nil
}

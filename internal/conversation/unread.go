package conversation

import (
	"context"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/extgroup"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
)

// UnreadItemDTO 是收件箱顶部“未读”统一视图中的单条未读会话摘要，涵盖客服会话、@我、工单、内部聊天与商务沟通。
type UnreadItemDTO struct {
	ID                  string              `json:"id"`
	Kind                Kind                `json:"kind" doc:"会话类型：service（客服会话）、ticket（工单）或 chat（聊天）"`
	ChatScope           ChatScope           `json:"chat_scope,omitempty" doc:"聊天范围：internal（内部聊天）或 external（商务沟通）"`
	ChatMode            ChatMode            `json:"chat_mode,omitempty" doc:"聊天模式：direct（单聊）或 group（群聊）"`
	Mentioned           bool                `json:"mentioned,omitempty" doc:"是否存在尚未读到的 @我 提及"`
	Title               string              `json:"title" doc:"主标题：工单标题、群聊名称或聊天对象名称"`
	TicketNumber        int64               `json:"ticket_number,omitempty" doc:"工单编号（仅工单有值）"`
	TicketStatus        TicketStatus        `json:"ticket_status,omitempty" doc:"工单状态（仅工单有值）"`
	Priority            Priority            `json:"priority,omitempty" doc:"优先级"`
	Audience            channel.Audience    `json:"audience,omitempty" doc:"服务对象类型"`
	Channel             *channel.Summary    `json:"channel,omitempty" doc:"来源或所属渠道"`
	Contact             *contact.Summary    `json:"contact,omitempty" doc:"对方联系人概要"`
	ExternalGroup       *extgroup.Summary   `json:"external_group,omitempty" doc:"外部群概要"`
	Peer                *ChatParticipantDTO `json:"peer,omitempty" doc:"内部单聊对方成员资料"`
	UnreadCount         int                 `json:"unread_count" doc:"未读消息或内部备注条数"`
	Preview             string              `json:"preview" doc:"最近一条消息或备注的文字摘要"`
	PreviewActor        *Actor              `json:"preview_actor,omitempty" doc:"最近一条消息或备注的发起者"`
	PreviewAttachment   *PreviewAttachment  `json:"preview_attachment,omitempty" doc:"最近一条消息附带的附件摘要"`
	PreviewItemID       string              `json:"preview_item_id,omitempty" doc:"缺少当前成员语言译文的最新消息 ID"`
	PreviewUntranslated bool                `json:"preview_untranslated,omitempty" doc:"最新消息是否尚缺当前成员语言的译文"`
	PreviewRecalled     bool                `json:"preview_recalled,omitempty" doc:"最新消息是否已撤回"`
	WaitingSince        *time.Time          `json:"waiting_since,omitempty" doc:"客服会话开始等待回复的时间"`
	LastMessageAt       time.Time           `json:"last_message_at"`
	LastSeq             int64               `json:"last_seq"`
}

// ListUnreadInput 是统一未读列表的游标分页参数。
type ListUnreadInput struct {
	page.CursorParams
}

// ListUnreadOutput 是一页统一未读会话列表。
type ListUnreadOutput struct {
	Body page.Cursor[UnreadItemDTO]
}

// unreadScopeSQL 是“与当前成员相关且触发红标的未读会话”的统一条件（供 GetInbox、ListUnread 与 MarkAllRead 共用），
// 要求调用方已将 conversations 别名为 c，并左连接 conversation_reads r 与 conversation_mutes cmute。
// 规则：未读的 @我 穿透静音；其余（指派给我的打开客服会话、指派给我的未解决工单、我参与的聊天）仅在未静音时计入。
const unreadScopeSQL = `
	c.tenant_id = ?
	AND c.last_seq > coalesce(r.last_read_seq, 0)
	AND (
		(
			(
				(c.kind IN (?, ?) AND c.spam_at IS NULL)
				OR (c.kind = ? AND EXISTS (
					SELECT 1 FROM conversation_participants cp
					WHERE cp.conversation_id = c.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
				))
			)
			AND EXISTS (
				SELECT 1 FROM conversation_mentions m
				WHERE m.tenant_id = c.tenant_id AND m.conversation_id = c.id AND m.member_id = ?
					AND m.seq > coalesce(r.last_read_seq, 0)
			)
		)
		OR (
			cmute.conversation_id IS NULL
			AND (
				(c.kind = ? AND c.status = ? AND c.spam_at IS NULL AND c.assignee_type = ? AND c.assignee_id = ?)
				OR (c.kind = ? AND c.status <> ? AND c.assignee_type = ? AND c.assignee_id = ?)
				OR (c.kind = ? AND EXISTS (
					SELECT 1 FROM conversation_participants cp
					WHERE cp.conversation_id = c.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
				))
			)
		)
	)
	AND EXISTS (
		SELECT 1 FROM timeline_items t
		WHERE t.conversation_id = c.id
			AND t.seq > coalesce(r.last_read_seq, 0)
			AND t.kind IN (?, ?)
			AND t.actor_type <> ?
			AND NOT (t.actor_type = ? AND t.actor_id = ?)
	)`

// unreadScopeArgs 返回与 unreadScopeSQL 占位符严格一一对应的绑定参数。
func unreadScopeArgs(sub identity.Subject) []any {
	return []any{
		sub.Tenant,
		Service, Ticket,
		Chat, MemberActor, sub.ID,
		sub.ID,
		Service, Open, MemberActor, sub.ID,
		Ticket, TicketResolved, MemberActor, sub.ID,
		Chat, MemberActor, sub.ID,
		Message, Note, SystemActor, MemberActor, sub.ID,
	}
}

// ListUnread 返回当前成员在收件箱顶层红标对应的全部未读会话，按最新消息时间倒序排列。
type ListUnread struct {
	db    *bun.DB
	files *filesystem.Service
}

// NewListUnread 返回统一未读列表动作。
func NewListUnread(db *bun.DB, files ...*filesystem.Service) *ListUnread {
	var f *filesystem.Service
	if len(files) > 0 {
		f = files[0]
	}
	return &ListUnread{db: db, files: f}
}

// Handle 查询 sub 在当前工作区中的一页统一未读会话（涵盖客服会话、@我、工单、内部聊天与商务沟通）。
func (a *ListUnread) Handle(ctx context.Context, sub identity.Subject, in *ListUnreadInput) (*page.Cursor[UnreadItemDTO], error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	if in == nil {
		in = &ListUnreadInput{CursorParams: page.CursorParams{PerPage: 30}}
	} else if in.PerPage <= 0 {
		cp := *in
		cp.PerPage = 30
		in = &cp
	}
	if sub.Type != member.Type {
		empty := page.NewCursor([]UnreadItemDTO{}, in.CursorParams, func(d UnreadItemDTO) any {
			return timeKey{At: d.LastMessageAt, ID: d.ID}
		})
		return &empty, nil
	}

	var rows []Conversation
	q := a.db.NewSelect().Model(&rows).ModelTableExpr("conversations AS c").
		ColumnExpr("c.*").
		Join("LEFT JOIN conversation_reads r ON r.conversation_id = c.id AND r.member_id = ?", sub.ID).
		Join("LEFT JOIN conversation_mutes cmute ON cmute.conversation_id = c.id AND cmute.member_id = ?", sub.ID).
		Where(unreadScopeSQL, unreadScopeArgs(sub)...).
		OrderExpr("c.last_message_at DESC, c.id DESC").
		Limit(in.Limit())

	var after timeKey
	if ok, err := in.After(&after); err != nil {
		return nil, err
	} else if ok {
		q = q.Where("(c.last_message_at, c.id) < (?, ?)", after.At, after.ID)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "list unread conversations")
	}

	if len(rows) == 0 {
		empty := page.NewCursor([]UnreadItemDTO{}, in.CursorParams, func(d UnreadItemDTO) any {
			return timeKey{At: d.LastMessageAt, ID: d.ID}
		})
		return &empty, nil
	}

	ids := make([]string, len(rows))
	var serviceRows, ticketRows, chatRows []Conversation
	for i, c := range rows {
		ids[i] = c.ID
		switch c.Kind {
		case Ticket:
			ticketRows = append(ticketRows, c)
		case Chat:
			chatRows = append(chatRows, c)
		default:
			serviceRows = append(serviceRows, c)
		}
	}

	unreadCounts, err := chatUnreadCounts(ctx, a.db, sub, ids)
	if err != nil {
		return nil, err
	}
	mentionedSet, err := unreadMentionedSet(ctx, a.db, sub, ids)
	if err != nil {
		return nil, err
	}

	serviceByID := map[string]ConversationDTO{}
	if len(serviceRows) > 0 {
		dtos, err := toDTOs(ctx, a.db, sub, serviceRows)
		if err != nil {
			return nil, err
		}
		for _, d := range dtos {
			serviceByID[d.ID] = d
		}
	}
	ticketByID := map[string]TicketDTO{}
	if len(ticketRows) > 0 {
		dtos, err := toTicketDTOs(ctx, a.db, sub, ticketRows, false)
		if err != nil {
			return nil, err
		}
		for _, d := range dtos {
			ticketByID[d.ID] = d
		}
	}
	chatByID := map[string]ChatDTO{}
	if len(chatRows) > 0 {
		dtos, err := toChatDTOs(ctx, a.db, a.files, sub, chatRows, false)
		if err != nil {
			return nil, err
		}
		for _, d := range dtos {
			chatByID[d.ID] = d
		}
	}

	// 为工单补查最新一条非系统消息/备注作为统一列表的摘要预览
	ticketPreviews := map[string]ConversationDTO{}
	if len(ticketRows) > 0 {
		dtos, err := toDTOs(ctx, a.db, sub, ticketRows)
		if err != nil {
			return nil, err
		}
		for _, d := range dtos {
			ticketPreviews[d.ID] = d
		}
	}

	items := make([]UnreadItemDTO, 0, len(rows))
	for _, c := range rows {
		uCount := unreadCounts[c.ID]
		if uCount < 1 {
			uCount = 1
		}
		switch c.Kind {
		case Ticket:
			tk := ticketByID[c.ID]
			pv := ticketPreviews[c.ID]
			title := tk.TitleTranslated
			if title == "" {
				title = tk.Title
			}
			items = append(items, UnreadItemDTO{
				ID:                  tk.ID,
				Kind:                Ticket,
				Mentioned:           mentionedSet[tk.ID],
				Title:               title,
				TicketNumber:        tk.Number,
				TicketStatus:        tk.Status,
				Priority:            tk.Priority,
				UnreadCount:         uCount,
				Preview:             pv.Preview,
				PreviewActor:        pv.PreviewActor,
				PreviewAttachment:   pv.PreviewAttachment,
				PreviewItemID:       pv.PreviewItemID,
				PreviewUntranslated: pv.PreviewUntranslated,
				PreviewRecalled:     pv.PreviewRecalled,
				LastMessageAt:       tk.LastMessageAt,
				LastSeq:             tk.LastSeq,
			})
		case Chat:
			ch := chatByID[c.ID]
			title := ch.Name
			if title == "" && ch.Contact != nil {
				title = ch.Contact.Name
			}
			if title == "" && ch.Peer != nil {
				title = ch.Peer.Name
			}
			items = append(items, UnreadItemDTO{
				ID:                  ch.ID,
				Kind:                Chat,
				ChatScope:           ch.Scope,
				ChatMode:            ch.Mode,
				Mentioned:           mentionedSet[ch.ID],
				Title:               title,
				Channel:             ch.Channel,
				Contact:             ch.Contact,
				Peer:                ch.Peer,
				UnreadCount:         uCount,
				Preview:             ch.Preview,
				PreviewActor:        ch.PreviewActor,
				PreviewAttachment:   ch.PreviewAttachment,
				PreviewItemID:       ch.PreviewItemID,
				PreviewUntranslated: ch.PreviewUntranslated,
				PreviewRecalled:     ch.PreviewRecalled,
				LastMessageAt:       ch.LastMessageAt,
				LastSeq:             ch.LastSeq,
			})
		default:
			sv := serviceByID[c.ID]
			title := ""
			if sv.ExternalGroup != nil {
				title = sv.ExternalGroup.Name
			} else if sv.Contact != nil {
				title = sv.Contact.Name
			}
			ch := sv.ReplyChannel
			if ch == nil {
				ch = sv.Channel
			}
			items = append(items, UnreadItemDTO{
				ID:                  sv.ID,
				Kind:                Service,
				Mentioned:           mentionedSet[sv.ID],
				Title:               title,
				Priority:            sv.Priority,
				Audience:            sv.Audience,
				Channel:             ch,
				Contact:             sv.Contact,
				ExternalGroup:       sv.ExternalGroup,
				UnreadCount:         uCount,
				Preview:             sv.Preview,
				PreviewActor:        sv.PreviewActor,
				PreviewAttachment:   sv.PreviewAttachment,
				PreviewItemID:       sv.PreviewItemID,
				PreviewUntranslated: sv.PreviewUntranslated,
				PreviewRecalled:     sv.PreviewRecalled,
				WaitingSince:        sv.WaitingSince,
				LastMessageAt:       sv.LastMessageAt,
				LastSeq:             sv.LastSeq,
			})
		}
	}

	p := page.NewCursor(items, in.CursorParams, func(d UnreadItemDTO) any {
		return timeKey{At: d.LastMessageAt, ID: d.ID}
	})
	return &p, nil
}

// HTTP 处理 GET /t/{slug}/api/inbox/unread。
func (a *ListUnread) HTTP(ctx context.Context, in *ListUnreadInput) (*ListUnreadOutput, error) {
	sub, _ := identity.FromContext(ctx)
	p, err := a.Handle(ctx, sub, in)
	if err != nil {
		return nil, err
	}
	return &ListUnreadOutput{Body: *p}, nil
}

// unreadMentionedSet 返回会话 ids 中存在尚未被 sub 读到的 @我 提及的会话集合。
func unreadMentionedSet(ctx context.Context, db bun.IDB, sub identity.Subject, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if sub.Type != member.Type || len(ids) == 0 {
		return out, nil
	}
	var rows []string
	err := db.NewRaw(`SELECT DISTINCT m.conversation_id
		FROM conversation_mentions m
		LEFT JOIN conversation_reads r ON r.conversation_id = m.conversation_id AND r.member_id = m.member_id
		WHERE m.tenant_id = ? AND m.member_id = ? AND m.conversation_id IN (?)
			AND m.seq > coalesce(r.last_read_seq, 0)`,
		sub.Tenant, sub.ID, bun.In(ids)).Scan(ctx, &rows)
	if err != nil {
		return nil, errors.Wrap(err, "load unread mentioned conversations")
	}
	for _, id := range rows {
		out[id] = true
	}
	return out, nil
}

// MarkAllRead 将当前成员在收件箱顶层红标对应的全部未读会话一次性标为已读。
type MarkAllRead struct {
	db  *bun.DB
	hub *broadcast.Hub
}

// NewMarkAllRead 返回一键全部标为已读的业务动作。
func NewMarkAllRead(db *bun.DB, hub *broadcast.Hub) *MarkAllRead {
	return &MarkAllRead{db: db, hub: hub}
}

// Handle 将 sub 在当前工作区中所有活跃未读会话的已读序号推进至各自最新序号，并推送同步事件。
func (a *MarkAllRead) Handle(ctx context.Context, sub identity.Subject) error {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return err
	}
	if sub.Type != member.Type {
		return ErrForbidden.New()
	}
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		args := make([]any, 0, len(unreadScopeArgs(sub))+4)
		args = append(args, sub.ID, database.Now(), sub.ID, sub.ID)
		args = append(args, unreadScopeArgs(sub)...)
		_, err := tx.NewRaw(`INSERT INTO conversation_reads (member_id, conversation_id, last_read_seq, updated_at)
			SELECT ?, c.id, c.last_seq, ?
			FROM conversations c
			LEFT JOIN conversation_reads r ON r.conversation_id = c.id AND r.member_id = ?
			LEFT JOIN conversation_mutes cmute ON cmute.conversation_id = c.id AND cmute.member_id = ?
			WHERE `+unreadScopeSQL+`
			ON CONFLICT (member_id, conversation_id) DO UPDATE
			SET last_read_seq = GREATEST(conversation_reads.last_read_seq, EXCLUDED.last_read_seq),
				updated_at = EXCLUDED.updated_at`, args...).Exec(ctx)
		if err != nil {
			return errors.Wrap(err, "mark all unread conversations read")
		}
		if a.hub != nil {
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, a.hub, sub.Tenant, []string{sub.ID}, push.Event{Type: push.Read}), "push mark all read")
			})
		}
		return nil
	})
}

// HTTP 处理 POST /t/{slug}/api/inbox/unread/read-all。
func (a *MarkAllRead) HTTP(ctx context.Context, _ *struct{}) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	return nil, a.Handle(ctx, sub)
}

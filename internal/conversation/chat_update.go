package conversation

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
)

// isInternalGroup 判断聊天是否为工作区内部群聊。
func isInternalGroup(cm *ChatMeta) bool {
	return cm.Mode == ChatGroup && (cm.Scope == "" || cm.Scope == ChatInternal)
}

// isInternalGroupOwner 判断主体 sub 是否为内部群聊 cm 的群主（系统主体始终放行）。
func isInternalGroupOwner(sub identity.Subject, cm *ChatMeta) bool {
	if sub.Type == identity.System {
		return true
	}
	return sub.Type == member.Type && cm.OwnerID != nil && *cm.OwnerID == sub.ID
}

// handleInternalGroupMemberDeparture 在内部群聊成员 departedID 离群后维护群主与终态不变量：
//   - 若群内已无活跃人类成员，则清理残留的非人类参与者并自动解散群聊，返回 chat.disbanded 事件；
//   - 若离开者为当前群主，则将群主移交给 preferredOwnerID（未指定时顺延给最早加入的活跃成员），返回 chat.owner_changed 事件；
//   - 其余情况保持群主不变并返回 nil。
func handleInternalGroupMemberDeparture(
	ctx context.Context,
	tx database.Tx,
	c *Conversation,
	cm *ChatMeta,
	actor identity.Subject,
	departedID string,
	preferredOwnerID string,
	reason string,
	at time.Time,
) (*Item, error) {
	if !isInternalGroup(cm) {
		return nil, nil
	}

	var firstMember string
	err := tx.NewSelect().Table("conversation_participants").Column("participant_id").
		Where("conversation_id = ? AND participant_type = ? AND left_at IS NULL", c.ID, MemberActor).
		OrderExpr("created_at ASC, participant_id ASC").
		Limit(1).
		Scan(ctx, &firstMember)
	if errors.Is(err, sql.ErrNoRows) {
		// 已无活跃人类成员：一并清理可能残留的机器人等非人类参与者并自动解散群聊
		if _, err := tx.NewRaw(`UPDATE conversation_participants SET left_at = ?, updated_at = ?
			WHERE conversation_id = ? AND left_at IS NULL`, at, at, c.ID).Exec(ctx); err != nil {
			return nil, errors.Wrap(err, "leave remaining non-member participants on auto disband")
		}
		cm.OwnerID = nil
		cm.DisbandedAt = &at
		if _, err := tx.NewUpdate().Model(cm).Column("owner_id", "disbanded_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return nil, errors.Wrap(err, "auto disband empty internal group chat")
		}
		slog.InfoContext(ctx, "auto disbanded empty internal group chat",
			"tenant_id", c.TenantID, "conversation_id", c.ID, "last_member_id", departedID, "reason", reason)
		return event(actor, "chat.disbanded", map[string]any{"reason": "empty"}), nil
	}
	if err != nil {
		return nil, errors.Wrap(err, "find successor for internal group chat")
	}

	if cm.OwnerID == nil || *cm.OwnerID != departedID {
		return nil, nil
	}

	nextOwnerID := firstMember
	if preferredOwnerID != "" {
		active, err := tx.NewSelect().Table("conversation_participants").
			Where("conversation_id = ? AND participant_type = ? AND participant_id = ? AND left_at IS NULL",
				c.ID, MemberActor, preferredOwnerID).
			Exists(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "verify preferred next owner")
		}
		if !active {
			return nil, ErrChatNotParticipant.New(errorx.Field("next_owner_id"))
		}
		nextOwnerID = preferredOwnerID
	}

	cm.OwnerID = &nextOwnerID
	if _, err := tx.NewUpdate().Model(cm).Column("owner_id", "updated_at").WherePK().Exec(ctx); err != nil {
		return nil, errors.Wrap(err, "hand over internal group chat owner")
	}
	slog.InfoContext(ctx, "handed over internal group chat owner",
		"tenant_id", c.TenantID, "conversation_id", c.ID, "from", departedID, "to", nextOwnerID, "reason", reason)
	return event(actor, "chat.owner_changed", map[string]any{
		"from":   departedID,
		"to":     nextOwnerID,
		"reason": reason,
	}), nil
}

// UpdateChatParams 是修改群聊名称的请求体。
type UpdateChatParams struct {
	Name string `json:"name" minLength:"1" maxLength:"80" doc:"新的群聊名称"`
}

// UpdateChatInput 是修改群聊名称的 HTTP 请求。
type UpdateChatInput struct {
	ID   string `path:"id" format:"uuid"`
	Body UpdateChatParams
}

// UpdateChat 修改群聊名称（单聊拒绝）。
type UpdateChat struct {
	db   *bun.DB
	down Downstream
}

// NewUpdateChat 返回修改群聊名称的动作。
func NewUpdateChat(db *bun.DB, down Downstream) *UpdateChat {
	return &UpdateChat{db: db, down: down}
}

// Handle 将群聊 id 改名为 p.Name，并在时间线写入 chat.renamed 系统事件。
func (a *UpdateChat) Handle(ctx context.Context, sub identity.Subject, id string, p UpdateChatParams) (*ChatDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return nil, ErrChatNameRequired.New(errorx.Field("name"))
	}
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if cm.Mode != ChatGroup {
			return ErrChatGroupOnly.New()
		}
		if cm.DisbandedAt != nil {
			return ErrChatDisbanded.New()
		}
		if cm.Name == name {
			return nil
		}
		from := cm.Name
		cm.Name = name
		if _, err := tx.NewUpdate().Model(cm).Column("name", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "rename group chat")
		}
		c.LastMessageAt = database.Now()
		ev := event(sub, "chat.renamed", map[string]any{"from": from, "to": name})
		return commit(ctx, tx, a.down, c, ev)
	})
	if err != nil {
		return nil, err
	}
	return NewGetChat(a.db, a.down.Media.Files).Handle(ctx, sub, id)
}

// HTTP 处理 PATCH /t/{slug}/api/chats/{id}。
func (a *UpdateChat) HTTP(ctx context.Context, in *UpdateChatInput) (*ChatOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.Body)
	if err != nil {
		return nil, err
	}
	return &ChatOutput{Body: *dto}, nil
}

// AddChatParticipantsBody 是向群聊添加成员的请求体。
type AddChatParticipantsBody struct {
	MemberIDs []string `json:"member_ids" minItems:"1" maxItems:"100" uniqueItems:"true" doc:"要加入群聊的工作区成员 ID"`
}

// AddChatParticipantsInput 是向群聊添加成员的 HTTP 请求。
type AddChatParticipantsInput struct {
	ID   string `path:"id" format:"uuid"`
	Body AddChatParticipantsBody
}

// AddChatParticipants 向群聊中添加成员（单聊拒绝）。
type AddChatParticipants struct {
	db   *bun.DB
	down Downstream
}

// NewAddChatParticipants 返回向群聊添加成员的动作。
func NewAddChatParticipants(db *bun.DB, down Downstream) *AddChatParticipants {
	return &AddChatParticipants{db: db, down: down}
}

// Handle 将 memberIDs 中尚未在群里的工作区成员加入群聊 id，并写入 chat.member_added 系统事件。
func (a *AddChatParticipants) Handle(ctx context.Context, sub identity.Subject, id string, memberIDs []string) (*ChatDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if cm.Mode != ChatGroup && cm.Scope != ChatExternal {
			return ErrChatGroupOnly.New()
		}
		if cm.DisbandedAt != nil {
			return ErrChatDisbanded.New()
		}
		roles := a.down.rolesWithDB(tx)
		var added []string
		for i, mid := range memberIDs {
			if _, err := member.RoleOf(ctx, roles, identity.Ref{Type: member.Type, ID: mid}, sub.Tenant); err != nil {
				if errors.Is(err, member.ErrNotFound) {
					return member.ErrNotFound.New(errorx.Field(fmt.Sprintf("member_ids[%d]", i)))
				}
				return err
			}
			res, err := tx.NewRaw(`INSERT INTO conversation_participants (id, created_at, updated_at, conversation_id, participant_type, participant_id)
				VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, database.NewID(), database.Now(), database.Now(), c.ID, MemberActor, mid).Exec(ctx)
			if err != nil {
				return errors.Wrap(err, "add chat participant")
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added = append(added, mid)
			}
		}
		if len(added) == 0 {
			return nil
		}
		c.LastMessageAt = database.Now()
		ev := event(sub, "chat.member_added", map[string]any{"member_ids": added})
		return commit(ctx, tx, a.down, c, ev)
	})
	if err != nil {
		return nil, err
	}
	return NewGetChat(a.db, a.down.Media.Files).Handle(ctx, sub, id)
}

// HTTP 处理 POST /t/{slug}/api/chats/{id}/participants。
func (a *AddChatParticipants) HTTP(ctx context.Context, in *AddChatParticipantsInput) (*ChatOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.Body.MemberIDs)
	if err != nil {
		return nil, err
	}
	return &ChatOutput{Body: *dto}, nil
}

// RemoveChatParticipantInput 是从群聊移出参与者的 HTTP 请求。
type RemoveChatParticipantInput struct {
	ID              string    `path:"id" format:"uuid"`
	ParticipantType ActorType `path:"participant_type" doc:"参与者类型，例如 member 或 bot"`
	ParticipantID   string    `path:"participant_id" format:"uuid"`
}

// RemoveChatParticipant 将指定参与者移出群聊（单聊拒绝）。内部群聊中仅群主可移出他人。
type RemoveChatParticipant struct {
	db   *bun.DB
	down Downstream
}

// NewRemoveChatParticipant 返回移出群聊成员的动作。
func NewRemoveChatParticipant(db *bun.DB, down Downstream) *RemoveChatParticipant {
	return &RemoveChatParticipant{db: db, down: down}
}

// Handle 将 (participantType, participantID) 从群聊 id 移出，记入系统事件并同时通知被移出的成员刷新列表。
func (a *RemoveChatParticipant) Handle(ctx context.Context, sub identity.Subject, id string, participantType ActorType, participantID string) (*ChatDTO, error) {
	return a.remove(ctx, sub, id, participantType, participantID, "")
}

// remove 执行移出或主动退群的共享事务逻辑，并在内部群聊中维护群主顺延与空群自动解散。
func (a *RemoveChatParticipant) remove(ctx context.Context, sub identity.Subject, id string, participantType ActorType, participantID, nextOwnerID string) (*ChatDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	removedSelf := sub.Type == member.Type && participantType == MemberActor && participantID == sub.ID
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if cm.Mode != ChatGroup && cm.Scope != ChatExternal {
			return ErrChatGroupOnly.New()
		}
		if cm.DisbandedAt != nil {
			return ErrChatDisbanded.New()
		}
		if participantType == ContactActor {
			return ErrChatContactProtected.New()
		}
		if !removedSelf && isInternalGroup(cm) && !isInternalGroupOwner(sub, cm) {
			return ErrChatOwnerRequired.New()
		}
		if cm.Scope == ChatExternal && cm.ChannelID != nil && participantType == MemberActor {
			ch, err := channel.Find(ctx, tx, c.TenantID, *cm.ChannelID)
			if err != nil && !errors.Is(err, channel.ErrNotFound) {
				return err
			}
			if ch != nil && ch.OwnerMemberID != nil && *ch.OwnerMemberID == participantID {
				return ErrChatOwnerProtected.New()
			}
		}

		at := database.Now()
		res, err := tx.NewRaw(`UPDATE conversation_participants SET left_at = ?, updated_at = ?
			WHERE conversation_id = ? AND participant_type = ? AND participant_id = ? AND left_at IS NULL`,
			at, at, c.ID, participantType, participantID).Exec(ctx)
		if err != nil {
			return errors.Wrap(err, "remove chat participant")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return errors.Wrap(err, "remove chat participant rows affected")
		}
		if n == 0 {
			return ErrChatNotParticipant.New()
		}

		evName := "chat.member_removed"
		handoverReason := "owner_removed"
		if removedSelf {
			evName = "chat.member_left"
			handoverReason = "owner_left"
		}
		items := []*Item{
			event(sub, evName, map[string]any{"participant_type": string(participantType), "participant_id": participantID}),
		}
		if isInternalGroup(cm) && participantType == MemberActor {
			extraEv, err := handleInternalGroupMemberDeparture(ctx, tx, c, cm, sub, participantID, nextOwnerID, handoverReason, at)
			if err != nil {
				return err
			}
			if extraEv != nil {
				items = append(items, extraEv)
			}
		}

		c.LastMessageAt = at
		if err := commit(ctx, tx, a.down, c, items...); err != nil {
			return err
		}
		// 也向已被移出/退出的成员推送一次事件，让其侧栏实时移除该群聊
		if a.down.Hub != nil && participantType == MemberActor {
			hub, tenant, targetID, chatEv := a.down.Hub, c.TenantID, participantID, push.Event{Type: push.Chat, ID: c.ID, Seq: c.LastSeq}
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, hub, tenant, []string{targetID}, chatEv), "push chat participant removed")
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if removedSelf {
		return nil, nil
	}
	return NewGetChat(a.db, a.down.Media.Files).Handle(ctx, sub, id)
}

// HTTP 处理 DELETE /t/{slug}/api/chats/{id}/participants/{participant_type}/{participant_id}。
func (a *RemoveChatParticipant) HTTP(ctx context.Context, in *RemoveChatParticipantInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	_, err := a.Handle(ctx, sub, in.ID, in.ParticipantType, in.ParticipantID)
	return nil, err
}

// LeaveChatBody 是退出群聊的可选请求体；内部群聊群主退群时可指定接任群主。
type LeaveChatBody struct {
	NextOwnerID string `json:"next_owner_id,omitempty" format:"uuid" doc:"可选：内部群聊群主退群时指定接任群主的活跃成员 ID；省略时自动顺延给最早加入的成员"`
}

// LeaveChatInput 是退出群聊的 HTTP 请求。
type LeaveChatInput struct {
	ID   string `path:"id" format:"uuid"`
	Body *LeaveChatBody
}

// LeaveChat 让当前登录成员退出群聊（单聊拒绝）。内部群聊群主退出时自动移交群主或在无人时自动解散群聊。
type LeaveChat struct {
	remove *RemoveChatParticipant
}

// NewLeaveChat 返回退出群聊的动作。
func NewLeaveChat(db *bun.DB, down Downstream) *LeaveChat {
	return &LeaveChat{remove: NewRemoveChatParticipant(db, down)}
}

// Handle 让成员 sub 退出群聊 id；opts[0].NextOwnerID 可在内部群聊群主退群时指定接任人。
func (a *LeaveChat) Handle(ctx context.Context, sub identity.Subject, id string, opts ...LeaveChatBody) error {
	if sub.Type != member.Type {
		return ErrForbidden.New()
	}
	var nextOwnerID string
	if len(opts) > 0 {
		nextOwnerID = strings.TrimSpace(opts[0].NextOwnerID)
	}
	_, err := a.remove.remove(ctx, sub, id, MemberActor, sub.ID, nextOwnerID)
	return err
}

// HTTP 处理 POST /t/{slug}/api/chats/{id}/leave。
func (a *LeaveChat) HTTP(ctx context.Context, in *LeaveChatInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	if in.Body != nil {
		return nil, a.Handle(ctx, sub, in.ID, *in.Body)
	}
	return nil, a.Handle(ctx, sub, in.ID)
}

// TransferChatOwnerBody 是转让内部群聊群主的请求体。
type TransferChatOwnerBody struct {
	OwnerID string `json:"owner_id" format:"uuid" doc:"新的群主成员 ID（必须是群内当前活跃成员）"`
}

// TransferChatOwnerInput 是转让内部群聊群主的 HTTP 请求。
type TransferChatOwnerInput struct {
	ID   string `path:"id" format:"uuid"`
	Body TransferChatOwnerBody
}

// TransferChatOwner 将内部群聊的群主转让给群内另一位活跃成员。
type TransferChatOwner struct {
	db   *bun.DB
	down Downstream
}

// NewTransferChatOwner 返回转让内部群聊群主的动作。
func NewTransferChatOwner(db *bun.DB, down Downstream) *TransferChatOwner {
	return &TransferChatOwner{db: db, down: down}
}

// Handle 将内部群聊 id 的群主转让给群内活跃成员 ownerID，并写入 chat.owner_changed 系统事件。
func (a *TransferChatOwner) Handle(ctx context.Context, sub identity.Subject, id, ownerID string) (*ChatDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if !isInternalGroup(cm) {
			return ErrChatInternalGroupOnly.New()
		}
		if cm.DisbandedAt != nil {
			return ErrChatDisbanded.New()
		}
		if !isInternalGroupOwner(sub, cm) {
			return ErrChatOwnerRequired.New()
		}
		active, err := tx.NewSelect().Table("conversation_participants").
			Where("conversation_id = ? AND participant_type = ? AND participant_id = ? AND left_at IS NULL",
				c.ID, MemberActor, ownerID).
			Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "verify transfer owner target")
		}
		if !active {
			return ErrChatNotParticipant.New(errorx.Field("owner_id"))
		}
		if cm.OwnerID != nil && *cm.OwnerID == ownerID {
			return nil
		}
		var prevOwnerID string
		if cm.OwnerID != nil {
			prevOwnerID = *cm.OwnerID
		}
		newOwner := ownerID
		cm.OwnerID = &newOwner
		if _, err := tx.NewUpdate().Model(cm).Column("owner_id", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "transfer internal group chat owner")
		}
		c.LastMessageAt = database.Now()
		ev := event(sub, "chat.owner_changed", map[string]any{
			"from":   prevOwnerID,
			"to":     ownerID,
			"reason": "transfer",
		})
		slog.InfoContext(ctx, "transferred internal group chat owner",
			"tenant_id", c.TenantID, "conversation_id", c.ID, "from", prevOwnerID, "to", ownerID)
		return commit(ctx, tx, a.down, c, ev)
	})
	if err != nil {
		return nil, err
	}
	return NewGetChat(a.db, a.down.Media.Files).Handle(ctx, sub, id)
}

// HTTP 处理 POST /t/{slug}/api/chats/{id}/transfer-owner。
func (a *TransferChatOwner) HTTP(ctx context.Context, in *TransferChatOwnerInput) (*ChatOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.Body.OwnerID)
	if err != nil {
		return nil, err
	}
	return &ChatOutput{Body: *dto}, nil
}

// DisbandChat 由群主解散内部群聊，并将群内全部成员移出、通知各方从侧栏移除。
type DisbandChat struct {
	db   *bun.DB
	down Downstream
}

// NewDisbandChat 返回解散内部群聊的动作。
func NewDisbandChat(db *bun.DB, down Downstream) *DisbandChat {
	return &DisbandChat{db: db, down: down}
}

// Handle 由群主 sub 解散内部群聊 id：将所有活跃参与者标记离开、清空群主并写入 disbanded_at。
func (a *DisbandChat) Handle(ctx context.Context, sub identity.Subject, id string) error {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return err
	}
	return database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, cm, err := findVisibleChat(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		if !isInternalGroup(cm) {
			return ErrChatInternalGroupOnly.New()
		}
		if cm.DisbandedAt != nil {
			return ErrChatDisbanded.New()
		}
		if !isInternalGroupOwner(sub, cm) {
			return ErrChatOwnerRequired.New()
		}

		// 先收集所有当前活跃成员，提交后实时通知其刷新并从侧栏移除该群聊
		var activeMembers []string
		if err := tx.NewSelect().Table("conversation_participants").Column("participant_id").
			Where("conversation_id = ? AND participant_type = ? AND left_at IS NULL", c.ID, MemberActor).
			Scan(ctx, &activeMembers); err != nil {
			return errors.Wrap(err, "list active members before disband")
		}

		at := database.Now()
		if _, err := tx.NewRaw(`UPDATE conversation_participants SET left_at = ?, updated_at = ?
			WHERE conversation_id = ? AND left_at IS NULL`, at, at, c.ID).Exec(ctx); err != nil {
			return errors.Wrap(err, "mark all participants left on disband")
		}
		cm.OwnerID = nil
		cm.DisbandedAt = &at
		if _, err := tx.NewUpdate().Model(cm).Column("owner_id", "disbanded_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "disband internal group chat")
		}
		c.LastMessageAt = at
		ev := event(sub, "chat.disbanded", map[string]any{"reason": "manual"})
		if err := commit(ctx, tx, a.down, c, ev); err != nil {
			return err
		}
		slog.InfoContext(ctx, "disbanded internal group chat",
			"tenant_id", c.TenantID, "conversation_id", c.ID, "actor_id", sub.ID, "member_count", len(activeMembers))
		if a.down.Hub != nil && len(activeMembers) > 0 {
			hub, tenant, targets, chatEv := a.down.Hub, c.TenantID, activeMembers, push.Event{Type: push.Chat, ID: c.ID, Seq: c.LastSeq}
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(push.Send(ctx, hub, tenant, targets, chatEv), "push chat disbanded")
			})
		}
		return nil
	})
}

// HTTP 处理 POST /t/{slug}/api/chats/{id}/disband。
func (a *DisbandChat) HTTP(ctx context.Context, in *IDInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	return nil, a.Handle(ctx, sub, in.ID)
}

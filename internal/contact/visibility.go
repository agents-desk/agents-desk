package contact

import (
	"context"
	"database/sql"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
)

// memberActor 与 conversation.MemberActor 保持一致：避免 contact 反向依赖 conversation 形成循环导入。
const memberActor = "member"

// visible 给联系人的查询 q 加上 sub 能看到哪些联系人的条件，q 中联系人表的别名是 contact。规则只有这一处，
// 列表、概览计数、读取和修改都经过它，并与 conversation.visible 对私域商务聊天的隔离边界保持一致：
//   - 系统主体能看到工作区中的全部联系人；
//   - 可见范围是全部（auth.ScopeAll）的成员能看到：全部公域联系人（含 customer / internal 关系域、在公共渠道上有身份、
//     拥有服务型会话或未分配归属且未匿名化的联系人），以及显式归属于自己或正在参与其外部商务聊天的联系人；
//     其他成员独享的私域商务联系人不对 ScopeAll 暴露；
//   - 可见范围是所在团队收件箱（auth.ScopeTeam）的成员能看到：显式归属于自己的联系人、
//     在自己所在团队绑定的公共渠道上有身份的联系人，
//     或者拥有自己可见会话（所在团队收件箱、指派给自己、在内部备注中被 @ 过、或参与中的外部商务聊天）的联系人；
//   - 可见范围是仅指派给自己（auth.ScopeAssigned）的成员能看到：显式归属于自己的联系人，
//     或者拥有指派给自己、在内部备注中被 @ 过、或参与中的外部商务聊天的联系人。
func visible(q *bun.SelectQuery, sub identity.Subject) *bun.SelectQuery {
	if sub.Type == identity.System {
		return q
	}
	scope := auth.ScopeOf(sub)
	if scope == auth.ScopeAll {
		return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("contact.audiences && ARRAY['customer', 'internal']::text[]").
				WhereOr(
					`EXISTS (
						SELECT 1 FROM contact_owners co
						WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?
					)`,
					sub.ID,
				).WhereOr(
				`contact.blocked_reason <> 'anonymized' AND NOT EXISTS (
					SELECT 1 FROM contact_owners co
					WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id
				)`,
			).WhereOr(
				`EXISTS (
					SELECT 1 FROM contact_identities ci
					JOIN channels ch ON ch.id = ci.channel_id AND ch.tenant_id = ci.tenant_id
					WHERE ci.tenant_id = contact.tenant_id AND ci.contact_id = contact.id AND ch.owner_member_id IS NULL
				)`,
			).WhereOr(
				`EXISTS (
					SELECT 1 FROM conversations conv
					WHERE conv.tenant_id = contact.tenant_id AND conv.contact_id = contact.id
						AND (
							conv.kind = 'service'
							OR (conv.kind = 'chat' AND EXISTS (
								SELECT 1 FROM conversation_participants cp
								WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
							))
						)
				)`,
				memberActor, sub.ID,
			)
		})
	}
	return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
		if scope == auth.ScopeTeam {
			return q.Where(
				`EXISTS (
					SELECT 1 FROM contact_owners co
					WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?
				)`,
				sub.ID,
			).WhereOr(
				`EXISTS (
					SELECT 1 FROM contact_identities ci
					JOIN channels ch ON ch.id = ci.channel_id AND ch.tenant_id = ci.tenant_id
					WHERE ci.tenant_id = contact.tenant_id AND ci.contact_id = contact.id
						AND ch.team_id IN (SELECT team_id FROM team_members WHERE member_id = ?)
				)`,
				sub.ID,
			).WhereOr(
				`EXISTS (
					SELECT 1 FROM conversations conv
					WHERE conv.tenant_id = contact.tenant_id AND conv.contact_id = contact.id
						AND (
							(conv.kind = 'service' AND (
								(conv.assignee_type = ? AND conv.assignee_id = ?)
								OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
								OR conv.team_id IN (SELECT team_id FROM team_members WHERE member_id = ?)
							))
							OR (conv.kind = 'chat' AND EXISTS (
								SELECT 1 FROM conversation_participants cp
								WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
							))
						)
				)`,
				memberActor, sub.ID, sub.Tenant, sub.ID, sub.ID, memberActor, sub.ID,
			)
		}
		return q.Where(
			`EXISTS (
				SELECT 1 FROM contact_owners co
				WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?
			)`,
			sub.ID,
		).WhereOr(
			`EXISTS (
				SELECT 1 FROM conversations conv
				WHERE conv.tenant_id = contact.tenant_id AND conv.contact_id = contact.id
					AND (
						(conv.kind = 'service' AND (
							(conv.assignee_type = ? AND conv.assignee_id = ?)
							OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
						))
						OR (conv.kind = 'chat' AND EXISTS (
							SELECT 1 FROM conversation_participants cp
							WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
						))
					)
			)`,
			memberActor, sub.ID, sub.Tenant, sub.ID, memberActor, sub.ID,
		)
	})
}

// findVisible 读取 sub 所在工作区中 sub 能看到的联系人 id；不存在、属于别的工作区或者看不到时都返回 ErrNotFound，
// 不暴露联系人是否存在。lock 为 true 时锁住这一行。
func findVisible(ctx context.Context, db bun.IDB, sub identity.Subject, id string, lock bool) (*Contact, error) {
	c := new(Contact)
	q := visible(db.NewSelect().Model(c).Where("contact.id = ? AND contact.tenant_id = ?", id, sub.Tenant), sub)
	if lock {
		q = q.For("UPDATE OF contact")
	}
	err := q.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound.New()
	}
	return c, errors.Wrap(err, "load contact")
}

// visibleConversations 给会话查询 q 加上与 conversation.visible 一致的可见范围条件，q 中会话表的别名是 conv。
// 同时覆盖服务型会话（service）与成员参与中的外部商务聊天（chat），用于统计联系人的可见会话数（ConversationCount）。
func visibleConversations(q *bun.SelectQuery, sub identity.Subject) *bun.SelectQuery {
	if sub.Type == identity.System {
		return q
	}
	scope := auth.ScopeOf(sub)
	if scope == auth.ScopeAll {
		return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("conv.kind <> ?", "chat").
				WhereOr(
					`(conv.kind = 'chat' AND EXISTS (
						SELECT 1 FROM conversation_participants cp
						WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
					))`,
					memberActor, sub.ID,
				)
		})
	}
	return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
		if scope == auth.ScopeTeam {
			return q.Where(
				`(conv.kind = 'service' AND (
					(conv.assignee_type = ? AND conv.assignee_id = ?)
					OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
					OR conv.team_id IN (SELECT team_id FROM team_members WHERE member_id = ?)
				))`,
				memberActor, sub.ID, sub.Tenant, sub.ID, sub.ID,
			).WhereOr(
				`(conv.kind = 'chat' AND EXISTS (
					SELECT 1 FROM conversation_participants cp
					WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
				))`,
				memberActor, sub.ID,
			)
		}
		return q.Where(
			`(conv.kind = 'service' AND (
				(conv.assignee_type = ? AND conv.assignee_id = ?)
				OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
			))`,
			memberActor, sub.ID, sub.Tenant, sub.ID,
		).WhereOr(
			`(conv.kind = 'chat' AND EXISTS (
				SELECT 1 FROM conversation_participants cp
				WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
			))`,
			memberActor, sub.ID,
		)
	})
}

// visibleChannels 给渠道查询 q 加上 sub 在联系人筛选与渠道身份中能看到的渠道条件，q 中渠道表的别名是 channel：
//   - 系统主体返回工作区中的全部渠道；
//   - auth.ScopeAll 返回工作区全部公共渠道、本人拥有的个人商务渠道，以及存在自己参与中外部商务聊天的渠道；
//   - auth.ScopeTeam 返回绑定到自己所在团队收件箱的渠道、本人拥有的个人商务渠道，以及存在自己可见会话或参与中商务聊天的渠道；
//   - auth.ScopeAssigned 返回本人拥有的个人商务渠道，以及存在自己可见会话或参与中商务聊天的渠道。
func visibleChannels(q *bun.SelectQuery, sub identity.Subject) *bun.SelectQuery {
	if sub.Type == identity.System {
		return q
	}
	scope := auth.ScopeOf(sub)
	if scope == auth.ScopeAll {
		return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("channel.owner_member_id IS NULL OR channel.owner_member_id = ?", sub.ID).
				WhereOr(
					`EXISTS (
						SELECT 1 FROM conversations conv
						WHERE conv.tenant_id = channel.tenant_id AND conv.channel_id = channel.id
							AND conv.kind = 'chat'
							AND EXISTS (
								SELECT 1 FROM conversation_participants cp
								WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
							)
					)`,
					memberActor, sub.ID,
				)
		})
	}
	return q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
		if scope == auth.ScopeTeam {
			return q.Where("channel.team_id IN (SELECT team_id FROM team_members WHERE member_id = ?) OR channel.owner_member_id = ?", sub.ID, sub.ID).
				WhereOr(
					`EXISTS (
						SELECT 1 FROM conversations conv
						WHERE conv.tenant_id = channel.tenant_id AND conv.channel_id = channel.id
							AND (
								(conv.kind = 'service' AND (
									(conv.assignee_type = ? AND conv.assignee_id = ?)
									OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
									OR conv.team_id IN (SELECT team_id FROM team_members WHERE member_id = ?)
								))
								OR (conv.kind = 'chat' AND EXISTS (
									SELECT 1 FROM conversation_participants cp
									WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
								))
							)
					)`,
					memberActor, sub.ID, sub.Tenant, sub.ID, sub.ID, memberActor, sub.ID,
				)
		}
		return q.Where("channel.owner_member_id = ?", sub.ID).WhereOr(
			`EXISTS (
				SELECT 1 FROM conversations conv
				WHERE conv.tenant_id = channel.tenant_id AND conv.channel_id = channel.id
					AND (
						(conv.kind = 'service' AND (
							(conv.assignee_type = ? AND conv.assignee_id = ?)
							OR conv.id IN (SELECT conversation_id FROM conversation_mentions WHERE tenant_id = ? AND member_id = ?)
						))
						OR (conv.kind = 'chat' AND EXISTS (
							SELECT 1 FROM conversation_participants cp
							WHERE cp.conversation_id = conv.id AND cp.participant_type = ? AND cp.participant_id = ? AND cp.left_at IS NULL
						))
					)
			)`,
			memberActor, sub.ID, sub.Tenant, sub.ID, memberActor, sub.ID,
		)
	})
}

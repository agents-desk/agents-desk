package conversation

import (
	"context"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/member"
)

// TicketGroupCount 是工单侧栏中按团队或工单类型分组的未解决工单计数。
type TicketGroupCount struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Count int    `json:"count" doc:"未解决工单数"`
}

// TicketSummaryDTO 是工单模块二级导航的分组计数与未读汇总，只统计当前成员可见的工单。
type TicketSummaryDTO struct {
	Mine       int                `json:"mine" doc:"指派给我的未解决工单数"`
	Unassigned int                `json:"unassigned" doc:"未指派团队且未指派负责人的未解决工单数"`
	All        int                `json:"all" doc:"我能看到的全部未解决工单数"`
	MineUnread int                `json:"mine_unread" doc:"指派给我的未解决工单中有未读的数量（排除已静音且无未读 @我）"`
	Unread     int                `json:"unread" doc:"工单模块总未读数（含指派给我的未解决工单与工单中未读 @我，排除已静音且无未读 @我）"`
	Teams      []TicketGroupCount `json:"teams" nullable:"false" doc:"团队收件箱的未解决工单数：我所在的；可见范围是全部会话时是全部未停用团队，按名称排列"`
	Types      []TicketGroupCount `json:"types" nullable:"false" doc:"工单类型的未解决工单数：工作区启用的工单类型与仍有未解决工单的已停用类型，按排序位置与名称排列"`
}

// TicketSummaryOutput 是工单侧栏汇总的响应。
type TicketSummaryOutput struct {
	Body TicketSummaryDTO
}

// GetTicketSummary 读取工单模块二级导航的分组计数与未读汇总。
type GetTicketSummary struct {
	db *bun.DB
}

// NewGetTicketSummary 返回读取工单侧栏汇总的动作。
func NewGetTicketSummary(db *bun.DB) *GetTicketSummary { return &GetTicketSummary{db: db} }

// Handle 返回 sub 在当前工作区中可见工单的各分组未解决数、团队计数、工单类型计数与未读数。
func (a *GetTicketSummary) Handle(ctx context.Context, sub identity.Subject) (*TicketSummaryDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}

	out := TicketSummaryDTO{
		Teams: []TicketGroupCount{},
		Types: []TicketGroupCount{},
	}

	// 1. 聚合我的、未指派、全部未解决工单数
	agg := a.db.NewSelect().TableExpr("conversations AS conversation").
		ColumnExpr("count(*) FILTER (WHERE conversation.assignee_type = ? AND conversation.assignee_id = ?)", MemberActor, sub.ID).
		ColumnExpr("count(*) FILTER (WHERE conversation.team_id IS NULL AND conversation.assignee_type = '')").
		ColumnExpr("count(*)").
		Where("conversation.tenant_id = ? AND conversation.kind = ? AND conversation.status <> ?", sub.Tenant, Ticket, TicketResolved)
	agg = visible(agg, sub)
	if err := agg.Scan(ctx, &out.Mine, &out.Unassigned, &out.All); err != nil {
		return nil, errors.Wrap(err, "count ticket summary")
	}

	// 2. 团队收件箱列表与各团队未解决工单数
	teamRows := []struct {
		ID   string `bun:"id"`
		Name string `bun:"name"`
	}{}
	teamsQ := a.db.NewSelect().Table("teams").Column("id", "name").
		Where("tenant_id = ? AND disabled_at IS NULL", sub.Tenant).
		OrderExpr("name, id")
	if auth.ScopeOf(sub) != auth.ScopeAll {
		teamsQ = teamsQ.Where("id IN (SELECT team_id FROM team_members WHERE member_id = ?)", sub.ID)
	}
	if err := teamsQ.Scan(ctx, &teamRows); err != nil {
		return nil, errors.Wrap(err, "list ticket summary teams")
	}
	var byTeam []struct {
		TeamID string `bun:"team_id"`
		Count  int    `bun:"count"`
	}
	teamCountsQ := a.db.NewSelect().TableExpr("conversations AS conversation").
		ColumnExpr("conversation.team_id").
		ColumnExpr("count(*) AS count").
		Where("conversation.tenant_id = ? AND conversation.kind = ? AND conversation.status <> ? AND conversation.team_id IS NOT NULL", sub.Tenant, Ticket, TicketResolved).
		GroupExpr("conversation.team_id")
	teamCountsQ = visible(teamCountsQ, sub)
	if err := teamCountsQ.Scan(ctx, &byTeam); err != nil {
		return nil, errors.Wrap(err, "count tickets by team")
	}
	teamCountMap := make(map[string]int, len(byTeam))
	for _, r := range byTeam {
		teamCountMap[r.TeamID] = r.Count
	}
	for _, tm := range teamRows {
		out.Teams = append(out.Teams, TicketGroupCount{
			ID:    tm.ID,
			Name:  tm.Name,
			Count: teamCountMap[tm.ID],
		})
	}

	// 3. 工单类型列表与各类型未解决工单数（已停用类型仅在仍有未解决工单时保留入口）
	var typeRows []struct {
		ID         string     `bun:"id"`
		Name       string     `bun:"name"`
		DisabledAt *time.Time `bun:"disabled_at"`
	}
	if err := a.db.NewSelect().Table("ticket_types").
		Column("id", "name", "disabled_at").
		Where("tenant_id = ?", sub.Tenant).
		OrderExpr("position ASC, name ASC, id ASC").
		Scan(ctx, &typeRows); err != nil {
		return nil, errors.Wrap(err, "list ticket summary types")
	}
	var byType []struct {
		TypeID string `bun:"type_id"`
		Count  int    `bun:"count"`
	}
	typeCountsQ := a.db.NewSelect().TableExpr("conversations AS conversation").
		Join("JOIN tickets tk ON tk.conversation_id = conversation.id").
		ColumnExpr("tk.type_id").
		ColumnExpr("count(*) AS count").
		Where("conversation.tenant_id = ? AND conversation.kind = ? AND conversation.status <> ? AND tk.type_id IS NOT NULL", sub.Tenant, Ticket, TicketResolved).
		GroupExpr("tk.type_id")
	typeCountsQ = visible(typeCountsQ, sub)
	if err := typeCountsQ.Scan(ctx, &byType); err != nil {
		return nil, errors.Wrap(err, "count tickets by type")
	}
	typeCountMap := make(map[string]int, len(byType))
	for _, r := range byType {
		typeCountMap[r.TypeID] = r.Count
	}
	for _, tp := range typeRows {
		cnt := typeCountMap[tp.ID]
		if tp.DisabledAt != nil && cnt == 0 {
			continue
		}
		out.Types = append(out.Types, TicketGroupCount{
			ID:    tp.ID,
			Name:  tp.Name,
			Count: cnt,
		})
	}

	// 4. 工单未读统计：复用 unreadScopeSQL 保证与一级图标角标完全一致
	if sub.Type == member.Type {
		args := make([]any, 0, len(unreadScopeArgs(sub))+7)
		args = append(args,
			Ticket, TicketResolved, MemberActor, sub.ID,
			Ticket,
			sub.ID, sub.ID,
		)
		args = append(args, unreadScopeArgs(sub)...)
		err := a.db.NewRaw(`SELECT
				count(*) FILTER (WHERE c.kind = ? AND c.status <> ? AND c.assignee_type = ? AND c.assignee_id = ?),
				count(*) FILTER (WHERE c.kind = ?)
			FROM conversations c
			LEFT JOIN conversation_reads r ON r.conversation_id = c.id AND r.member_id = ?
			LEFT JOIN conversation_mutes cmute ON cmute.conversation_id = c.id AND cmute.member_id = ?
			WHERE `+unreadScopeSQL, args...).Scan(ctx, &out.MineUnread, &out.Unread)
		if err != nil {
			return nil, errors.Wrap(err, "count ticket unread")
		}
	}

	return &out, nil
}

// HTTP 处理 GET /t/{slug}/api/tickets/summary。
func (a *GetTicketSummary) HTTP(ctx context.Context, _ *struct{}) (*TicketSummaryOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub)
	if err != nil {
		return nil, err
	}
	return &TicketSummaryOutput{Body: *dto}, nil
}

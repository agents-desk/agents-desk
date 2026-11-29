package conversation_test

import (
	"context"
	"testing"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/team"
	"agents-desk/internal/tenant"
	"agents-desk/internal/tickettype"
)

// TestGetTicketSummary 验证工单侧栏汇总接口：
//   - 正确统计我的、未指派、全部、各团队收件箱与各工单类型的未解决工单数；
//   - 已停用工单类型在仍有未解决工单时保留显示，解决后自动隐藏；
//   - 按成员会话可见范围过滤团队与工单，并保证跨工作区完全隔离；
//   - 未读数与 Inbox.TicketUnread 守恒。
func TestGetTicketSummary(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "alpha", Slug: "alpha", OwnerEmail: "owner@alpha.com", OwnerName: "主管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "beta", Slug: "beta", OwnerEmail: "owner@beta.com", OwnerName: "B主管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sysA := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.ID}
	subOwner := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subBeta := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	// 使用仅看所在团队与指派给自己的内置坐席角色创建成员 Alice
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", alpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files).Handle(ctx, sysA, member.AddParams{
		Email: "alice@alpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: alpha.ID, Permissions: auth.WithBase(agentRole.Permissions)}

	// 两个团队：Alice 只在一线，不在研发
	teamFront, err := team.NewCreate(env.DB).Handle(ctx, subOwner, team.Changes{Name: "一线团队", Assignment: team.Manual})
	if err != nil {
		t.Fatal(err)
	}
	teamDev, err := team.NewCreate(env.DB).Handle(ctx, subOwner, team.Changes{Name: "研发团队", Assignment: team.Manual})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.NewPutMember(env.DB, env.Roles, env.MemberLogins, env.Files).Handle(ctx, subOwner, teamFront.ID, alice.ID); err != nil {
		t.Fatal(err)
	}

	// 两个工单类型：退款（保持启用）、旧分类（随后停用）
	typeRefund, err := tickettype.NewCreate(env.DB).Handle(ctx, subOwner, tickettype.CreateParams{
		Name: "退款核对", DefaultVisibility: tickettype.VisibilityAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	typeLegacy, err := tickettype.NewCreate(env.DB).Handle(ctx, subOwner, tickettype.CreateParams{
		Name: "旧分类", DefaultVisibility: tickettype.VisibilityMembers,
	})
	if err != nil {
		t.Fatal(err)
	}

	down := conversation.Downstream{}
	createTicket := conversation.NewCreateTicket(env.DB, down)
	// 工单 1：在一线团队且指派给 Alice，退款类型
	tk1, err := createTicket.Handle(ctx, subOwner, conversation.CreateTicketParams{
		Title: "退款 1", Description: "d1", TypeID: &typeRefund.ID, TeamID: &teamFront.ID, AssigneeID: &alice.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 写一条他人备注，让 Alice 产生 1 条工单未读
	if _, err := conversation.NewAddTicketNote(env.DB, down).Handle(ctx, subOwner, tk1.ID, "请处理", nil); err != nil {
		t.Fatal(err)
	}
	// 工单 2：在研发团队，旧分类
	tk2, err := createTicket.Handle(ctx, subOwner, conversation.CreateTicketParams{
		Title: "历史故障", Description: "d2", TypeID: &typeLegacy.ID, TeamID: &teamDev.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 工单 3：未指派团队与负责人，无类型
	if _, err := createTicket.Handle(ctx, subOwner, conversation.CreateTicketParams{
		Title: "待认领工单", Description: "d3",
	}); err != nil {
		t.Fatal(err)
	}
	// 停用旧分类：由于 tk2 仍未解决，Owner 侧栏应继续保留旧分类
	if _, err := tickettype.NewDisable(env.DB).Handle(ctx, subOwner, typeLegacy.ID); err != nil {
		t.Fatal(err)
	}

	getSummary := conversation.NewGetTicketSummary(env.DB)
	getInbox := conversation.NewGetInbox(env.DB)

	// 1. Owner（ScopeAll）应看到全部 3 条未解决工单、2 个团队、2 个类型（含仍有未解决工单的旧分类）
	ownerSum, err := getSummary.Handle(ctx, subOwner)
	if err != nil {
		t.Fatal(err)
	}
	if ownerSum.All != 3 || ownerSum.Unassigned != 1 || ownerSum.Mine != 0 {
		t.Fatalf("Owner 汇总计数不符：%+v", ownerSum)
	}
	if len(ownerSum.Teams) != 2 {
		t.Fatalf("Owner 应看到 2 个团队，实际：%+v", ownerSum.Teams)
	}
	teamCounts := map[string]int{}
	for _, tm := range ownerSum.Teams {
		teamCounts[tm.ID] = tm.Count
	}
	if teamCounts[teamFront.ID] != 1 || teamCounts[teamDev.ID] != 1 {
		t.Fatalf("Owner 团队工单计数不符：%+v", ownerSum.Teams)
	}
	if len(ownerSum.Types) != 2 {
		t.Fatalf("Owner 应看到 2 个工单类型（含仍有未解决工单的停用类型），实际：%+v", ownerSum.Types)
	}
	typeCounts := map[string]int{}
	for _, tp := range ownerSum.Types {
		typeCounts[tp.ID] = tp.Count
	}
	if typeCounts[typeRefund.ID] != 1 || typeCounts[typeLegacy.ID] != 1 {
		t.Fatalf("Owner 类型工单计数不符：%+v", ownerSum.Types)
	}

	// 2. Alice（ScopeTeam）只能看到一线团队与指派给自己的 1 条工单，团队列表只有一线，旧分类对她计数为 0 且已停用因此不显示
	aliceSum, err := getSummary.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	aliceInbox, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if aliceSum.Mine != 1 || aliceSum.All != 1 || aliceSum.Unassigned != 0 || aliceSum.MineUnread != 1 || aliceSum.Unread != 1 || aliceSum.Unread != aliceInbox.TicketUnread {
		t.Fatalf("Alice 汇总与未读守恒不符：sum=%+v inbox=%+v", aliceSum, aliceInbox)
	}
	if len(aliceSum.Teams) != 1 || aliceSum.Teams[0].ID != teamFront.ID || aliceSum.Teams[0].Count != 1 {
		t.Fatalf("Alice 团队列表应仅含一线团队：%+v", aliceSum.Teams)
	}
	if len(aliceSum.Types) != 1 || aliceSum.Types[0].ID != typeRefund.ID || aliceSum.Types[0].Count != 1 {
		t.Fatalf("Alice 仅应看到启用的退款类型：%+v", aliceSum.Types)
	}

	// 3. 解决 tk2 后，已停用的旧分类未解决工单归零，Owner 侧栏不再展示旧分类
	if _, err := conversation.NewSetTicketStatus(env.DB, down).Handle(ctx, subOwner, tk2.ID, conversation.TicketResolved); err != nil {
		t.Fatal(err)
	}
	ownerAfterResolve, err := getSummary.Handle(ctx, subOwner)
	if err != nil {
		t.Fatal(err)
	}
	if ownerAfterResolve.All != 2 || len(ownerAfterResolve.Types) != 1 || ownerAfterResolve.Types[0].ID != typeRefund.ID {
		t.Fatalf("解决旧分类工单后应隐藏已停用类型：%+v", ownerAfterResolve)
	}

	// 4. 跨工作区隔离：Beta 工作区看不到 Alpha 的任何工单、团队或类型
	betaSum, err := getSummary.Handle(ctx, subBeta)
	if err != nil {
		t.Fatal(err)
	}
	if betaSum.All != 0 || len(betaSum.Teams) != 0 || len(betaSum.Types) != 0 || betaSum.Unread != 0 {
		t.Fatalf("Beta 工作区应完全隔离：%+v", betaSum)
	}
}

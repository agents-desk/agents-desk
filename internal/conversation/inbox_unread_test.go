package conversation_test

import (
	"context"
	"testing"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestGetInboxUnread 验证收件箱统一未读角标计数：
//   - 指派给我的打开客服会话收到客户消息计 1，标记已读后即使未回复（Mine.Waiting 仍为 1）也归零；
//   - 未指派、他人负责、已关闭、垃圾会话不计入；
//   - 他人负责的会话中 @我 计 1，已读后归零；指派给我且同时 @我 的会话去重只计 1；
//   - 指派给我的未解决工单收到他人备注计 1，自己发备注不计，已读后归零；
//   - 参与的内部聊天收到对方消息计 1，自己发消息不计，已读或退群后不再计入；
//   - 跨工作区完全隔离。
func TestGetInboxUnread(t *testing.T) {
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
	sysB := identity.Subject{Type: identity.System, ID: "test", Tenant: beta.ID}

	agentRole, err := env.Roles.RoleByName(ctx, "坐席", alpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := addMember.Handle(ctx, sysA, member.AddParams{Email: "alice@alpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := addMember.Handle(ctx, sysA, member.AddParams{Email: "bob@alpha.com", Name: "Bob", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}

	subOwner := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: alpha.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subBob := identity.Subject{Type: member.Type, ID: bob.ID, Tenant: alpha.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subBetaOwner := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	chA, err := channel.NewCreate(env.DB).Handle(ctx, sysA, channel.CreateParams{Kind: channel.Test, Name: "A测试渠道"})
	if err != nil {
		t.Fatal(err)
	}
	chB, err := channel.NewCreate(env.DB).Handle(ctx, sysB, channel.CreateParams{Kind: channel.Test, Name: "B测试渠道"})
	if err != nil {
		t.Fatal(err)
	}

	down := conversation.Downstream{}
	recv := conversation.NewReceive(env.DB, channel.DefaultRegistry(), down)
	assign := conversation.NewAssign(env.DB, down)
	addNote := conversation.NewAddNote(env.DB, down)
	markRead := conversation.NewMarkRead(env.DB, nil)
	closeConv := conversation.NewClose(env.DB, down)
	markSpam := conversation.NewMarkSpam(env.DB, down)
	getInbox := conversation.NewGetInbox(env.DB)

	assertUnread := func(label string, sub identity.Subject, want int) {
		t.Helper()
		dto, err := getInbox.Handle(ctx, sub)
		if err != nil {
			t.Fatalf("%s: GetInbox 失败：%v", label, err)
		}
		if dto.Unread != want {
			t.Fatalf("%s: Unread 期望 %d，实际 %d (mine=%+v mentions=%+v)", label, want, dto.Unread, dto.Mine, dto.Mentions)
		}
	}

	// 1. 未指派与跨工作区会话均不计入 Alice 未读
	unassigned, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: chA.ID, From: "u1", FromName: "未指派客户", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	betaConv, err := recv.Handle(ctx, sysB, conversation.ReceiveParams{ChannelID: chB.ID, From: "b1", FromName: "B客户", Text: "hi beta"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assign.Handle(ctx, subBetaOwner, betaConv.ConversationID, conversation.Assignment{AssigneeID: &beta.OwnerID}); err != nil {
		t.Fatal(err)
	}
	assertUnread("初始无指派", subAlice, 0)
	assertUnread("Beta 工作区独立计未读", subBetaOwner, 1)

	// 2. 指派给 Alice 的打开会话计 1；点进标记已读后即使未回复（Mine.Waiting=1）Unread 也归零
	mine1, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: chA.ID, From: "c1", FromName: "客户1", Text: "need help"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assign.Handle(ctx, subOwner, mine1.ConversationID, conversation.Assignment{AssigneeID: &alice.ID}); err != nil {
		t.Fatal(err)
	}
	assertUnread("指派给我且未读", subAlice, 1)

	// 在同一条指派给 Alice 的会话中同时 @Alice，应去重只计 1
	noteOnMine, err := addNote.Handle(ctx, subOwner, mine1.ConversationID, conversation.NoteBody{
		Text: "请跟进", Mentions: []string{alice.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUnread("指派给我且同时 @我 应去重计 1", subAlice, 1)

	if err := markRead.Handle(ctx, subAlice, mine1.ConversationID, noteOnMine.Seq); err != nil {
		t.Fatal(err)
	}
	dtoAfterRead, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if dtoAfterRead.Mine.Waiting != 1 || dtoAfterRead.Unread != 0 {
		t.Fatalf("已读未回复时应保持 Mine.Waiting=1 且 Unread=0，实际 waiting=%d unread=%d", dtoAfterRead.Mine.Waiting, dtoAfterRead.Unread)
	}

	// 3. 关闭会话、垃圾会话不计入 Unread
	closedConv, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: chA.ID, From: "c2", FromName: "已关闭客户", Text: "bye"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assign.Handle(ctx, subOwner, closedConv.ConversationID, conversation.Assignment{AssigneeID: &alice.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := closeConv.Handle(ctx, subOwner, closedConv.ConversationID); err != nil {
		t.Fatal(err)
	}
	spamConv, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: chA.ID, From: "c3", FromName: "垃圾客户", Text: "ads"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assign.Handle(ctx, subOwner, spamConv.ConversationID, conversation.Assignment{AssigneeID: &alice.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := markSpam.Handle(ctx, subOwner, spamConv.ConversationID, conversation.MarkSpamBody{}); err != nil {
		t.Fatal(err)
	}
	assertUnread("已关闭与垃圾会话不计未读", subAlice, 0)

	// 4. 未指派/他人负责的会话中 @Alice 计 1，已读后归零
	mentionNote, err := addNote.Handle(ctx, subOwner, unassigned.ConversationID, conversation.NoteBody{
		Text: "帮忙看看这个客户", Mentions: []string{alice.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUnread("他人会话 @我 计 1", subAlice, 1)
	if err := markRead.Handle(ctx, subAlice, unassigned.ConversationID, mentionNote.Seq); err != nil {
		t.Fatal(err)
	}
	assertUnread("已读 @我 后归零", subAlice, 0)

	// 5. 指派给 Alice 的未解决工单：他人发备注计 1，已读归零；自己发备注不计；已解决工单不计
	tk, err := conversation.NewCreateTicket(env.DB, down).Handle(ctx, subOwner, conversation.CreateTicketParams{
		Title: "核对入账", Description: "请排查", AssigneeID: &alice.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	addTicketNote := conversation.NewAddTicketNote(env.DB, down)
	tkNoteByOwner, err := addTicketNote.Handle(ctx, subOwner, tk.ID, "补充流水号", nil)
	if err != nil {
		t.Fatal(err)
	}
	assertUnread("指派给我的未解决工单有他人备注计 1", subAlice, 1)
	if err := markRead.Handle(ctx, subAlice, tk.ID, tkNoteByOwner.Seq); err != nil {
		t.Fatal(err)
	}
	assertUnread("工单已读后归零", subAlice, 0)
	if _, err := addTicketNote.Handle(ctx, subAlice, tk.ID, "我自己的排查记录", nil); err != nil {
		t.Fatal(err)
	}
	assertUnread("自己在工单发备注不计未读", subAlice, 0)
	// 已解决工单即使他人再补备注（无 @我）也不计入 Unread
	if _, err := conversation.NewSetTicketStatus(env.DB, down).Handle(ctx, subOwner, tk.ID, conversation.TicketResolved); err != nil {
		t.Fatal(err)
	}
	if _, err := addTicketNote.Handle(ctx, subOwner, tk.ID, "已归档", nil); err != nil {
		t.Fatal(err)
	}
	assertUnread("已解决工单不计未读", subAlice, 0)

	// 6. 内部聊天：对方发消息计 1，自己发不计，已读清零；退群后不再计入
	dm, err := conversation.NewCreateDirectChat(env.DB, down).Handle(ctx, subAlice, conversation.CreateDirectChatParams{ParticipantID: bob.ID})
	if err != nil {
		t.Fatal(err)
	}
	sendChat := conversation.NewSendChatMessage(env.DB, down)
	if _, err := sendChat.Handle(ctx, subAlice, dm.ID, conversation.SendChatMessageBody{Text: "hi bob"}); err != nil {
		t.Fatal(err)
	}
	assertUnread("自己发聊天消息不计未读", subAlice, 0)
	assertUnread("Bob 收到单聊消息计 1", subBob, 1)

	bobMsg, err := sendChat.Handle(ctx, subBob, dm.ID, conversation.SendChatMessageBody{Text: "hi alice"})
	if err != nil {
		t.Fatal(err)
	}
	assertUnread("Alice 收到单聊消息计 1", subAlice, 1)
	if err := markRead.Handle(ctx, subAlice, dm.ID, bobMsg.Seq); err != nil {
		t.Fatal(err)
	}
	assertUnread("Alice 读过单聊后归零", subAlice, 0)

	grp, err := conversation.NewCreateGroupChat(env.DB, down).Handle(ctx, subOwner, conversation.CreateGroupChatParams{
		Name: "协作群", MemberIDs: []string{alice.ID, bob.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sendChat.Handle(ctx, subBob, grp.ID, conversation.SendChatMessageBody{Text: "群里同步一下"}); err != nil {
		t.Fatal(err)
	}
	assertUnread("群聊新消息计 1", subAlice, 1)
	if err := conversation.NewLeaveChat(env.DB, down).Handle(ctx, subAlice, grp.ID); err != nil {
		t.Fatal(err)
	}
	assertUnread("退群后不再计未读", subAlice, 0)
}

// TestTimelineLatestAndAround 验证超过单页上限的时间线拉取语义：
//   - after=0 返回最新的 limit 条且按 seq 升序，保证长会话打开时能看到最新消息并正确标已读；
//   - after>0 返回 seq > after 的升序增量片段；
//   - HTTP around 命中开头区间（around <= limit/2）时返回从头开始的窗口而非尾部。
func TestTimelineLatestAndAround(t *testing.T) {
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
	sysA := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.ID}
	subOwner := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	ch, err := channel.NewCreate(env.DB).Handle(ctx, sysA, channel.CreateParams{Kind: channel.Test, Name: "测试渠道"})
	if err != nil {
		t.Fatal(err)
	}
	recv := conversation.NewReceive(env.DB, channel.DefaultRegistry(), conversation.Downstream{})
	var convID string
	for i := 1; i <= 6; i++ {
		res, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: ch.ID, From: "cust-long", FromName: "长会话客户", Text: "msg"})
		if err != nil {
			t.Fatal(err)
		}
		convID = res.ConversationID
	}

	tl := conversation.NewTimeline(env.DB)

	// 1. after=0, limit=3 应返回最新的 3 条（seq 4, 5, 6）且按 seq 升序
	latest, err := tl.Handle(ctx, subOwner, convID, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 3 || latest[0].Seq != 4 || latest[1].Seq != 5 || latest[2].Seq != 6 {
		t.Fatalf("after=0 应返回最新 3 条升序，实际：%v", latest)
	}

	// 2. after=2, limit=3 应返回 seq 3, 4, 5
	inc, err := tl.Handle(ctx, subOwner, convID, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(inc) != 3 || inc[0].Seq != 3 || inc[1].Seq != 4 || inc[2].Seq != 5 {
		t.Fatalf("after=2 应返回 seq 3..5，实际：%v", inc)
	}

	// 3. HTTP around=2, limit=4（around <= limit/2）应返回开头窗口 seq 1..4，而不是尾部
	reqCtx := identity.WithSubject(ctx, subOwner)
	aroundOut, err := tl.HTTP(reqCtx, &conversation.TimelineInput{ID: convID, Around: 2, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(aroundOut.Body) != 4 || aroundOut.Body[0].Seq != 1 || aroundOut.Body[3].Seq != 4 {
		t.Fatalf("around=2 应返回开头窗口 seq 1..4，实际：%v", aroundOut.Body)
	}
}

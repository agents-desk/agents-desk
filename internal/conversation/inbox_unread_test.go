package conversation_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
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

	agentRole, err := env.Roles.RoleByCode(ctx, "agent", alpha.ID)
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

// TestUnifiedUnreadMuteAndBusinessChannels 验证第一性原理收件箱未读体系：
//   - 统一未读列表 ListUnread 与 Inbox.Unread 严格 1:1 守恒，并同步给出 MineUnread / Tickets.MineUnread / Tickets.Unread；
//   - 商务沟通按具体个人商务渠道汇总未读会话数（Channels[].UnreadChats），且同时包含本人渠道与协作渠道；
//   - SetMute 静音后排除普通未读红标与 ListUnread，但明确 @我 穿透静音；取消静音后恢复；
//   - MarkAllRead 一键全部标为已读后所有红标与 ListUnread 归零，且严格跨工作区隔离。
func TestUnifiedUnreadMuteAndBusinessChannels(t *testing.T) {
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
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", alpha.ID)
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
	subBeta := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	createCh := channel.NewCreate(env.DB)
	pubCh, err := createCh.Handle(ctx, sysA, channel.CreateParams{Kind: channel.Test, Name: "公共测试渠道"})
	if err != nil {
		t.Fatal(err)
	}
	// 为 Alice 创建两个个人 Telegram 商务渠道，并为第一个配置 Bob 为默认协作成员
	aliceID := alice.ID
	bizSettings := channel.SetBusinessPolicy(nil, channel.BusinessPolicy{
		DefaultCollaboratorIDs: []string{bob.ID},
	})
	bizCh1 := &channel.Channel{
		ID: database.NewID(), TenantID: alpha.ID, Kind: channel.TelegramAccount,
		Name: "Alice TG 1", Settings: bizSettings, OwnerMemberID: &aliceID, Enabled: true,
	}
	bizCh2 := &channel.Channel{
		ID: database.NewID(), TenantID: alpha.ID, Kind: channel.TelegramAccount,
		Name: "Alice TG 2", Settings: map[string]any{}, OwnerMemberID: &aliceID, Enabled: true,
	}
	for _, ch := range []*channel.Channel{bizCh1, bizCh2} {
		if _, err := env.DB.NewInsert().Model(ch).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = &b2bRecordingConnector{}
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })

	down := conversation.Downstream{Hub: hub, Roles: env.Roles}
	recv := conversation.NewReceive(env.DB, reg, down)
	assign := conversation.NewAssign(env.DB, down)
	getInbox := conversation.NewGetInbox(env.DB)
	listUnread := conversation.NewListUnread(env.DB, env.Files)
	getChatUnread := conversation.NewGetChatUnread(env.DB)
	setMute := conversation.NewSetMute(env.DB, nil)
	markAllRead := conversation.NewMarkAllRead(env.DB, nil)
	sendChat := conversation.NewSendChatMessage(env.DB, down)
	getChat := conversation.NewGetChat(env.DB, env.Files)

	// 1. 指派给 Alice 的客服会话 + 1 条指派给 Alice 的工单备注 + 1 个内部群聊 + 2 个不同商务渠道的外部聊天
	svc, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: pubCh.ID, From: "svc-u1", FromName: "老客户", Text: "请帮我查一下"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assign.Handle(ctx, subOwner, svc.ConversationID, conversation.Assignment{AssigneeID: &alice.ID}); err != nil {
		t.Fatal(err)
	}

	tk, err := conversation.NewCreateTicket(env.DB, down).Handle(ctx, subOwner, conversation.CreateTicketParams{
		Title: "退款核对", Description: "查看流水", AssigneeID: &alice.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conversation.NewAddTicketNote(env.DB, down).Handle(ctx, subOwner, tk.ID, "请优先处理", nil); err != nil {
		t.Fatal(err)
	}

	grp, err := conversation.NewCreateGroupChat(env.DB, down).Handle(ctx, subOwner, conversation.CreateGroupChatParams{
		Name: "商务协作群", MemberIDs: []string{alice.ID, bob.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sendChat.Handle(ctx, subBob, grp.ID, conversation.SendChatMessageBody{Text: "同步一下进度"}); err != nil {
		t.Fatal(err)
	}

	biz1, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: bizCh1.ID, From: "tg-c1", FromName: "TG客户1", Text: "hello tg1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: bizCh1.ID, From: "tg-c1", FromName: "TG客户1", Text: "second msg"}); err != nil {
		t.Fatal(err)
	}
	biz2, err := recv.Handle(ctx, sysA, conversation.ReceiveParams{ChannelID: bizCh2.ID, From: "tg-c2", FromName: "TG客户2", Text: "hello tg2"})
	if err != nil {
		t.Fatal(err)
	}

	// 验证顶层 Inbox.Unread 与分项、ListUnread 严格 1:1 守恒（共 5 条）
	inboxDTO, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if inboxDTO.Unread != 5 || inboxDTO.MineUnread != 1 || inboxDTO.Tickets.MineUnread != 1 || inboxDTO.Tickets.Unread != 1 {
		t.Fatalf("Inbox 未读分项不符：%+v", inboxDTO)
	}
	unreadPage, err := listUnread.Handle(ctx, subAlice, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unreadPage.Items) != 5 {
		t.Fatalf("ListUnread 应与 Inbox.Unread 守恒为 5，实际 %d", len(unreadPage.Items))
	}

	// 验证分商务渠道未读会话数：TG1 有 2 条消息但只计 1 个未读会话，TG2 计 1 个未读会话
	chatUnread, err := getChatUnread.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if chatUnread.InternalUnreadChats != 1 || chatUnread.ExternalUnreadChats != 2 || chatUnread.UnreadChats != 3 {
		t.Fatalf("ChatUnread 未读会话数不符：%+v", chatUnread)
	}
	chMap := map[string]conversation.ChatChannelUnreadDTO{}
	for _, ch := range chatUnread.Channels {
		chMap[ch.ChannelID] = ch
	}
	if chMap[bizCh1.ID].UnreadChats != 1 || !chMap[bizCh1.ID].Owned || chMap[bizCh2.ID].UnreadChats != 1 || !chMap[bizCh2.ID].Owned {
		t.Fatalf("Alice 商务渠道分项未读不符：%+v", chatUnread.Channels)
	}
	// Bob 作为协作成员参与 bizCh1，应能看到 bizCh1 且 Owned=false、UnreadChats=1
	bobChatUnread, err := getChatUnread.Handle(ctx, subBob)
	if err != nil {
		t.Fatal(err)
	}
	if len(bobChatUnread.Channels) != 1 || bobChatUnread.Channels[0].ChannelID != bizCh1.ID || bobChatUnread.Channels[0].Owned || bobChatUnread.Channels[0].UnreadChats != 1 {
		t.Fatalf("Bob 协作商务渠道未读不符：%+v", bobChatUnread.Channels)
	}

	// 2. 跨工作区成员无法静音 Alpha 会话
	if err := setMute.Handle(ctx, subBeta, biz1.ConversationID, true); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区静音应返回 ErrNotFound，实际：%v", err)
	}

	// 3. Alice 静音 TG1 会话与内部群聊：DTO.Muted=true，红标与 ListUnread 立刻减少 2，TG1 渠道未读归零
	if err := setMute.Handle(ctx, subAlice, biz1.ConversationID, true); err != nil {
		t.Fatal(err)
	}
	if err := setMute.Handle(ctx, subAlice, grp.ID, true); err != nil {
		t.Fatal(err)
	}
	mutedChat, err := getChat.Handle(ctx, subAlice, biz1.ConversationID)
	if err != nil || !mutedChat.Muted {
		t.Fatalf("静音后 ChatDTO.Muted 应为 true：err=%v dto=%+v", err, mutedChat)
	}
	inboxAfterMute, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if inboxAfterMute.Unread != 3 {
		t.Fatalf("静音 2 个聊天后 Unread 应为 3，实际 %d", inboxAfterMute.Unread)
	}
	unreadAfterMute, err := listUnread.Handle(ctx, subAlice, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unreadAfterMute.Items) != 3 {
		t.Fatalf("静音 2 个聊天后 ListUnread 应为 3，实际 %d", len(unreadAfterMute.Items))
	}
	chatUnreadAfterMute, err := getChatUnread.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if chatUnreadAfterMute.InternalUnreadChats != 0 || chatUnreadAfterMute.ExternalUnreadChats != 1 {
		t.Fatalf("静音后聊天未读会话数应为 internal=0 external=1，实际 %+v", chatUnreadAfterMute)
	}
	for _, ch := range chatUnreadAfterMute.Channels {
		if ch.ChannelID == bizCh1.ID && ch.UnreadChats != 0 {
			t.Fatalf("静音 TG1 后该渠道未读应归零，实际 %+v", ch)
		}
	}

	// 4. 实时推送提醒验证：向已静音的内部群聊发普通消息时，Alice 收到推送但不带 alert；明确 @Alice 时 alert=mention 穿透静音
	aliceSub := hub.Subscribe(push.Channel(alpha.ID, alice.ID))
	defer aliceSub.Close()

	if _, err := sendChat.Handle(ctx, subBob, grp.ID, conversation.SendChatMessageBody{Text: "静音群普通消息"}); err != nil {
		t.Fatal(err)
	}
	if ev := readAlert(t, aliceSub); ev.Alert != "" {
		t.Fatalf("已静音群聊普通消息不应触发 alert，实际：%q", ev.Alert)
	}

	if _, err := sendChat.Handle(ctx, subBob, grp.ID, conversation.SendChatMessageBody{
		Text: "@Alice 紧急确认", Mentions: []string{alice.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if ev := readAlert(t, aliceSub); ev.Alert != push.AlertMention {
		t.Fatalf("已静音群聊中 @我 应穿透触发 mention alert，实际：%q", ev.Alert)
	}
	inboxAfterMention, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if inboxAfterMention.Unread != 4 {
		t.Fatalf("静音群聊中 @我 应穿透静音使 Unread=4，实际 %d", inboxAfterMention.Unread)
	}
	unreadAfterMention, err := listUnread.Handle(ctx, subAlice, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundMentioned := false
	for _, it := range unreadAfterMention.Items {
		if it.ID == grp.ID && it.Mentioned {
			foundMentioned = true
		}
	}
	if !foundMentioned {
		t.Fatalf("静音群聊中 @我 未在 ListUnread 中标出 Mentioned=true")
	}

	// 5. 取消静音 TG1 后恢复计入未读
	if err := setMute.Handle(ctx, subAlice, biz1.ConversationID, false); err != nil {
		t.Fatal(err)
	}
	inboxAfterUnmute, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	if inboxAfterUnmute.Unread != 5 {
		t.Fatalf("取消静音后 Unread 应恢复为 5，实际 %d", inboxAfterUnmute.Unread)
	}

	// 6. 一键全部标为已读后全部归零，且不影响其他成员（Bob 的协作未读仍为 1）
	if err := markAllRead.Handle(ctx, subAlice); err != nil {
		t.Fatal(err)
	}
	inboxAfterReadAll, err := getInbox.Handle(ctx, subAlice)
	if err != nil {
		t.Fatal(err)
	}
	unreadAfterReadAll, err := listUnread.Handle(ctx, subAlice, nil)
	if err != nil {
		t.Fatal(err)
	}
	if inboxAfterReadAll.Unread != 0 || len(unreadAfterReadAll.Items) != 0 {
		t.Fatalf("全部已读后应归零：inbox=%d list=%d", inboxAfterReadAll.Unread, len(unreadAfterReadAll.Items))
	}
	_ = biz2
	bobAfterAliceReadAll, err := getChatUnread.Handle(ctx, subBob)
	if err != nil {
		t.Fatal(err)
	}
	if bobAfterAliceReadAll.ExternalUnreadChats != 1 {
		t.Fatalf("Alice 全部已读不应影响 Bob 未读：%+v", bobAfterAliceReadAll)
	}
}

package conversation_test

import (
	"context"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestDeleteMessages 验证单条与批量删除、删除后从时间线隐藏、最后一条消息删除后预览回退、
// 被引用消息标出 reply_to_deleted、未送达消息跳过投递、外部渠道同步删除与跨工作区隔离。
func TestDeleteMessages(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	down := conversation.Downstream{Roles: env.Roles}

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	tn, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "del-alpha", Slug: "del-alpha", OwnerEmail: "owner@delalpha.com", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherTn, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "del-beta", Slug: "del-beta", OwnerEmail: "owner@delbeta.com", OwnerName: "Other", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files).Handle(ctx, sys, member.AddParams{
		Email: "alice@delalpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: tn.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	subOther := identity.Subject{Type: member.Type, ID: otherTn.OwnerID, Tenant: otherTn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	// 1. 内部聊天：发送两条消息，第二条引用第一条；删除第二条后预览回退到第一条，删除第一条后第二条引用应标记 deleted
	chat, err := conversation.NewCreateDirectChat(env.DB, down).Handle(ctx, subOwner, conversation.CreateDirectChatParams{ParticipantID: alice.ID})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, chat.ID, conversation.SendChatMessageBody{Text: "第一条消息"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, chat.ID, conversation.SendChatMessageBody{
		Text: "第二条引用消息", ReplyToItemID: m1.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	del := conversation.NewDeleteMessages(env.DB, channel.DefaultRegistry(), down)

	// 非作者不能删除内部聊天消息；跨工作区返回 ErrNotFound
	if err := del.Handle(ctx, subOwner, chat.ID, conversation.DeleteMessagesBody{ItemIDs: []string{m1.ID}}); !errors.Is(err, conversation.ErrMessageNotAuthor) {
		t.Fatalf("非作者删除内部消息应被拒绝：%v", err)
	}
	if err := del.Handle(ctx, subOther, chat.ID, conversation.DeleteMessagesBody{ItemIDs: []string{m1.ID}}); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区删除应返回 ErrNotFound：%v", err)
	}

	// 删除第一条消息后，时间线只剩 m2，且 m2.ReplyToDeleted == true
	if err := del.Handle(ctx, subAlice, chat.ID, conversation.DeleteMessagesBody{ItemIDs: []string{m1.ID}}); err != nil {
		t.Fatal(err)
	}
	// 重复删除幂等
	if err := del.Handle(ctx, subAlice, chat.ID, conversation.DeleteMessagesBody{ItemIDs: []string{m1.ID}}); err != nil {
		t.Fatalf("重复删除应幂等：%v", err)
	}
	tl, err := conversation.NewTimeline(env.DB).Handle(ctx, subOwner, chat.ID, 0, 20)
	if err != nil || len(tl) != 1 || tl[0].ID != m2.ID || !tl[0].ReplyToDeleted {
		t.Fatalf("删除被引用消息后时间线状态不对：%+v err=%v", tl, err)
	}

	// 删除 m2 后，聊天列表预览为空且未读数清零
	if err := del.Handle(ctx, subAlice, chat.ID, conversation.DeleteMessagesBody{ItemIDs: []string{m2.ID}}); err != nil {
		t.Fatal(err)
	}
	chats, err := conversation.NewListChats(env.DB).Handle(ctx, subOwner, &conversation.ListChatsInput{})
	if err != nil || len(chats.Items) != 1 || chats.Items[0].Preview != "" || chats.Items[0].UnreadCount != 0 {
		t.Fatalf("全删后聊天预览与未读数应清空：%+v err=%v", chats.Items, err)
	}

	// 2. 外部支持删除渠道（含未送达消息本地删除与已送达消息批量同步删除）
	tgConn := &stubMutatorConnector{
		caps: channel.Capabilities{
			Transport:          channel.TransportLongConnection,
			MessageTypes:       []string{"text"},
			SupportsDirect:     true,
			SupportsEdit:       true,
			SupportsDelete:     true,
			SupportsDeleteMode: true,
		},
	}
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = tgConn
	aliceID := alice.ID
	tgCh := &channel.Channel{
		ID: "019a0000-0000-7000-8000-000000000301", TenantID: tn.ID, Kind: channel.TelegramAccount,
		Name: "Alice TG", Settings: map[string]any{}, OwnerMemberID: &aliceID, Enabled: true,
	}
	if _, err := env.DB.NewInsert().Model(tgCh).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	rec, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, sys, conversation.ReceiveParams{
		ChannelID:      tgCh.ID,
		From:           "tg:user:777",
		FromName:       "Partner",
		ExternalID:     "tg:user:777:10",
		ExternalChatID: "tg:user:777",
		ExternalRefs:   []channel.ExternalRef{{ScopeKey: "account", MessageID: "10", Seq: 0}},
		Text:           "对方发来的消息",
		PeerMeta:       map[string]any{"peer_type": "user", "peer_id": int64(777)},
	})
	if err != nil {
		t.Fatal(err)
	}
	out1, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, rec.ConversationID, conversation.SendChatMessageBody{Text: "我发的第一条"})
	if err != nil {
		t.Fatal(err)
	}
	outPending, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, rec.ConversationID, conversation.SendChatMessageBody{Text: "未送达先删"})
	if err != nil {
		t.Fatal(err)
	}
	deliver := conversation.NewDeliver(env.DB, reg, down)
	if err := deliver.Job(ctx, conversation.Appended{
		TenantID: tn.ID, ConversationID: rec.ConversationID, ItemID: out1.ID, Seq: out1.Seq,
	}); err != nil {
		t.Fatal(err)
	}

	delExt := conversation.NewDeleteMessages(env.DB, reg, down)
	// 删除未送达的 outPending：不调用远端删除，后续 Deliver.Job 应自动跳过不再发出
	if err := delExt.Handle(ctx, subAlice, rec.ConversationID, conversation.DeleteMessagesBody{
		ItemIDs: []string{outPending.ID}, Scope: channel.DeleteForEveryone,
	}); err != nil {
		t.Fatal(err)
	}
	if len(tgConn.deletes) != 0 {
		t.Fatalf("未送达消息删除不应调用远端删除：%+v", tgConn.deletes)
	}
	beforeSent := len(tgConn.sent)
	if err := deliver.Job(ctx, conversation.Appended{
		TenantID: tn.ID, ConversationID: rec.ConversationID, ItemID: outPending.ID, Seq: outPending.Seq,
	}); err != nil {
		t.Fatal(err)
	}
	if len(tgConn.sent) != beforeSent {
		t.Fatalf("已删除的未送达消息不应再投递到外部渠道")
	}

	// 检查时间线能力位：Telegram 单聊双方消息均可删除且支持 everyone/self；仅己方已送达消息可编辑
	extTL, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subAlice, rec.ConversationID, 0, 20)
	if err != nil || len(extTL) != 2 {
		t.Fatalf("应剩 2 条已送达消息：%+v err=%v", extTL, err)
	}
	if extTL[0].CanEdit || !extTL[0].CanDelete || len(extTL[0].DeleteModes) != 2 {
		t.Fatalf("单聊对方消息能力位不对：%+v", extTL[0])
	}
	if !extTL[1].CanEdit || !extTL[1].CanDelete || len(extTL[1].DeleteModes) != 2 {
		t.Fatalf("单聊己方消息能力位不对：%+v", extTL[1])
	}

	// 批量删除对方消息和己方消息（选 DeleteForSelf）
	if err := delExt.Handle(ctx, subAlice, rec.ConversationID, conversation.DeleteMessagesBody{
		ItemIDs: []string{rec.Item.ID, out1.ID},
		Scope:   channel.DeleteForSelf,
	}); err != nil {
		t.Fatal(err)
	}
	if len(tgConn.deletes) != 1 || tgConn.deletes[0].Scope != channel.DeleteForSelf || len(tgConn.deletes[0].ExternalMsgIDs) != 2 {
		t.Fatalf("远端批量删除参数不对：%+v", tgConn.deletes)
	}
	extTLAfter, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subAlice, rec.ConversationID, 0, 20)
	if err != nil || len(extTLAfter) != 0 {
		t.Fatalf("批量删除后时间线应为空：%+v err=%v", extTLAfter, err)
	}
}

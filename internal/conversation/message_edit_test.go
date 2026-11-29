package conversation_test

import (
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/queue/queuetest"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// stubMutatorConnector 模拟支持原地编辑与删除的外部渠道连接器，记录远端请求并支持注入错误。
type stubMutatorConnector struct {
	caps      channel.Capabilities
	sent      []channel.Outgoing
	edits     []channel.EditMessageRequest
	deletes   []channel.DeleteMessagesRequest
	editErr   error
	deleteErr error
	nextID    int
}

func (c *stubMutatorConnector) Capabilities() channel.Capabilities { return c.caps }

func (c *stubMutatorConnector) Send(_ context.Context, m channel.Outgoing) (channel.SendResult, error) {
	c.sent = append(c.sent, m)
	c.nextID++
	msgID := "msg-" + m.ItemID
	return channel.SendResult{
		ExternalID: msgID,
		Refs:       []channel.ExternalRef{{ScopeKey: "account", MessageID: msgID, Seq: 0}},
		Delivered:  true,
	}, nil
}

func (c *stubMutatorConnector) EditMessage(_ context.Context, req channel.EditMessageRequest) (time.Time, error) {
	if c.editErr != nil {
		return time.Time{}, c.editErr
	}
	c.edits = append(c.edits, req)
	return time.Now().UTC(), nil
}

func (c *stubMutatorConnector) DeleteMessages(_ context.Context, req channel.DeleteMessagesRequest) error {
	if c.deleteErr != nil {
		return c.deleteErr
	}
	c.deletes = append(c.deletes, req)
	return nil
}

// TestEditMessage 验证内部备注、内部聊天与支持原地编辑的外部渠道的消息编辑行为、远端失败回退与跨工作区隔离。
func TestEditMessage(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	down := conversation.Downstream{Roles: env.Roles}

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	tn, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "alpha", Slug: "alpha", OwnerEmail: "owner@alpha.com", OwnerName: "主管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherTn, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "beta", Slug: "beta", OwnerEmail: "owner@beta.com", OwnerName: "他租户", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	add := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := add.Handle(ctx, sys, member.AddParams{Email: "alice@alpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := add.Handle(ctx, sys, member.AddParams{Email: "bob@alpha.com", Name: "Bob", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: tn.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	subBob := identity.Subject{Type: member.Type, ID: bob.ID, Tenant: tn.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	subOther := identity.Subject{Type: member.Type, ID: otherTn.OwnerID, Tenant: otherTn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	extConn := &stubMutatorConnector{
		caps: channel.Capabilities{
			Transport:      channel.TransportLongConnection,
			MessageTypes:   []string{"text"},
			SupportsDirect: true,
			SupportsEdit:   true,
			SupportsDelete: true,
		},
	}
	noEditConn := &stubMutatorConnector{
		caps: channel.Capabilities{
			Transport:      channel.TransportLongConnection,
			MessageTypes:   []string{"text"},
			SupportsDirect: true,
		},
	}
	reg := channel.DefaultRegistry()
	reg[channel.Telegram] = extConn
	reg[channel.WeCom] = noEditConn

	chEditable, err := channel.NewCreate(env.DB).Handle(ctx, sys, channel.CreateParams{Kind: channel.Telegram, Name: "TG"})
	if err != nil {
		t.Fatal(err)
	}
	chNoEdit, err := channel.NewCreate(env.DB).Handle(ctx, sys, channel.CreateParams{Kind: channel.WeCom, Name: "WeCom"})
	if err != nil {
		t.Fatal(err)
	}

	rec, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, sys, conversation.ReceiveParams{
		ChannelID: chEditable.ID, From: "rahul", FromName: "Rahul", Text: "Where is my order?",
	})
	if err != nil {
		t.Fatal(err)
	}
	edit := conversation.NewEditMessage(env.DB, reg, down)

	// 1. 内部备注可以随时编辑，原 timeline_items 保持不可变
	note, err := conversation.NewAddNote(env.DB, down).Handle(ctx, subAlice, rec.ConversationID, conversation.NoteBody{Text: "初稿"})
	if err != nil {
		t.Fatal(err)
	}
	edited, err := edit.Handle(ctx, subAlice, rec.ConversationID, note.ID, conversation.EditMessageBody{Text: "改过的备注"})
	if err != nil || edited.Content.Text != "改过的备注" || edited.Revision != 1 || edited.EditedAt == nil {
		t.Fatalf("编辑后的备注不对：%+v err=%v", edited, err)
	}
	var stored conversation.Item
	if err := env.DB.NewSelect().Model(&stored).Where("id = ?", note.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if stored.Content.Text != "初稿" {
		t.Fatalf("时间线项本身不应被改写：%+v", stored.Content)
	}
	if _, err := edit.Handle(ctx, subBob, rec.ConversationID, note.ID, conversation.EditMessageBody{Text: "别人改"}); !errors.Is(err, conversation.ErrMessageNotAuthor) {
		t.Fatalf("非作者编辑内部备注应被拒绝：%v", err)
	}
	if _, err := edit.Handle(ctx, subOther, rec.ConversationID, note.ID, conversation.EditMessageBody{Text: "跨工作区"}); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区编辑应返回 ErrNotFound：%v", err)
	}

	// 2. 支持编辑的外部渠道：未送达前不能编辑；送达后先同步调用远端编辑，再落本地修订
	reply, err := conversation.NewReply(env.DB, down).Handle(ctx, subAlice, rec.ConversationID, conversation.ReplyBody{Text: "已经发货了"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := edit.Handle(ctx, subAlice, rec.ConversationID, reply.ID, conversation.EditMessageBody{Text: "还没送达"}); !errors.Is(err, conversation.ErrMessageNotEditable) {
		t.Fatalf("未送达的外部消息不能编辑：%v", err)
	}
	if err := conversation.NewDeliver(env.DB, reg, down).Job(ctx, conversation.Appended{
		TenantID: tn.ID, ConversationID: rec.ConversationID, ItemID: reply.ID, Seq: reply.Seq,
	}); err != nil {
		t.Fatal(err)
	}
	// 远端报错时绝不落本地修订
	extConn.editErr = channel.ErrEditExpired.New()
	if _, err := edit.Handle(ctx, subAlice, rec.ConversationID, reply.ID, conversation.EditMessageBody{Text: "超时修改"}); !errors.Is(err, channel.ErrEditExpired) {
		t.Fatalf("远端编辑超限错误应原样透传：%v", err)
	}
	extConn.editErr = nil

	// 远端编辑带译文：远端收到译文，本地同时保存译文和成员原文
	editedReply, err := edit.Handle(ctx, subAlice, rec.ConversationID, reply.ID, conversation.EditMessageBody{
		Text:        "包裹已发出",
		Translation: &conversation.Translation{Language: "en", Text: "Parcel shipped"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if editedReply.Content.Text != "Parcel shipped" || editedReply.Content.Original != "包裹已发出" || editedReply.Content.Language != "en" || editedReply.Revision != 1 {
		t.Fatalf("带译文编辑结果不对：%+v", editedReply)
	}
	if len(extConn.edits) != 1 || extConn.edits[0].Text != "Parcel shipped" || extConn.edits[0].ExternalMsgID != "msg-"+reply.ID {
		t.Fatalf("远端未收到预期编辑请求：%+v", extConn.edits)
	}

	// 3. 客户发来的消息不能由成员编辑
	if _, err := edit.Handle(ctx, subAlice, rec.ConversationID, rec.Item.ID, conversation.EditMessageBody{Text: "改客户的话"}); !errors.Is(err, conversation.ErrMessageNotEditable) {
		t.Fatalf("客户的消息不能编辑：%v", err)
	}

	// 4. 不支持编辑的外部渠道（如企微）返回 ErrMessageNotEditable
	recNoEdit, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, sys, conversation.ReceiveParams{
		ChannelID: chNoEdit.ID, From: "u-wecom", FromName: "WeComUser", Text: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	replyNoEdit, err := conversation.NewReply(env.DB, down).Handle(ctx, subAlice, recNoEdit.ConversationID, conversation.ReplyBody{Text: "收到"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conversation.NewDeliver(env.DB, reg, down).Job(ctx, conversation.Appended{
		TenantID: tn.ID, ConversationID: recNoEdit.ConversationID, ItemID: replyNoEdit.ID, Seq: replyNoEdit.Seq,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := edit.Handle(ctx, subAlice, recNoEdit.ConversationID, replyNoEdit.ID, conversation.EditMessageBody{Text: "尝试编辑"}); !errors.Is(err, conversation.ErrMessageNotEditable) {
		t.Fatalf("不支持编辑的渠道应返回 ErrMessageNotEditable：%v", err)
	}

	// 5. 内部聊天：作者可随时编辑，其他参与者不能编辑
	chat, err := conversation.NewCreateDirectChat(env.DB, down).Handle(ctx, subOwner, conversation.CreateDirectChatParams{ParticipantID: alice.ID})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, chat.ID, conversation.SendChatMessageBody{Text: "初稿"})
	if err != nil {
		t.Fatal(err)
	}
	editedChat, err := edit.Handle(ctx, subAlice, chat.ID, msg.ID, conversation.EditMessageBody{Text: "改过的消息"})
	if err != nil || editedChat.Content.Text != "改过的消息" || editedChat.Revision != 1 {
		t.Fatalf("内部聊天消息编辑失败：%+v err=%v", editedChat, err)
	}
	if _, err := edit.Handle(ctx, subOwner, chat.ID, msg.ID, conversation.EditMessageBody{Text: "别人改"}); !errors.Is(err, conversation.ErrMessageNotAuthor) {
		t.Fatalf("其他参与者不应编辑他人内部聊天消息：%v", err)
	}
}

// TestEditPreviewSyncAndOnEditSink 验证编辑后清理旧译文缓存、触发 OnEdit 下游并同步聊天列表预览。
func TestEditPreviewSyncAndOnEditSink(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "edit-ext", Slug: "edit-ext", OwnerEmail: "owner@editext.com", OwnerName: "Owner", OwnerPassword: "password",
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
		Email: "alice@editext.com", Name: "Alice", Password: "password", RoleID: agentRole.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: tn.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}

	onEditTopic := queue.Topic[conversation.Appended]("test.conversation.on_edit")
	down := conversation.Downstream{
		Sinks: []conversation.Sink{{Topic: onEditTopic, OnEdit: true}},
		Roles: env.Roles,
	}
	edit := conversation.NewEditMessage(env.DB, channel.DefaultRegistry(), down)

	chat, err := conversation.NewCreateDirectChat(env.DB, down).Handle(ctx, subOwner, conversation.CreateDirectChatParams{ParticipantID: alice.ID})
	if err != nil {
		t.Fatal(err)
	}
	chatMsg, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, chat.ID, conversation.SendChatMessageBody{Text: "旧消息正文"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conversation.SaveTranslation(ctx, env.DB, down, tn.ID, chatMsg.ID, conversation.Translated{
		Language: "zh-CN", Translations: map[string]string{"en": "Old message text"},
	}); err != nil {
		t.Fatal(err)
	}
	beforeJobs := len(queuetest.Pending(t, env.DB, onEditTopic))
	if _, err := edit.Handle(ctx, subAlice, chat.ID, chatMsg.ID, conversation.EditMessageBody{Text: "更新后的列表预览正文"}); err != nil {
		t.Fatal(err)
	}
	afterJobs := queuetest.Pending(t, env.DB, onEditTopic)
	if len(afterJobs) != beforeJobs+1 {
		t.Fatalf("编辑消息后 OnEdit Sink 应入队重译任务，before=%d after=%d", beforeJobs, len(afterJobs))
	}
	var updatedItem conversation.Item
	if err := env.DB.NewSelect().Model(&updatedItem).Where("id = ?", chatMsg.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if updatedItem.Derived["language"] != nil || updatedItem.Derived["translations"] != nil || updatedItem.Derived["verified_language"] != nil {
		t.Fatalf("编辑后应清理旧的语言与译文缓存：%+v", updatedItem.Derived)
	}
	chats, err := conversation.NewListChats(env.DB).Handle(ctx, subOwner, &conversation.ListChatsInput{})
	if err != nil || len(chats.Items) != 1 || chats.Items[0].Preview != "更新后的列表预览正文" {
		t.Fatalf("聊天列表预览应同步最新编辑正文：%+v %v", chats.Items, err)
	}
}

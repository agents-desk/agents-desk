package widget

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/push"
)

// TestWidgetBidirectionalEditAndDelete 验证网页聊天渠道双向编辑与删除：
//   - 客服编辑与删除已回复的消息，实时推送给访客频道，访客时间线原地更新并隐藏已删除消息；
//   - 访客编辑与删除自己发出的消息，实时推送给客服工作台与访客频道，双方时间线同步一致。
func TestWidgetBidirectionalEditAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "widget-mut")

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	reg := channel.Registry{channel.Widget: NewConnector(hub), channel.Test: channel.TestConnector{}}
	down := conversation.Downstream{
		Sinks:       []conversation.Sink{{Topic: conversation.DeliverTopic}},
		Hub:         hub,
		Roles:       env.Roles,
		Registry:    reg,
		ContactPush: Push(hub),
	}

	sess, visitorSub := f.session(t, SessionBody{})
	contactSub := hub.Subscribe(Channel(f.widget.ID, sess.Contact.ID))
	defer contactSub.Close()
	memberSub := hub.Subscribe(push.Channel(f.system.Tenant, f.agent.ID))
	defer memberSub.Close()

	recv := conversation.NewReceive(env.DB, reg, down)
	send := NewSendMessage(env.DB, recv, env.Crypt)
	in := f.in(t, f.widget.ID)
	sent, err := send.Handle(in, visitorSub, MessageBody{ClientID: "c1", Text: "访客初稿"})
	if err != nil {
		t.Fatal(err)
	}
	convID := sent.ConversationID
	drainEvents := func(sub *broadcast.Subscription) {
		for {
			select {
			case <-sub.C():
			default:
				return
			}
		}
	}
	drainEvents(contactSub)
	drainEvents(memberSub)

	// 1. 访客编辑自己发出的消息：返回已编辑状态，坐席工作台与访客端均收到实时推送
	editedByVisitor, err := conversation.NewEditMessageByContact(env.DB, down).Handle(ctx, visitorSub, f.widget.ID, sent.Item.ID, "访客修改后的消息")
	if err != nil {
		t.Fatalf("访客编辑消息失败：%v", err)
	}
	if editedByVisitor.Text != "访客修改后的消息" || editedByVisitor.Revision != 1 || editedByVisitor.EditedAt == nil {
		t.Fatalf("访客编辑结果不对：%+v", editedByVisitor)
	}
	select {
	case raw := <-memberSub.C():
		var ev push.Event
		if err := json.Unmarshal(raw.Data, &ev); err != nil || ev.ID != convID {
			t.Fatalf("坐席收到的访客编辑推送不对：%s err=%v", string(raw.Data), err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("访客编辑消息后坐席未收到实时推送")
	}
	drainEvents(contactSub)

	// 2. 客服回复并投递到网页渠道，随后客服编辑该回复：访客端收到实时推送且时间线原地更新
	reply, err := conversation.NewReply(env.DB, down).Handle(ctx, f.agent, convID, conversation.ReplyBody{Text: "客服原回复"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conversation.NewDeliver(env.DB, reg, down).Job(ctx, conversation.Appended{
		TenantID: f.system.Tenant, ConversationID: convID, ItemID: reply.ID, Seq: reply.Seq,
	}); err != nil {
		t.Fatal(err)
	}
	drainEvents(contactSub)

	editedReply, err := conversation.NewEditMessage(env.DB, reg, down).Handle(ctx, f.agent, convID, reply.ID, conversation.EditMessageBody{Text: "客服编辑后的回复"})
	if err != nil {
		t.Fatalf("客服编辑网页渠道消息失败：%v", err)
	}
	if editedReply.Content.Text != "客服编辑后的回复" || editedReply.Revision != 1 {
		t.Fatalf("客服编辑结果不对：%+v", editedReply)
	}
	select {
	case raw := <-contactSub.C():
		var ev push.Event
		if err := json.Unmarshal(raw.Data, &ev); err != nil || ev.ID != convID {
			t.Fatalf("访客收到的客服编辑推送不对：%s err=%v", string(raw.Data), err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("客服编辑消息后访客未收到实时推送")
	}

	stream := conversation.NewContactStream(env.DB, down.Media)
	tl, err := stream.Handle(ctx, visitorSub, f.widget.ID, "", "", 50)
	if err != nil || len(tl.Items) != 2 {
		t.Fatalf("访客时间线应有 2 条消息：%+v err=%v", tl, err)
	}
	if tl.Items[0].Text != "访客修改后的消息" || !tl.Items[0].CanEdit || !tl.Items[0].CanDelete {
		t.Fatalf("访客消息字段或能力位不对：%+v", tl.Items[0])
	}
	if tl.Items[1].Text != "客服编辑后的回复" || tl.Items[1].Revision != 1 || tl.Items[1].CanEdit || tl.Items[1].CanDelete {
		t.Fatalf("客服消息在访客视角字段不对：%+v", tl.Items[1])
	}

	// 3. 客服删除回复 + 访客删除自己消息，双方时间线均隐藏
	drainEvents(contactSub)
	if err := conversation.NewDeleteMessages(env.DB, reg, down).Handle(ctx, f.agent, convID, conversation.DeleteMessagesBody{
		ItemIDs: []string{reply.ID},
	}); err != nil {
		t.Fatalf("客服删除网页渠道消息失败：%v", err)
	}
	select {
	case <-contactSub.C():
	case <-time.After(2 * time.Second):
		t.Fatal("客服删除消息后访客未收到实时推送")
	}
	if err := conversation.NewDeleteMessagesByContact(env.DB, down).Handle(ctx, visitorSub, f.widget.ID, []string{sent.Item.ID}); err != nil {
		t.Fatalf("访客删除自己消息失败：%v", err)
	}
	tlAfter, err := stream.Handle(ctx, visitorSub, f.widget.ID, "", "", 50)
	if err != nil || len(tlAfter.Items) != 0 {
		t.Fatalf("双方删除后访客时间线应为空：%+v err=%v", tlAfter.Items, err)
	}
	memberTL, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, f.agent, convID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range memberTL {
		if it.Kind == conversation.Message {
			t.Fatalf("双方删除后客服时间线不应再包含已删除消息：%+v", memberTL)
		}
	}
}

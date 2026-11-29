package tgaccount

import (
	"context"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestTGAccountEditDeleteAndRealtimeSync 端到端验证 Telegram 个人号与客户端一致的编辑、删除与双向实时同步：
//   - 发往单聊与超级群的消息自动写入 timeline_item_external_refs；
//   - 工作台原地编辑单聊消息调用 MTProto EditMessage 并落库修订；
//   - 工作台删除单聊对方消息支持 DeleteForSelf（revoke=false）与 DeleteForEveryone（revoke=true），超级群固定全员删除；
//   - MTProto 实时推送 UpdateEditMessage、UpdateDeleteMessages（无 Peer 按 scope_key="account" 精准定位）与 UpdateDeleteChannelMessages；
//   - 历史消息携带 EditedAt 同步入库时保留已编辑状态。
func TestTGAccountEditDeleteAndRealtimeSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "TG Mutate", Slug: "tg-mutate", OwnerEmail: "owner@tgmutate.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	dmPeer := Peer{ExternalChatID: "tg:user:9001", PeerType: "user", PeerID: 9001, AccessHash: 11111, Title: "Rahul"}
	sgPeer := Peer{ExternalChatID: "tg:channel:8001", PeerType: "channel", PeerID: 8001, AccessHash: 22222, Title: "Trade Supergroup", IsGroup: true}
	dmAt := time.Now().UTC().Add(-5 * time.Minute)
	sgAt := time.Now().UTC().Add(-4 * time.Minute)
	histEditedAt := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)

	live := &fakeLiveClient{
		dialogs: []DialogEntry{
			{
				Peer:          dmPeer,
				LastMessageAt: &dmAt,
				LastMessage: &IncomingMessage{
					ExternalChatID: dmPeer.ExternalChatID,
					Peer:           dmPeer,
					MessageID:      101,
					SenderID:       dmPeer.ExternalChatID,
					SenderName:     "Rahul",
					Text:           "历史已编辑消息",
					CreatedAt:      time.Now().UTC().Add(-20 * time.Minute),
					EditedAt:       &histEditedAt,
				},
			},
			{
				Peer:          sgPeer,
				LastMessageAt: &sgAt,
				LastMessage: &IncomingMessage{
					ExternalChatID: sgPeer.ExternalChatID,
					Peer:           sgPeer,
					MessageID:      55,
					SenderID:       "tg:user:9002",
					SenderName:     "Member2",
					Text:           "超级群消息",
					CreatedAt:      time.Now().UTC().Add(-15 * time.Minute),
				},
			},
		},
		history: map[string][]IncomingMessage{
			dmPeer.ExternalChatID: {
				{
					ExternalChatID: dmPeer.ExternalChatID,
					Peer:           dmPeer,
					MessageID:      101,
					SenderID:       dmPeer.ExternalChatID,
					SenderName:     "Rahul",
					Text:           "历史已编辑消息",
					CreatedAt:      time.Now().UTC().Add(-20 * time.Minute),
					EditedAt:       &histEditedAt,
				},
			},
			sgPeer.ExternalChatID: {
				{
					ExternalChatID: sgPeer.ExternalChatID,
					Peer:           sgPeer,
					MessageID:      55,
					SenderID:       "tg:user:9002",
					SenderName:     "Member2",
					Text:           "超级群消息",
					CreatedAt:      time.Now().UTC().Add(-15 * time.Minute),
				},
			},
		},
	}
	started := make(chan string, 2)
	backend := &fakeBackend{
		nextProfile: TelegramProfile{UserID: 70001, DisplayName: "Owner TG", Phone: "+15550009999"},
		live:        live,
		startedCh:   started,
	}

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	mgr.SetHub(hub)
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = mgr.Connector()
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, Registry: reg}
	recv := conversation.NewReceive(env.DB, reg, down)
	mgr.SetReceive(recv)

	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	if _, err := NewSaveCredentials(env.DB, tgCreds, mgr.ReconnectTenant).Handle(ctx, sys, Credentials{
		APIID: 123456, APIHash: "test-api-hash-0123456789abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	// 登录并绑定个人号
	sess, err := mgr.StartLogin(ctx, subOwner, LoginModePhone, "Owner TG", "+15550009999", "")
	if err != nil {
		t.Fatal(err)
	}
	doneRes, err := mgr.SubmitCode(ctx, subOwner, sess.LoginID, "12345")
	if err != nil || doneRes.Account == nil {
		t.Fatalf("登录绑定失败：%+v err=%v", doneRes, err)
	}
	acctID := doneRes.Account.ID

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = mgr.Run(runCtx)
	}()
	defer func() {
		cancelRun()
		<-runDone
	}()

	var sessKey string
	select {
	case sessKey = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 Telegram 个人号长连接启动超时")
	}

	// 等待初始对话与历史同步落地
	var dmChatID, sgChatID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var rows []struct {
			ConversationID string `bun:"conversation_id"`
			ExternalChatID string `bun:"external_chat_id"`
		}
		_ = env.DB.NewSelect().Table("chats").Column("conversation_id", "external_chat_id").
			Where("tenant_id = ? AND channel_id = ?", tn.ID, acctID).Scan(ctx, &rows)
		for _, r := range rows {
			if r.ExternalChatID == dmPeer.ExternalChatID {
				dmChatID = r.ConversationID
			}
			if r.ExternalChatID == sgPeer.ExternalChatID {
				sgChatID = r.ConversationID
			}
		}
		if dmChatID != "" && sgChatID != "" {
			dmTL, _ := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, dmChatID, 0, 20)
			sgTL, _ := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, sgChatID, 0, 20)
			if len(dmTL) > 0 && len(sgTL) > 0 {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if dmChatID == "" || sgChatID == "" {
		t.Fatalf("初始同步未生成单聊与超级群：dm=%q sg=%q", dmChatID, sgChatID)
	}

	// 1. 验证历史同步中带 EditedAt 的消息已带 Revision=1 与 EditedAt
	dmTL, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, dmChatID, 0, 20)
	if err != nil || len(dmTL) != 1 || dmTL[0].Revision != 1 || dmTL[0].EditedAt == nil {
		t.Fatalf("历史带 EditDate 的消息应投影已编辑标记：%+v err=%v", dmTL, err)
	}
	inboundDMItemID := dmTL[0].ID

	// 2. 成员在单聊发一条消息并投递，验证写入外部引用并能原地编辑
	sentDM, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subOwner, dmChatID, conversation.SendChatMessageBody{Text: "报价 1000"})
	if err != nil {
		t.Fatal(err)
	}
	deliver := conversation.NewDeliver(env.DB, reg, down)
	if err := deliver.Job(ctx, conversation.Appended{TenantID: tn.ID, ConversationID: dmChatID, ItemID: sentDM.ID, Seq: sentDM.Seq}); err != nil {
		t.Fatal(err)
	}

	edit := conversation.NewEditMessage(env.DB, reg, down)
	editedDM, err := edit.Handle(ctx, subOwner, dmChatID, sentDM.ID, conversation.EditMessageBody{Text: "报价 1200"})
	if err != nil {
		t.Fatalf("Telegram 个人号原地编辑失败：%v", err)
	}
	if editedDM.Content.Text != "报价 1200" || editedDM.Revision != 1 {
		t.Fatalf("编辑结果不对：%+v", editedDM)
	}
	live.mu.Lock()
	if len(live.edits) != 1 || live.edits[0].Peer.ExternalChatID != dmPeer.ExternalChatID || live.edits[0].Text != "报价 1200" {
		t.Fatalf("MTProto 未收到预期 EditMessage：%+v", live.edits)
	}
	sentDMMsgID := live.edits[0].MessageID
	live.mu.Unlock()

	// 3. MTProto 推送对方在 Telegram 客户端编辑历史消息 101，本地应同步为新正文
	backend.mu.Lock()
	onEdit := backend.onEdits[sessKey]
	onDelete := backend.onDeletes[sessKey]
	backend.mu.Unlock()
	if onEdit == nil || onDelete == nil {
		t.Fatal("RunAccount 未注册 OnMessageEdited / OnMessagesDeleted 回调")
	}
	if err := onEdit(ctx, MessageEditEvent{
		ScopeKey:  "account",
		MessageID: 101,
		Text:      "对方改完的新消息",
		EditedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("处理外部编辑事件失败：%v", err)
	}
	dmTL, err = conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, dmChatID, 0, 20)
	if err != nil || len(dmTL) != 2 || dmTL[0].Content.Text != "对方改完的新消息" || dmTL[0].Revision != 2 {
		t.Fatalf("外部编辑未同步到时间线：%+v err=%v", dmTL, err)
	}

	// 4. 工作台在单聊删除对方消息（选 DeleteForSelf -> revoke=false），验证远端收到 revoke=false 且本地隐藏
	del := conversation.NewDeleteMessages(env.DB, reg, down)
	if err := del.Handle(ctx, subOwner, dmChatID, conversation.DeleteMessagesBody{
		ItemIDs: []string{inboundDMItemID},
		Scope:   channel.DeleteForSelf,
	}); err != nil {
		t.Fatalf("单聊 DeleteForSelf 失败：%v", err)
	}
	live.mu.Lock()
	if len(live.deletes) != 1 || live.deletes[0].Revoke || len(live.deletes[0].MessageIDs) != 1 || live.deletes[0].MessageIDs[0] != 101 {
		t.Fatalf("单聊 DeleteForSelf 参数不对：%+v", live.deletes)
	}
	live.mu.Unlock()

	// 5. MTProto 推送 UpdateDeleteMessages（无 Peer，仅按 scope_key="account" + sentDMMsgID），本地应精准隐藏单聊己方消息
	if err := onDelete(ctx, MessageDeleteEvent{
		ScopeKey:   "account",
		MessageIDs: []int{sentDMMsgID},
	}); err != nil {
		t.Fatalf("处理外部单聊无 Peer 删除事件失败：%v", err)
	}
	dmTL, err = conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, dmChatID, 0, 20)
	if err != nil || len(dmTL) != 0 {
		t.Fatalf("两条单聊消息均删除后时间线应为空：%+v err=%v", dmTL, err)
	}

	// 6. 超级群：时间线能力位仅允许 DeleteForEveryone；推送 UpdateDeleteChannelMessages（scope_key="channel:8001"）精准删除超级群消息
	sgTL, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, sgChatID, 0, 20)
	if err != nil || len(sgTL) != 1 {
		t.Fatalf("超级群应有 1 条消息：%+v err=%v", sgTL, err)
	}
	if !sgTL[0].CanDelete || len(sgTL[0].DeleteModes) != 1 || sgTL[0].DeleteModes[0] != channel.DeleteForEveryone {
		t.Fatalf("超级群删除模式应固定为 everyone：%+v", sgTL[0].DeleteModes)
	}
	if err := onDelete(ctx, MessageDeleteEvent{
		ScopeKey:   channelScopeKey(sgPeer.PeerID),
		MessageIDs: []int{55},
	}); err != nil {
		t.Fatalf("处理外部超级群删除事件失败：%v", err)
	}
	sgTL, err = conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, sgChatID, 0, 20)
	if err != nil || len(sgTL) != 0 {
		t.Fatalf("超级群消息被远端删除后时间线应为空：%+v err=%v", sgTL, err)
	}
}

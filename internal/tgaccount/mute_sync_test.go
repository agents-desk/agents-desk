package tgaccount

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
	"agents-desk/internal/tenant"
)

// TestParseMuteStateAndNotifyUpdate 验证 Telegram PeerNotifySettings 三态解析、全局默认合成与 UpdateNotifySettings 解析。
func TestParseMuteStateAndNotifyUpdate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	var empty tg.PeerNotifySettings
	if got := parseMuteState(empty, now); got != MuteDefault {
		t.Fatalf("空通知设置应返回 MuteDefault，实际 %q", got)
	}

	var silentTrue tg.PeerNotifySettings
	silentTrue.SetSilent(true)
	if got := parseMuteState(silentTrue, now); got != MuteMuted {
		t.Fatalf("Silent=true 应返回 MuteMuted，实际 %q", got)
	}

	var silentFalse tg.PeerNotifySettings
	silentFalse.SetSilent(false)
	if got := parseMuteState(silentFalse, now); got != MuteUnmuted {
		t.Fatalf("Silent=false 且无未来 mute_until 应返回 MuteUnmuted，实际 %q", got)
	}

	var silentFalseFutureUntil tg.PeerNotifySettings
	silentFalseFutureUntil.SetSilent(false)
	silentFalseFutureUntil.SetMuteUntil(int(now.Add(time.Hour).Unix()))
	if got := parseMuteState(silentFalseFutureUntil, now); got != MuteMuted {
		t.Fatalf("Silent=false 但 mute_until 处于未来应返回 MuteMuted，实际 %q", got)
	}

	var forever tg.PeerNotifySettings
	forever.SetMuteUntil(math.MaxInt32)
	if got := parseMuteState(forever, now); got != MuteMuted {
		t.Fatalf("MuteUntil=MaxInt32 应返回 MuteMuted，实际 %q", got)
	}

	var zeroUntil tg.PeerNotifySettings
	zeroUntil.SetMuteUntil(0)
	if got := parseMuteState(zeroUntil, now); got != MuteUnmuted {
		t.Fatalf("显式 MuteUntil=0 应返回 MuteUnmuted，实际 %q", got)
	}

	var expiredUntil tg.PeerNotifySettings
	expiredUntil.SetMuteUntil(int(now.Add(-time.Minute).Unix()))
	if got := parseMuteState(expiredUntil, now); got != MuteUnmuted {
		t.Fatalf("已过期的 MuteUntil 应返回 MuteUnmuted，实际 %q", got)
	}

	// 全局默认规则与单对话三态覆写合成
	defs := NotifyDefaults{UsersMuted: false, ChatsMuted: true}
	if defs.Resolve(false, MuteDefault) != false || defs.Resolve(false, MuteMuted) != true || defs.Resolve(false, MuteUnmuted) != false {
		t.Fatalf("单聊默认静音合成异常")
	}
	if defs.Resolve(true, MuteDefault) != true || defs.Resolve(true, MuteMuted) != true || defs.Resolve(true, MuteUnmuted) != false {
		t.Fatalf("群聊默认静音合成异常")
	}

	// UpdateNotifySettings 解析：单对话 / 全局私聊 / 全局群聊 / 广播频道忽略
	if upd, ok := parseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyPeer{Peer: &tg.PeerUser{UserID: 2001}},
		NotifySettings: forever,
	}, now); !ok || upd.Scope != NotifyScopePeer || upd.ExternalChatID != "tg:user:2001" || upd.IsGroup || upd.State != MuteMuted {
		t.Fatalf("单聊 NotifyPeer 解析异常：ok=%v upd=%+v", ok, upd)
	}
	if upd, ok := parseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyPeer{Peer: &tg.PeerChannel{ChannelID: 9001}},
		NotifySettings: zeroUntil,
	}, now); !ok || upd.Scope != NotifyScopePeer || upd.ExternalChatID != "tg:channel:9001" || !upd.IsGroup || upd.State != MuteUnmuted {
		t.Fatalf("超级群 NotifyPeer 解析异常：ok=%v upd=%+v", ok, upd)
	}
	if upd, ok := parseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyUsers{},
		NotifySettings: forever,
	}, now); !ok || upd.Scope != NotifyScopeUsers || upd.State != MuteMuted {
		t.Fatalf("全局私聊 NotifyUsers 解析异常：ok=%v upd=%+v", ok, upd)
	}
	if upd, ok := parseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyChats{},
		NotifySettings: zeroUntil,
	}, now); !ok || upd.Scope != NotifyScopeChats || upd.State != MuteUnmuted {
		t.Fatalf("全局群聊 NotifyChats 解析异常：ok=%v upd=%+v", ok, upd)
	}
	if _, ok := parseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyBroadcasts{},
		NotifySettings: forever,
	}, now); ok {
		t.Fatal("单向广播频道全局设置 NotifyBroadcasts 应被忽略")
	}
}

// TestTelegramMuteBidirectionalSync 端到端验证 Telegram 个人号与工作区的双向静音免打扰同步：
// 1. 连接就绪按全局默认与三态覆写初始化静音；
// 2. 协作者静音互不干扰且不写回号主 Telegram；
// 3. 官方客户端单对话与全局默认实时变更自动同步并防重复推送；
// 4. 工作区切换静音同步写回 Telegram（含失败保护与 PEER_ID_INVALID 自动刷新 access_hash 重试）；
// 5. 全新外部对话首条消息按 Telegram 静音规则初始化，避免误触发未读红标与提醒；
// 6. 停用个人号后历史会话仍可本地静音而不触发远端同步。
func TestTelegramMuteBidirectionalSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "MuteSyncCorp", Slug: "tg-mute-sync", OwnerEmail: "owner@tg-mute.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerSub := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	collab, err := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files).Handle(ctx, ownerSub, member.AddParams{
		Email: "collab@tg-mute.test", Name: "Collab", RoleID: agentRole.ID, Password: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	collabSub := identity.Subject{Type: member.Type, ID: collab.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}

	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	if _, err := NewSaveCredentials(env.DB, tgCreds, nil).Handle(ctx, ownerSub, Credentials{APIID: 30001, APIHash: "mute-hash"}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	peerAlice := Peer{ExternalChatID: "tg:user:2001", PeerType: "user", PeerID: 2001, AccessHash: 1111, Title: "Alice", Username: "alice"}
	peerBob := Peer{ExternalChatID: "tg:user:2002", PeerType: "user", PeerID: 2002, AccessHash: 2222, Title: "Bob", Username: "bob"}
	peerGroupA := Peer{ExternalChatID: "tg:channel:9001", PeerType: "channel", PeerID: 9001, AccessHash: 3333, Title: "默认静音群", IsGroup: true}
	peerGroupB := Peer{ExternalChatID: "tg:channel:9002", PeerType: "channel", PeerID: 9002, AccessHash: 4444, Title: "重点提醒群", IsGroup: true}

	live := &fakeLiveClient{
		notifyDefaults: NotifyDefaults{UsersMuted: false, ChatsMuted: true},
		dialogs: []DialogEntry{
			{Peer: peerAlice, LastMessageAt: &now, NotifyMute: MuteDefault},
			{Peer: peerBob, LastMessageAt: &now, NotifyMute: MuteMuted},
			{Peer: peerGroupA, LastMessageAt: &now, NotifyMute: MuteDefault},
			{Peer: peerGroupB, LastMessageAt: &now, NotifyMute: MuteUnmuted},
		},
		peerMutes: map[string]MuteState{},
	}
	backend := &fakeBackend{
		nextProfile: TelegramProfile{UserID: 9901, Username: "boss", DisplayName: "Boss", Phone: "+8613800009901"},
		live:        live,
		startedCh:   make(chan string, 2),
	}

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })

	// 订阅号主个人推送频道以验证推送与防重复回环
	ownerPushCh := make(chan push.Event, 32)
	pushSub := hub.Subscribe(push.Channel(tn.ID, tn.OwnerID))
	defer pushSub.Close()
	go func() {
		for msg := range pushSub.C() {
			var ev push.Event
			if json.Unmarshal(msg.Data, &ev) == nil {
				select {
				case ownerPushCh <- ev:
				default:
				}
			}
		}
	}()

	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	mgr.SetHub(hub)
	down := conversation.Downstream{
		Hub:           hub,
		Roles:         env.Roles,
		HistoryLoader: mgr,
		MuteSyncer:    mgr,
	}
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = mgr.Connector()
	mgr.SetReceive(conversation.NewReceive(env.DB, reg, down))

	// 登录并绑定个人号
	sess, err := mgr.StartLogin(ctx, ownerSub, LoginModePhone, "商务主号", "+8613800009901", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := mgr.SubmitCode(ctx, ownerSub, sess.LoginID, "12345")
	if err != nil || done.Account == nil {
		t.Fatalf("登录失败：%+v err=%v", done, err)
	}
	acctID := done.Account.ID

	// 启动长连接，等待初始全量同步与静音状态落库
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = mgr.Run(runCtx)
	}()

	var sessKey string
	select {
	case sessKey = <-backend.startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("长连接未在超时内就绪")
	}

	convByExt := func(extID string) string {
		var id string
		_ = env.DB.NewSelect().Table("chats").Column("conversation_id").
			Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", tn.ID, acctID, extID).
			Scan(ctx, &id)
		return id
	}
	isMuted := func(memberID, convID string) bool {
		ok, err := env.DB.NewSelect().Table("conversation_mutes").
			Where("tenant_id = ? AND member_id = ? AND conversation_id = ?", tn.ID, memberID, convID).
			Exists(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	peerNotifyMute := func(extID string) string {
		var v string
		if err := env.DB.NewRaw(`SELECT COALESCE(peer_meta->>'notify_mute', '') FROM chats WHERE tenant_id = ? AND channel_id = ? AND external_chat_id = ?`,
			tn.ID, acctID, extID).Scan(ctx, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	drainPush := func() {
		for {
			select {
			case <-ownerPushCh:
			default:
				return
			}
		}
	}

	waitUntil(t, 3*time.Second, func() bool {
		return convByExt(peerAlice.ExternalChatID) != "" &&
			convByExt(peerBob.ExternalChatID) != "" &&
			convByExt(peerGroupA.ExternalChatID) != "" &&
			convByExt(peerGroupB.ExternalChatID) != "" &&
			isMuted(tn.OwnerID, convByExt(peerBob.ExternalChatID)) &&
			isMuted(tn.OwnerID, convByExt(peerGroupA.ExternalChatID))
	})

	aliceID := convByExt(peerAlice.ExternalChatID)
	bobID := convByExt(peerBob.ExternalChatID)
	groupAID := convByExt(peerGroupA.ExternalChatID)
	groupBID := convByExt(peerGroupB.ExternalChatID)

	// 1. 校验初始同步的 4 个对话静音结果与 notify_mute 元数据
	if isMuted(tn.OwnerID, aliceID) {
		t.Fatal("Alice（单聊默认）不应静音")
	}
	if !isMuted(tn.OwnerID, bobID) {
		t.Fatal("Bob（单聊单独静音）应已静音")
	}
	if !isMuted(tn.OwnerID, groupAID) {
		t.Fatal("GroupA（群聊继承全局默认静音）应已静音")
	}
	if isMuted(tn.OwnerID, groupBID) {
		t.Fatal("GroupB（群聊显式取消静音）不应静音")
	}
	if peerNotifyMute(peerGroupA.ExternalChatID) != string(MuteDefault) || peerNotifyMute(peerGroupB.ExternalChatID) != string(MuteUnmuted) {
		t.Fatalf("chats.peer_meta.notify_mute 初始化异常：A=%q B=%q", peerNotifyMute(peerGroupA.ExternalChatID), peerNotifyMute(peerGroupB.ExternalChatID))
	}

	// 2. 拉入协作者到 GroupA：协作者默认不静音，且协作者操作静音不写回号主 Telegram
	if _, err := conversation.NewAddChatParticipants(env.DB, down).Handle(ctx, ownerSub, groupAID, []string{collab.ID}); err != nil {
		t.Fatal(err)
	}
	if isMuted(collab.ID, groupAID) {
		t.Fatal("协作者不应被号主 Telegram 静音状态自动静音")
	}
	setMute := conversation.NewSetMute(env.DB, down)
	if err := setMute.Handle(ctx, collabSub, groupAID, true); err != nil {
		t.Fatalf("协作者本地静音失败：%v", err)
	}
	if !isMuted(collab.ID, groupAID) {
		t.Fatal("协作者本地静音未落库")
	}
	live.mu.Lock()
	collabRemoteCalls := len(live.muteCalls)
	live.mu.Unlock()
	if collabRemoteCalls != 0 {
		t.Fatalf("协作者操作静音不应写回号主 Telegram，实际调用 %d 次", collabRemoteCalls)
	}

	// 3. 实时入站单对话变更（Telegram 静音 Alice）+ 幂等防重复推送
	drainPush()
	backend.mu.Lock()
	onNotify := backend.onNotifies[sessKey]
	onMessage := backend.onMessages[sessKey]
	backend.mu.Unlock()

	if err := onNotify(ctx, NotifyUpdate{Scope: NotifyScopePeer, ExternalChatID: peerAlice.ExternalChatID, State: MuteMuted}); err != nil {
		t.Fatalf("处理单对话静音更新失败：%v", err)
	}
	if !isMuted(tn.OwnerID, aliceID) || peerNotifyMute(peerAlice.ExternalChatID) != string(MuteMuted) {
		t.Fatal("Telegram 实时静音 Alice 未同步到本地")
	}
	select {
	case ev := <-ownerPushCh:
		if ev.Type != push.Read || ev.ID != aliceID {
			t.Fatalf("期望收到 aliceID 的 read 推送，实际 %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("静音同步变更后未收到前端刷新推送")
	}
	// 重复收到相同静音状态不应再次触发推送
	if err := onNotify(ctx, NotifyUpdate{Scope: NotifyScopePeer, ExternalChatID: peerAlice.ExternalChatID, State: MuteMuted}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-ownerPushCh:
		t.Fatalf("重复相同静音状态不应触发重复推送，实际收到 %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}

	// 4. 实时入站全局群聊默认变更：关闭全局群静音 → GroupA 自动解除静音，单独覆写的 GroupB 不受影响
	if err := setMute.Handle(ctx, ownerSub, groupBID, true); err != nil {
		t.Fatalf("号主静音 GroupB 失败：%v", err)
	}
	if !isMuted(tn.OwnerID, groupBID) || peerNotifyMute(peerGroupB.ExternalChatID) != string(MuteMuted) {
		t.Fatal("号主静音 GroupB 未同步本地与 notify_mute")
	}
	drainPush()
	if err := onNotify(ctx, NotifyUpdate{Scope: NotifyScopeChats, State: MuteUnmuted}); err != nil {
		t.Fatalf("处理全局群聊默认关闭失败：%v", err)
	}
	if isMuted(tn.OwnerID, groupAID) {
		t.Fatal("全局群聊默认解除静音后，继承默认的 GroupA 应自动解除静音")
	}
	if !isMuted(tn.OwnerID, groupBID) {
		t.Fatal("单独显式静音的 GroupB 不应受全局群聊默认变更覆盖")
	}
	select {
	case ev := <-ownerPushCh:
		if ev.Type != push.Read {
			t.Fatalf("全局群静音变更应推送 read 事件，实际 %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("全局群静音变更未推送前端刷新")
	}

	// 5. 出站双向写回：号主取消静音 Alice，验证写回 Telegram；模拟远端失败验证不污染本地；模拟 PEER_ID_INVALID 自动刷新 access_hash 重试
	if err := setMute.Handle(ctx, ownerSub, aliceID, false); err != nil {
		t.Fatalf("号主取消静音 Alice 失败：%v", err)
	}
	if isMuted(tn.OwnerID, aliceID) || peerNotifyMute(peerAlice.ExternalChatID) != string(MuteUnmuted) {
		t.Fatal("取消静音 Alice 本地状态或 notify_mute 不正确")
	}
	live.mu.Lock()
	lastCall := live.muteCalls[len(live.muteCalls)-1]
	live.mu.Unlock()
	if lastCall.Peer.ExternalChatID != peerAlice.ExternalChatID || lastCall.Muted != false {
		t.Fatalf("写回 Telegram 参数异常：%+v", lastCall)
	}

	// 模拟远端失败：应向上返回错误且不改本地静音状态
	live.mu.Lock()
	live.muteErr = ErrNotConnected.New()
	live.mu.Unlock()
	if err := setMute.Handle(ctx, ownerSub, aliceID, true); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("远端失败时应返回 ErrNotConnected，实际 %v", err)
	}
	if isMuted(tn.OwnerID, aliceID) {
		t.Fatal("远端写回失败后不应污染本地静音状态")
	}

	// 模拟 access_hash 失效触发 PEER_ID_INVALID，验证自动刷新 dialogs 后重试成功
	live.mu.Lock()
	live.muteErr = nil
	live.expectedHashes = map[string]AccessHash{peerAlice.ExternalChatID: 7777}
	live.dialogs[0].Peer.AccessHash = 7777
	live.mu.Unlock()
	if err := setMute.Handle(ctx, ownerSub, aliceID, true); err != nil {
		t.Fatalf("PEER_ID_INVALID 自动刷新 access_hash 重试应成功，实际 %v", err)
	}
	if !isMuted(tn.OwnerID, aliceID) {
		t.Fatal("自动刷新重试成功后 Alice 应已静音")
	}

	// 6. 全新外部对话首条实时消息：重新打开全局群静音，新群 GroupC 首次来消息应立即静音且不计未读红标、不触发提醒 alert
	if err := onNotify(ctx, NotifyUpdate{Scope: NotifyScopeChats, State: MuteMuted}); err != nil {
		t.Fatal(err)
	}
	drainPush()
	peerGroupC := Peer{ExternalChatID: "tg:channel:9003", PeerType: "channel", PeerID: 9003, AccessHash: 5555, Title: "全新静音群", IsGroup: true}
	if err := onMessage(ctx, IncomingMessage{
		ExternalChatID: peerGroupC.ExternalChatID,
		Peer:           peerGroupC,
		MessageID:      1,
		SenderID:       "tg:user:5001",
		SenderName:     "群成员",
		Text:           "大家好",
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatalf("新群首条消息入站失败：%v", err)
	}
	groupCID := convByExt(peerGroupC.ExternalChatID)
	if groupCID == "" || !isMuted(tn.OwnerID, groupCID) {
		t.Fatalf("全局群静音下新群首条消息应立刻静音：convID=%q muted=%v", groupCID, isMuted(tn.OwnerID, groupCID))
	}
	inbox, err := conversation.NewGetInbox(env.DB).Handle(ctx, ownerSub)
	if err != nil {
		t.Fatal(err)
	}
	if inbox.Unread != 0 {
		t.Fatalf("新静音群的普通消息不应计入未读红标，实际 inbox.Unread=%d", inbox.Unread)
	}
	select {
	case ev := <-ownerPushCh:
		if ev.Alert != "" {
			t.Fatalf("新静音群的首条消息不应触发声音/桌面提醒 alert：%+v", ev.Alert)
		}
	case <-time.After(200 * time.Millisecond):
	}

	// 7. 停用个人号后仍可本地切换静音，不再调用远端 Telegram
	if _, err := mgr.UpdateAccount(ctx, ownerSub, acctID, UpdateAccountParams{Name: "商务主号", Enabled: false}); err != nil {
		t.Fatal(err)
	}
	live.mu.Lock()
	beforeDisabled := len(live.muteCalls)
	live.mu.Unlock()
	if err := setMute.Handle(ctx, ownerSub, aliceID, false); err != nil {
		t.Fatalf("停用个人号后历史会话本地取消静音失败：%v", err)
	}
	live.mu.Lock()
	afterDisabled := len(live.muteCalls)
	live.mu.Unlock()
	if isMuted(tn.OwnerID, aliceID) || afterDisabled != beforeDisabled {
		t.Fatalf("停用个人号后应仅修改本地静音状态且不调用远端：muted=%v calls=%d->%d", isMuted(tn.OwnerID, aliceID), beforeDisabled, afterDisabled)
	}

	cancelRun()
	<-runDone
}

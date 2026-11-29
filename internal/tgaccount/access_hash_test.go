package tgaccount

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

func TestAccessHashJSONAndPeerMetaRoundTrip(t *testing.T) {
	t.Parallel()

	const (
		posHash AccessHash = 8543210987654321987
		negHash AccessHash = -7123456789012345678
	)

	// 1. 超过 53 位浮点精度的正负 64 位 access_hash 应序列化为 JSON 字符串并完整还原
	peer := Peer{
		ExternalChatID: "tg:user:5964496917",
		PeerType:       "user",
		PeerID:         5964496917,
		AccessHash:     posHash,
		Title:          "Rahul",
	}
	raw, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"access_hash":"8543210987654321987"`) {
		t.Fatalf("access_hash 应编码为 JSON 字符串，实际 %s", string(raw))
	}
	var decoded Peer
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.AccessHash != posHash {
		t.Fatalf("正 64 位 access_hash 还原失真：got=%d want=%d", decoded.AccessHash, posHash)
	}

	// 2. 经 Peer.toMetaMap() 与 peerFromMeta() 往返后，正负 64 位 access_hash 保持完整精度
	groupPeer := Peer{ExternalChatID: "tg:channel:3001", PeerType: "channel", PeerID: 3001, AccessHash: negHash, Title: "Group", IsGroup: true}
	p1, ok1 := peerFromMeta(peer.ExternalChatID, peer.toMetaMap())
	p2, ok2 := peerFromMeta(groupPeer.ExternalChatID, groupPeer.toMetaMap())
	if !ok1 || p1.AccessHash != posHash || !ok2 || p2.AccessHash != negHash {
		t.Fatalf("peer_meta 往返后 access_hash 不一致：p1=%+v p2=%+v", p1, p2)
	}

	// 3. 兼容存量 JSON 数字与失真的科学计数法浮点数
	var legacyInt AccessHash
	if err := json.Unmarshal([]byte(`1234567890`), &legacyInt); err != nil || legacyInt != 1234567890 {
		t.Fatalf("整数 JSON 应可解析：val=%d err=%v", legacyInt, err)
	}
	var legacyFloat AccessHash
	if err := json.Unmarshal([]byte(`5.43210987654321e+18`), &legacyFloat); err != nil || legacyFloat != 0 {
		t.Fatalf("失真的科学计数法数值应归零以便触发刷新：val=%d err=%v", legacyFloat, err)
	}
	var bad AccessHash
	if err := json.Unmarshal([]byte(`"not-a-number"`), &bad); err == nil {
		t.Fatal("非法 access_hash 字符串应返回错误")
	}

	// 4. 跨实例 NATS RPC 编解码保留 PEER_ID_INVALID 的 tgerr 语义与永久失败标记
	peerInvalid := wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram send message")
	decodedErr := decodeRPCError(encodeRPCError(peerInvalid))
	if !tgerr.Is(decodedErr, "PEER_ID_INVALID") || !queue.IsPermanent(decodedErr) {
		t.Fatalf("RPC 往返应保留 PEER_ID_INVALID 与永久失败标记：%v", decodedErr)
	}
}

func TestPeerAccessHashPrecisionAndSelfHeal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "HashTenant", Slug: "tg-hash", OwnerEmail: "owner@tg-hash.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sub := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	if _, err := NewSaveCredentials(env.DB, tgCreds, nil).Handle(ctx, sub, Credentials{APIID: 30001, APIHash: "hash-secret"}); err != nil {
		t.Fatal(err)
	}

	const (
		userHash  AccessHash = 8543210987654321987
		groupHash AccessHash = -7123456789012345678
	)
	userPeer := Peer{
		ExternalChatID: "tg:user:5964496917",
		PeerType:       "user",
		PeerID:         5964496917,
		AccessHash:     userHash,
		Title:          "Rahul",
	}
	groupPeer := Peer{
		ExternalChatID: "tg:channel:3001",
		PeerType:       "channel",
		PeerID:         3001,
		AccessHash:     groupHash,
		Title:          "Trade Desk",
		IsGroup:        true,
	}
	unrecoverablePeer := Peer{
		ExternalChatID: "tg:user:9999999999",
		PeerType:       "user",
		PeerID:         9999999999,
		AccessHash:     111,
		Title:          "Gone",
	}

	live := &fakeLiveClient{
		dialogs: []DialogEntry{{Peer: userPeer}, {Peer: groupPeer}},
		history: map[string][]IncomingMessage{
			groupPeer.ExternalChatID: {{
				ExternalChatID: groupPeer.ExternalChatID,
				Peer:           groupPeer,
				MessageID:      42,
				SenderID:       "tg:user:1001",
				SenderName:     "Alice",
				Text:           "backfill after refresh",
				CreatedAt:      time.Now().UTC(),
			}},
		},
		expectedHashes: map[string]AccessHash{
			userPeer.ExternalChatID:          userHash,
			groupPeer.ExternalChatID:         groupHash,
			unrecoverablePeer.ExternalChatID: 222,
		},
	}
	backend := &fakeBackend{
		nextProfile: TelegramProfile{UserID: 10086, Username: "desk", DisplayName: "Desk", Phone: "+8613800001111"},
		live:        live,
	}

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, Media: conversation.Media{Files: env.Files}, HistoryLoader: mgr}
	receive := conversation.NewReceive(env.DB, channel.Registry{channel.TelegramAccount: mgr.Connector()}, down)
	mgr.SetReceive(receive)

	sess, err := mgr.StartLogin(ctx, sub, LoginModePhone, "商务号", "+8613800001111", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := mgr.SubmitCode(ctx, sub, sess.LoginID, "12345")
	if err != nil || done.Account == nil {
		t.Fatalf("登录失败：%+v err=%v", done, err)
	}
	acctID := done.Account.ID

	// 1. 通过 EnsureExternalChat 将对端元数据（含超 53 位正负 access_hash）写入 chats.peer_meta
	for _, p := range []Peer{userPeer, groupPeer, unrecoverablePeer} {
		if _, _, err := receive.EnsureExternalChat(ctx, sys, conversation.EnsureExternalChatParams{
			ChannelID:      acctID,
			From:           p.ExternalChatID,
			FromName:       p.Title,
			ExternalChatID: p.ExternalChatID,
			IsGroup:        p.IsGroup,
			ChatTitle:      p.Title,
			PeerMeta:       p.toMetaMap(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	chModel, err := channel.Find(ctx, env.DB, tn.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chModel,
		ExternalTo: userPeer.ExternalChatID,
		ItemID:     "item-exact-hash",
		Text:       "exact hash message",
	}); err != nil || !res.Delivered {
		t.Fatalf("精确 access_hash 发送失败：res=%+v err=%v", res, err)
	}

	// 2. 模拟存量损坏数据：将 chats.peer_meta 改写为被浮点截断/归零的 access_hash
	if _, err := env.DB.NewRaw(`UPDATE chats
		SET peer_meta = '{"peer_type":"user","peer_id":5964496917,"access_hash":8543210987654322000,"title":"Rahul","is_group":false}'::jsonb
		WHERE tenant_id = ? AND channel_id = ? AND external_chat_id = ?`,
		tn.ID, acctID, userPeer.ExternalChatID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.NewRaw(`UPDATE chats
		SET peer_meta = '{"peer_type":"channel","peer_id":3001,"access_hash":-7.123456789012346e+18,"title":"Trade Desk","is_group":true}'::jsonb
		WHERE tenant_id = ? AND channel_id = ? AND external_chat_id = ?`,
		tn.ID, acctID, groupPeer.ExternalChatID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	// 发送命中 PEER_ID_INVALID 后应自动刷新 access_hash、写回 chats.peer_meta 并重试成功
	if res, err := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chModel,
		ExternalTo: userPeer.ExternalChatID,
		ItemID:     "item-self-heal",
		Text:       "healed message",
	}); err != nil || !res.Delivered {
		t.Fatalf("PEER_ID_INVALID 自愈发送失败：res=%+v err=%v", res, err)
	}

	// 向上加载历史遇到失真 access_hash 应自动刷新并成功拉取
	groupChat := new(conversation.ChatMeta)
	if err := env.DB.NewSelect().Model(groupChat).
		Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", tn.ID, acctID, groupPeer.ExternalChatID).
		Scan(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.LoadOlderHistory(ctx, chModel, groupChat, "", 10)
	if err != nil || res.Imported != 1 || !res.Exhausted {
		t.Fatalf("向上加载历史自愈失败：res=%+v err=%v", res, err)
	}

	// 刷新后的两个精确 access_hash 应已持久化写回 chats.peer_meta
	healedUser, err := mgr.lookupChatPeer(ctx, tn.ID, acctID, userPeer.ExternalChatID)
	if err != nil || healedUser.AccessHash != userHash {
		t.Fatalf("自愈后 user peer_meta 未更新为精确值：%+v err=%v", healedUser, err)
	}
	healedGroup, err := mgr.lookupChatPeer(ctx, tn.ID, acctID, groupPeer.ExternalChatID)
	if err != nil || healedGroup.AccessHash != groupHash {
		t.Fatalf("自愈后 group peer_meta 未更新为精确值：%+v err=%v", healedGroup, err)
	}

	// 3. 无法在对话框列表中找到新 access_hash 的对端应原样返回 PEER_ID_INVALID 永久失败
	_, sendErr := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chModel,
		ExternalTo: unrecoverablePeer.ExternalChatID,
		ItemID:     "item-unrecoverable",
		Text:       "should fail permanently",
	})
	if !tgerr.Is(sendErr, "PEER_ID_INVALID") || !queue.IsPermanent(sendErr) {
		t.Fatalf("无法自愈的对端应返回 PEER_ID_INVALID 永久错误，实际 %v", sendErr)
	}
}

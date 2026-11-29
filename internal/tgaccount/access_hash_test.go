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

func TestAccessHashJSONAndSettingsRoundTrip(t *testing.T) {
	t.Parallel()

	const (
		posHash AccessHash = 8543210987654321987
		negHash AccessHash = -7123456789012345678
	)

	// 1. 超过 53 位浮点精度的正负 64 位 access_hash 应序列化为 JSON 字符串并完整还原
	peer := SyncedPeer{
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
	var decoded SyncedPeer
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.AccessHash != posHash {
		t.Fatalf("正 64 位 access_hash 还原失真：got=%d want=%d", decoded.AccessHash, posHash)
	}

	// 2. 经 Settings.toMap() 与 settingsOf() 往返后，正负 64 位 access_hash 保持完整精度
	cfg := Settings{
		Status: StatusConnected,
		SyncedPeers: []SyncedPeer{
			peer,
			{ExternalChatID: "tg:channel:3001", PeerType: "channel", PeerID: 3001, AccessHash: negHash, Title: "Group", IsGroup: true},
			{ExternalChatID: "tg:chat:4001", PeerType: "chat", PeerID: 4001, Title: "Legacy Chat", IsGroup: true},
		},
	}
	sm, err := cfg.toMap()
	if err != nil {
		t.Fatal(err)
	}
	back, err := settingsOf(&channel.Channel{Settings: sm})
	if err != nil {
		t.Fatal(err)
	}
	if len(back.SyncedPeers) != 3 || back.SyncedPeers[0].AccessHash != posHash || back.SyncedPeers[1].AccessHash != negHash || back.SyncedPeers[2].AccessHash != 0 {
		t.Fatalf("Settings 往返后 access_hash 不一致：%+v", back.SyncedPeers)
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
	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	if _, err := NewSaveCredentials(env.DB, tgCreds, nil).Handle(ctx, sub, Credentials{APIID: 30001, APIHash: "hash-secret"}); err != nil {
		t.Fatal(err)
	}

	const (
		userHash  AccessHash = 8543210987654321987
		groupHash AccessHash = -7123456789012345678
	)
	userPeer := SyncedPeer{
		ExternalChatID: "tg:user:5964496917",
		PeerType:       "user",
		PeerID:         5964496917,
		AccessHash:     userHash,
		Title:          "Rahul",
	}
	groupPeer := SyncedPeer{
		ExternalChatID: "tg:channel:3001",
		PeerType:       "channel",
		PeerID:         3001,
		AccessHash:     groupHash,
		Title:          "Trade Desk",
		IsGroup:        true,
	}
	unrecoverablePeer := SyncedPeer{
		ExternalChatID: "tg:user:9999999999",
		PeerType:       "user",
		PeerID:         9999999999,
		AccessHash:     111,
		Title:          "Gone",
	}

	live := &fakeLiveClient{
		dialogs: []DialogDTO{{SyncedPeer: userPeer}, {SyncedPeer: groupPeer}},
		history: map[string][]IncomingMessage{
			groupPeer.ExternalChatID: {{
				ExternalChatID: groupPeer.ExternalChatID,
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
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, Media: conversation.Media{Files: env.Files}}

	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	mgr.SetReceive(conversation.NewReceive(env.DB, channel.Registry{channel.TelegramAccount: mgr.Connector()}, down))

	sess, err := mgr.StartLogin(ctx, sub, LoginModePhone, "商务号", "+8613800001111", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := mgr.SubmitCode(ctx, sub, sess.LoginID, "12345")
	if err != nil || done.Account == nil {
		t.Fatalf("登录失败：%+v err=%v", done, err)
	}
	acctID := done.Account.ID

	// 1. 正常保存超 53 位正负 access_hash，读库与发送全程无精度丢失
	if _, err := mgr.UpdateSyncedPeers(ctx, sub, acctID, []SyncedPeer{userPeer, groupPeer, unrecoverablePeer}, 0); err != nil {
		t.Fatal(err)
	}
	acct, err := mgr.GetAccount(ctx, sub, acctID)
	if err != nil {
		t.Fatal(err)
	}
	if acct.SyncedPeers[0].AccessHash != userHash || acct.SyncedPeers[1].AccessHash != groupHash {
		t.Fatalf("数据库往返后 64 位 access_hash 精度丢失：%+v", acct.SyncedPeers)
	}
	chModel, err := channel.Find(ctx, env.DB, tn.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chModel,
		ExternalTo: userPeer.ExternalChatID,
		ItemID:     "item-exact-hash",
		Text:       "exact hash message",
	}); err != nil || !ok {
		t.Fatalf("精确 access_hash 发送失败：ok=%v err=%v", ok, err)
	}

	// 2. 模拟线上旧数据：数据库 JSONB 中存着被浮点截断的数字 access_hash
	if _, err := env.DB.NewRaw(`UPDATE channels
		SET settings = jsonb_set(
			settings,
			'{synced_peers}',
			'[{"external_chat_id":"tg:user:5964496917","peer_type":"user","peer_id":5964496917,"access_hash":8543210987654322000,"title":"Rahul","is_group":false},{"external_chat_id":"tg:channel:3001","peer_type":"channel","peer_id":3001,"access_hash":-7.123456789012346e+18,"title":"Trade Desk","is_group":true},{"external_chat_id":"tg:user:9999999999","peer_type":"user","peer_id":9999999999,"access_hash":111,"title":"Gone","is_group":false}]'::jsonb
		)
		WHERE id = ? AND tenant_id = ?`, acctID, tn.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	// 发送命中 PEER_ID_INVALID 后应自动刷新 access_hash、写回数据库并重试成功
	chCorrupted, err := channel.Find(ctx, env.DB, tn.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chCorrupted,
		ExternalTo: userPeer.ExternalChatID,
		ItemID:     "item-self-heal",
		Text:       "healed message",
	}); err != nil || !ok {
		t.Fatalf("PEER_ID_INVALID 自愈发送失败：ok=%v err=%v", ok, err)
	}

	// 历史回填遇到科学计数法归零的旧 access_hash 应自动刷新并成功拉取
	imported, err := mgr.BackfillPeer(ctx, sub, acctID, groupPeer.ExternalChatID, 10)
	if err != nil || imported != 1 {
		t.Fatalf("历史回填自愈失败：imported=%d err=%v", imported, err)
	}

	// 刷新后的两个精确 access_hash 应已持久化为字符串写回数据库
	healed, err := mgr.GetAccount(ctx, sub, acctID)
	if err != nil {
		t.Fatal(err)
	}
	if healed.SyncedPeers[0].AccessHash != userHash || healed.SyncedPeers[1].AccessHash != groupHash {
		t.Fatalf("自愈后数据库中的 access_hash 未更新为精确值：%+v", healed.SyncedPeers)
	}

	// 3. 无法在对话框列表中找到新 access_hash 的对端应原样返回 PEER_ID_INVALID 永久失败
	chLatest, err := channel.Find(ctx, env.DB, tn.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	_, _, sendErr := mgr.Connector().Send(ctx, channel.Outgoing{
		Channel:    chLatest,
		ExternalTo: unrecoverablePeer.ExternalChatID,
		ItemID:     "item-unrecoverable",
		Text:       "should fail permanently",
	})
	if !tgerr.Is(sendErr, "PEER_ID_INVALID") || !queue.IsPermanent(sendErr) {
		t.Fatalf("无法自愈的对端应返回 PEER_ID_INVALID 永久错误，实际 %v", sendErr)
	}
}

package tgaccount

import (
	"errors"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

func TestParseGroupBotCommands(t *testing.T) {
	t.Parallel()

	// 普通群 ChatFull：多个机器人、带前导斜杠与空白命令过滤、缺失 User 资料回退
	chatFull := &tg.MessagesChatFull{
		FullChat: &tg.ChatFull{
			BotInfo: []tg.BotInfo{
				{
					UserID: 1001,
					Commands: []tg.BotCommand{
						{Command: "/start", Description: "开始使用"},
						{Command: "   ", Description: "应被跳过"},
						{Command: "balance", Description: "查询账户余额"},
					},
				},
				{
					UserID: 1002,
					Commands: []tg.BotCommand{
						{Command: "help", Description: "查看帮助"},
					},
				},
				{
					UserID:   1003,
					Commands: nil,
				},
			},
		},
		Users: []tg.UserClass{
			&tg.User{ID: 1001, FirstName: "Order", LastName: "Bot", Username: "order_bot", Bot: true},
		},
	}

	got := parseGroupBotCommands(chatFull)
	if len(got) != 3 {
		t.Fatalf("应解析出 3 条命令，实际 %d：%+v", len(got), got)
	}
	if got[0].Command != "start" || got[0].BotUsername != "order_bot" || got[0].BotName != "Order Bot" || got[0].BotID != "tg:user:1001" {
		t.Fatalf("第 1 条命令解析异常：%+v", got[0])
	}
	if got[1].Command != "balance" || got[1].Description != "查询账户余额" {
		t.Fatalf("第 2 条命令解析异常：%+v", got[1])
	}
	if got[2].Command != "help" || got[2].BotName != "Bot" || got[2].BotUsername != "" || got[2].BotID != "tg:user:1002" {
		t.Fatalf("缺失 User 信息时应回退 Bot 名称：%+v", got[2])
	}

	// 超级群 ChannelFull
	channelFull := &tg.MessagesChatFull{
		FullChat: &tg.ChannelFull{
			BotInfo: []tg.BotInfo{
				{
					UserID: 2001,
					Commands: []tg.BotCommand{
						{Command: "ticket", Description: "创建工单"},
					},
				},
			},
		},
		Users: []tg.UserClass{
			&tg.User{ID: 2001, FirstName: "DeskBot", Username: "@desk_bot", Bot: true},
		},
	}
	gotCh := parseGroupBotCommands(channelFull)
	if len(gotCh) != 1 || gotCh[0].Command != "ticket" || gotCh[0].BotUsername != "desk_bot" {
		t.Fatalf("超级群命令解析异常：%+v", gotCh)
	}

	if empty := parseGroupBotCommands(nil); len(empty) != 0 {
		t.Fatalf("nil 输入应返回空切片：%+v", empty)
	}
}

func TestManagerListGroupBotCommandsCacheAndRefresh(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "BotCmdTenant", Slug: "tg-bot-cmd", OwnerEmail: "owner@tg-bot-cmd.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sub := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	if _, err := NewSaveCredentials(env.DB, tgCreds, nil).Handle(ctx, sub, Credentials{APIID: 40001, APIHash: "bot-cmd-secret"}); err != nil {
		t.Fatal(err)
	}

	const groupHash AccessHash = 987654321012345678
	groupPeer := Peer{
		ExternalChatID: "tg:channel:8801",
		PeerType:       "channel",
		PeerID:         8801,
		AccessHash:     groupHash,
		Title:          "Ops Group",
		IsGroup:        true,
	}
	directPeer := Peer{
		ExternalChatID: "tg:user:7701",
		PeerType:       "user",
		PeerID:         7701,
		AccessHash:     123456,
		Title:          "Alice",
		IsGroup:        false,
	}

	live := &fakeLiveClient{
		dialogs: []DialogEntry{{Peer: groupPeer}, {Peer: directPeer}},
		botCommands: map[string][]conversation.ExternalBotCommand{
			groupPeer.ExternalChatID: {
				{Command: "status", Description: "服务状态", BotID: "tg:user:9001", BotName: "Ops Bot", BotUsername: "ops_bot"},
				{Command: "deploy", Description: "触发发布", BotID: "tg:user:9001", BotName: "Ops Bot", BotUsername: "ops_bot"},
			},
		},
		expectedHashes: map[string]AccessHash{
			groupPeer.ExternalChatID: groupHash,
		},
	}
	backend := &fakeBackend{
		nextProfile: TelegramProfile{UserID: 20001, Username: "ops", DisplayName: "Ops", Phone: "+8613800002222"},
		live:        live,
	}

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, BotCommandsLoader: mgr}
	receive := conversation.NewReceive(env.DB, channel.Registry{channel.TelegramAccount: mgr.Connector()}, down)
	mgr.SetReceive(receive)

	sess, err := mgr.StartLogin(ctx, sub, LoginModePhone, "运维个人号", "+8613800002222", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := mgr.SubmitCode(ctx, sub, sess.LoginID, "12345")
	if err != nil || done.Account == nil {
		t.Fatalf("登录失败：%+v err=%v", done, err)
	}
	acctID := done.Account.ID

	if _, _, err := receive.EnsureExternalChat(ctx, sys, conversation.EnsureExternalChatParams{
		ChannelID:      acctID,
		From:           groupPeer.ExternalChatID,
		FromName:       groupPeer.Title,
		ExternalChatID: groupPeer.ExternalChatID,
		IsGroup:        true,
		ChatTitle:      groupPeer.Title,
		PeerMeta:       groupPeer.toMetaMap(),
	}); err != nil {
		t.Fatal(err)
	}

	chModel, err := channel.Find(ctx, env.DB, tn.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 构造带有过期 access_hash 的群元数据，应自动刷新 access_hash 重试成功并命中后续缓存
	staleMeta := &conversation.ChatMeta{
		ExternalChatID: groupPeer.ExternalChatID,
		PeerMeta: map[string]any{
			"peer_type":   "channel",
			"peer_id":     int64(8801),
			"access_hash": "1",
			"is_group":    true,
		},
	}
	cmds, err := mgr.ListGroupBotCommands(ctx, chModel, staleMeta)
	if err != nil {
		t.Fatalf("首次拉取群机器人命令失败：%v", err)
	}
	if len(cmds) != 2 || cmds[0].Command != "status" || cmds[1].Command != "deploy" {
		t.Fatalf("返回命令列表异常：%+v", cmds)
	}
	// 过期 hash 失败 1 次 + 刷新后成功 1 次 = 2 次调用
	if live.botCommandsCalls != 2 {
		t.Fatalf("预期触发 1 次刷新重试（共 2 次调用），实际 %d", live.botCommandsCalls)
	}

	// 2. 二次读取应命中短期缓存，不再打远端
	cmds2, err := mgr.ListGroupBotCommands(ctx, chModel, staleMeta)
	if err != nil || len(cmds2) != 2 {
		t.Fatalf("缓存读取失败：%+v err=%v", cmds2, err)
	}
	if live.botCommandsCalls != 2 {
		t.Fatalf("命中缓存后不应再次调用远端，实际 %d", live.botCommandsCalls)
	}

	// 3. 收到 UpdateBotCommands 失效缓存后，应重新拉取最新命令
	live.mu.Lock()
	live.botCommands[groupPeer.ExternalChatID] = []conversation.ExternalBotCommand{
		{Command: "ping", Description: "健康检查", BotID: "tg:user:9001", BotName: "Ops Bot", BotUsername: "ops_bot"},
	}
	live.mu.Unlock()
	mgr.invalidateBotCommands(chModel.ID, groupPeer.ExternalChatID)

	freshMeta := &conversation.ChatMeta{
		ExternalChatID: groupPeer.ExternalChatID,
		PeerMeta:       groupPeer.toMetaMap(),
	}
	cmds3, err := mgr.ListGroupBotCommands(ctx, chModel, freshMeta)
	if err != nil || len(cmds3) != 1 || cmds3[0].Command != "ping" {
		t.Fatalf("失效缓存后应拉到最新命令：%+v err=%v", cmds3, err)
	}
	if live.botCommandsCalls != 3 {
		t.Fatalf("失效缓存后应重新调用远端 1 次（共 3 次），实际 %d", live.botCommandsCalls)
	}

	// 4. 1:1 单聊返回空列表，不调用远端
	directMeta := &conversation.ChatMeta{
		ExternalChatID: directPeer.ExternalChatID,
		PeerMeta:       directPeer.toMetaMap(),
	}
	directCmds, err := mgr.ListGroupBotCommands(ctx, chModel, directMeta)
	if err != nil || len(directCmds) != 0 || live.botCommandsCalls != 3 {
		t.Fatalf("单聊应直接返回空切片且不调用远端：cmds=%+v calls=%d err=%v", directCmds, live.botCommandsCalls, err)
	}

	// 5. 未授权渠道（无 session_cipher）返回 ErrNotConnected
	disconnectedCh := *chModel
	disconnectedCh.Settings = map[string]any{"status": string(StatusDisconnected)}
	mgr.invalidateBotCommands(disconnectedCh.ID, groupPeer.ExternalChatID)
	if _, err := mgr.ListGroupBotCommands(ctx, &disconnectedCh, freshMeta); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("未授权渠道应返回 ErrNotConnected，实际 %v", err)
	}
}

package tgaccount

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/outbound"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// fakeLoginDriver 模拟纯 Go MTProto 交互式登录状态机（支持手机号 + 验证码 + 2FA 密码及扫码登录）。
type fakeLoginDriver struct {
	mu      sync.Mutex
	state   LoginState
	profile TelegramProfile
	need2FA bool
	closed  bool
}

func (f *fakeLoginDriver) State() LoginState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeLoginDriver) SubmitCode(_ context.Context, code string) (LoginState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if code != "12345" {
		return f.state, ErrLoginFailed.New()
	}
	if f.need2FA {
		f.state.Step = StepAwaitingPassword
		f.state.PasswordHint = "work-2fa"
		return f.state, nil
	}
	f.state.Step = StepConnected
	f.state.Profile = f.profile
	f.state.SessionData = []byte(`{"dc":2,"key":"secret-session-payload"}`)
	return f.state, nil
}

func (f *fakeLoginDriver) SubmitPassword(_ context.Context, password string) (LoginState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if password != "s3cret" {
		return f.state, ErrLoginFailed.New()
	}
	f.state.Step = StepConnected
	f.state.Profile = f.profile
	f.state.SessionData = []byte(`{"dc":2,"key":"secret-2fa-session-payload"}`)
	return f.state, nil
}

func (f *fakeLoginDriver) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

// fakeLiveClient 模拟已连接的 Telegram 个人号客户端，记录所有出站消息与静音写回并提供预设对话、媒体、通知设置与分页历史。
type fakeLiveClient struct {
	mu               sync.Mutex
	dialogs          []DialogEntry
	history          map[string][]IncomingMessage
	botCommands      map[string][]conversation.ExternalBotCommand
	botCommandsErr   error
	botCommandsCalls int
	media            map[string][]byte
	expectedHashes   map[string]AccessHash
	notifyDefaults   NotifyDefaults
	peerMutes        map[string]MuteState
	muteCalls        []muteRecord
	muteErr          error
	sent             []sentRecord
	edits            []editRecord
	editErr          error
	deletes          []deleteRecord
	deleteErr        error
	nextID           int
}

type muteRecord struct {
	Peer  Peer
	Muted bool
}

type sentRecord struct {
	Peer         Peer
	Text         string
	ReplyToMsgID int
	RandomID     int64
}

type editRecord struct {
	Peer      Peer
	MessageID int
	Text      string
}

type deleteRecord struct {
	Peer       Peer
	MessageIDs []int
	Revoke     bool
}

func (c *fakeLiveClient) ListDialogs(_ context.Context, limit int) ([]DialogEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]DialogEntry, len(c.dialogs))
	copy(out, c.dialogs)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (c *fakeLiveClient) FetchHistory(_ context.Context, peer Peer, offsetID int, limit int) ([]IncomingMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return nil, wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram get history")
	}
	all := append([]IncomingMessage(nil), c.history[peer.ExternalChatID]...)
	// Telegram messages.getHistory 返回最新到最旧（MessageID 降序）
	slices.SortFunc(all, func(a, b IncomingMessage) int { return b.MessageID - a.MessageID })
	var filtered []IncomingMessage
	for _, m := range all {
		if offsetID > 0 && m.MessageID >= offsetID {
			continue
		}
		filtered = append(filtered, m)
		if limit > 0 && len(filtered) >= limit {
			break
		}
	}
	// 与 gotdLiveClient.FetchHistory 保持一致：返回时间升序（旧 -> 新）
	slices.Reverse(filtered)
	return filtered, nil
}

func (c *fakeLiveClient) ListGroupBotCommands(_ context.Context, peer Peer) ([]conversation.ExternalBotCommand, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.botCommandsCalls++
	if c.botCommandsErr != nil {
		return nil, c.botCommandsErr
	}
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return nil, wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram get full channel")
	}
	return slices.Clone(c.botCommands[peer.ExternalChatID]), nil
}

func (c *fakeLiveClient) DownloadMedia(_ context.Context, ref string, _ int64) (*channel.FetchedMedia, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, ok := c.media[ref]
	if !ok {
		return nil, channel.ErrMediaUnavailable.New()
	}
	return &channel.FetchedMedia{
		Body:        io.NopCloser(bytes.NewReader(data)),
		Filename:    "photo.jpg",
		ContentType: "image/jpeg",
		Size:        int64(len(data)),
	}, nil
}

func (c *fakeLiveClient) SendText(_ context.Context, peer Peer, text string, replyToMsgID int, randomID int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return 0, wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram send message")
	}
	c.nextID++
	c.sent = append(c.sent, sentRecord{Peer: peer, Text: text, ReplyToMsgID: replyToMsgID, RandomID: randomID})
	return 500 + c.nextID, nil
}

func (c *fakeLiveClient) SendMedia(_ context.Context, peer Peer, _ channel.Attachment, _ io.Reader, caption string, replyToMsgID int, randomID int64) (int, error) {
	return c.SendText(context.Background(), peer, caption, replyToMsgID, randomID)
}

func (c *fakeLiveClient) EditMessage(_ context.Context, peer Peer, msgID int, text string) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.editErr != nil {
		return time.Time{}, c.editErr
	}
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return time.Time{}, wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram edit message")
	}
	c.edits = append(c.edits, editRecord{Peer: peer, MessageID: msgID, Text: text})
	return time.Now().UTC(), nil
}

func (c *fakeLiveClient) DeleteMessages(_ context.Context, peer Peer, msgIDs []int, revoke bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deleteErr != nil {
		return c.deleteErr
	}
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram delete messages")
	}
	c.deletes = append(c.deletes, deleteRecord{Peer: peer, MessageIDs: append([]int(nil), msgIDs...), Revoke: revoke})
	return nil
}

func (c *fakeLiveClient) GetNotifyDefaults(_ context.Context) (NotifyDefaults, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notifyDefaults, nil
}

func (c *fakeLiveClient) GetPeerMuteState(_ context.Context, peer Peer) (MuteState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if state, ok := c.peerMutes[peer.ExternalChatID]; ok {
		return state, nil
	}
	return MuteDefault, nil
}

func (c *fakeLiveClient) SetPeerMuted(_ context.Context, peer Peer, muted bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.muteErr != nil {
		return c.muteErr
	}
	if want, ok := c.expectedHashes[peer.ExternalChatID]; ok && peer.AccessHash != want {
		return wrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "telegram update notify settings")
	}
	c.muteCalls = append(c.muteCalls, muteRecord{Peer: peer, Muted: muted})
	if c.peerMutes == nil {
		c.peerMutes = map[string]MuteState{}
	}
	if muted {
		c.peerMutes[peer.ExternalChatID] = MuteMuted
	} else {
		c.peerMutes[peer.ExternalChatID] = MuteUnmuted
	}
	return nil
}

// fakeBackend 模拟 MTProto 后端：可在测试中按会话标识精确注入实时消息与通知静音更新并校验会话密文与代理配置传递。
type fakeBackend struct {
	mu          sync.Mutex
	nextProfile TelegramProfile
	need2FA     bool
	lastProxy   string
	live        *fakeLiveClient
	onMessages  map[string]func(context.Context, IncomingMessage) error
	onEdits     map[string]func(context.Context, MessageEditEvent) error
	onDeletes   map[string]func(context.Context, MessageDeleteEvent) error
	onNotifies  map[string]func(context.Context, NotifyUpdate) error
	startedCh   chan string
}

func (b *fakeBackend) StartPhoneLogin(_ context.Context, cfg MTProtoConfig, phone string) (LoginDriver, error) {
	b.mu.Lock()
	b.lastProxy = cfg.ProxyURL
	prof := b.nextProfile
	prof.Phone = phone
	need2FA := b.need2FA
	b.mu.Unlock()
	return &fakeLoginDriver{
		state:   LoginState{Step: StepAwaitingCode},
		profile: prof,
		need2FA: need2FA,
	}, nil
}

func (b *fakeBackend) StartQRLogin(_ context.Context, cfg MTProtoConfig) (LoginDriver, error) {
	b.mu.Lock()
	b.lastProxy = cfg.ProxyURL
	prof := b.nextProfile
	b.mu.Unlock()
	exp := time.Now().UTC().Add(time.Minute)
	return &fakeLoginDriver{
		state:   LoginState{Step: StepAwaitingQR, QRDataURL: "data:image/png;base64,AAAA", QRExpiresAt: &exp},
		profile: prof,
	}, nil
}

func (b *fakeBackend) RunAccount(ctx context.Context, cfg MTProtoConfig, storage session.Storage, cb AccountCallbacks) error {
	raw, err := storage.LoadSession(ctx)
	if err != nil {
		return err
	}
	key := string(raw)
	b.mu.Lock()
	b.lastProxy = cfg.ProxyURL
	if b.onMessages == nil {
		b.onMessages = map[string]func(context.Context, IncomingMessage) error{}
	}
	if b.onEdits == nil {
		b.onEdits = map[string]func(context.Context, MessageEditEvent) error{}
	}
	if b.onDeletes == nil {
		b.onDeletes = map[string]func(context.Context, MessageDeleteEvent) error{}
	}
	if b.onNotifies == nil {
		b.onNotifies = map[string]func(context.Context, NotifyUpdate) error{}
	}
	b.onMessages[key] = cb.OnMessage
	b.onEdits[key] = cb.OnMessageEdited
	b.onDeletes[key] = cb.OnMessagesDeleted
	b.onNotifies[key] = cb.OnNotify
	live := b.live
	ch := b.startedCh
	b.mu.Unlock()
	if cb.OnReady != nil {
		cb.OnReady(live)
	}
	if ch != nil {
		select {
		case ch <- key:
		default:
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (b *fakeBackend) RunOneShot(ctx context.Context, cfg MTProtoConfig, storage session.Storage, fn func(context.Context, LiveClient) error) error {
	b.mu.Lock()
	b.lastProxy = cfg.ProxyURL
	b.mu.Unlock()
	if _, err := storage.LoadSession(ctx); err != nil {
		return err
	}
	return fn(ctx, b.live)
}

func TestParseTGMessageFiltersNonChats(t *testing.T) {
	t.Parallel()

	const selfID int64 = 10001
	entities := tg.Entities{
		Users: map[int64]*tg.User{
			selfID: {ID: selfID, Self: true, FirstName: "Me"},
			2001:   {ID: 2001, AccessHash: 111, FirstName: "Partner"},
			2002:   {ID: 2002, Bot: true, FirstName: "HelperBot"},
			2003:   {ID: 2003, Deleted: true},
			777000: {ID: 777000, FirstName: "Telegram"},
		},
		Channels: map[int64]*tg.Channel{
			3001: {ID: 3001, AccessHash: 222, Title: "Partner Group", Megagroup: true},
			3002: {ID: 3002, AccessHash: 333, Title: "Broadcast Channel", Broadcast: true, Megagroup: false},
		},
	}

	cases := []struct {
		name string
		peer tg.PeerClass
		want bool
	}{
		{"normal_user", &tg.PeerUser{UserID: 2001}, true},
		{"saved_messages", &tg.PeerUser{UserID: selfID}, false},
		{"bot", &tg.PeerUser{UserID: 2002}, false},
		{"deleted_user", &tg.PeerUser{UserID: 2003}, false},
		{"telegram_service", &tg.PeerUser{UserID: 777000}, false},
		{"megagroup", &tg.PeerChannel{ChannelID: 3001}, true},
		{"broadcast_channel", &tg.PeerChannel{ChannelID: 3002}, false},
		{"unknown_channel", &tg.PeerChannel{ChannelID: 9999}, false},
	}

	for _, tc := range cases {
		msg := &tg.Message{ID: 1, PeerID: tc.peer, Message: "hello", Date: int(time.Now().Unix())}
		parsed, ok := parseTGMessage(msg, entities, selfID, true)
		if ok != tc.want {
			t.Errorf("%s: got ok=%v want=%v (parsed=%+v)", tc.name, ok, tc.want, parsed)
		}
	}
}

func TestTelegramPersonalAccountFullFlow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Alpha", Slug: "alpha", OwnerEmail: "owner@alpha.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sysAlpha := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", alpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := addMember.Handle(ctx, sysAlpha, member.AddParams{Email: "alice@alpha.test", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := addMember.Handle(ctx, sysAlpha, member.AddParams{Email: "bob@alpha.test", Name: "Bob", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: alpha.ID, Permissions: auth.WithBase(nil)}
	subBob := identity.Subject{Type: member.Type, ID: bob.ID, Tenant: alpha.ID, Permissions: auth.WithBase(nil)}

	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	dmPeer := Peer{
		ExternalChatID: "tg:user:2001", PeerType: "user", PeerID: 2001, AccessHash: 11111,
		Title: "Rajesh Partner", Username: "rajesh_pay", IsGroup: false,
	}
	groupPeer := Peer{
		ExternalChatID: "tg:channel:3001", PeerType: "channel", PeerID: 3001, AccessHash: 22222,
		Title: "South Asia Settlement Group", IsGroup: true,
	}
	now := time.Now().UTC()
	dmTime := now.Add(-2 * time.Minute)
	grpTime := now.Add(-5 * time.Minute)
	live := &fakeLiveClient{
		dialogs: []DialogEntry{
			{
				Peer:          dmPeer,
				LastMessageAt: &dmTime,
				LastMessage: &IncomingMessage{
					ExternalChatID: dmPeer.ExternalChatID,
					Peer:           dmPeer,
					MessageID:      15,
					SenderID:       dmPeer.ExternalChatID,
					SenderName:     dmPeer.Title,
					Text:           "Latest DM preview",
					CreatedAt:      dmTime,
				},
			},
			{
				Peer:          groupPeer,
				LastMessageAt: &grpTime,
				LastMessage: &IncomingMessage{
					ExternalChatID: groupPeer.ExternalChatID,
					Peer:           groupPeer,
					MessageID:      10,
					SenderID:       "tg:user:2001",
					SenderName:     "Rajesh Partner",
					Text:           "Latest group preview",
					CreatedAt:      grpTime,
				},
			},
		},
		history: map[string][]IncomingMessage{
			dmPeer.ExternalChatID: {
				{
					ExternalChatID: dmPeer.ExternalChatID, Peer: dmPeer, MessageID: 15,
					SenderID: dmPeer.ExternalChatID, SenderName: dmPeer.Title,
					Text: "Latest DM preview", CreatedAt: now.Add(-2 * time.Minute),
				},
				{
					ExternalChatID: dmPeer.ExternalChatID, Peer: dmPeer, MessageID: 14,
					SenderID: dmPeer.ExternalChatID, SenderName: dmPeer.Title,
					Text: "Older DM message 14", CreatedAt: now.Add(-10 * time.Minute),
				},
				{
					ExternalChatID: dmPeer.ExternalChatID, Peer: dmPeer, MessageID: 13,
					SenderID: dmPeer.ExternalChatID, SenderName: dmPeer.Title,
					Text: "Oldest DM message 13", CreatedAt: now.Add(-20 * time.Minute),
				},
			},
		},
		media: map[string][]byte{
			"fake-media-ref-1": []byte("jpeg-bytes"),
		},
	}
	backend := &fakeBackend{
		nextProfile: TelegramProfile{UserID: 88001, Username: "alice_bd", DisplayName: "Alice BD"},
		need2FA:     true,
		live:        live,
		startedCh:   make(chan string, 8),
	}

	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, backend)
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = mgr.Connector()
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, HistoryLoader: mgr}
	mgr.SetReceive(conversation.NewReceive(env.DB, reg, down))

	// 1. 未配置工作区 Telegram API 凭据时拒绝登录
	if _, err := mgr.StartLogin(ctx, subAlice, LoginModePhone, "Alice 主号", "+8613800138000", ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("未配置 API 凭据应返回 ErrNotConfigured：%v", err)
	}
	if _, err := NewSaveCredentials(env.DB, tgCreds, mgr.ReconnectTenant).Handle(ctx, sysAlpha, Credentials{
		APIID: 123456, APIHash: "test-api-hash-0123456789abcdef", ProxyURL: "socks5://127.0.0.1:1080",
	}); err != nil {
		t.Fatalf("保存工作区 Telegram 凭据失败：%v", err)
	}

	// 2. 手机号 -> 验证码 -> 2FA 两步验证密码完整登录，校验密文存储与代理传递
	loginRes, err := mgr.StartLogin(ctx, subAlice, LoginModePhone, "Alice 主号", "+8613800138000", "")
	if err != nil || loginRes.Step != StepAwaitingCode {
		t.Fatalf("发起手机号登录失败：%v %+v", err, loginRes)
	}
	if backend.lastProxy != "socks5://127.0.0.1:1080" {
		t.Fatalf("代理未透传给 MTProto 后端：%q", backend.lastProxy)
	}
	if _, err := mgr.SubmitCode(ctx, subBob, loginRes.LoginID, "12345"); !errors.Is(err, ErrLoginNotFound) {
		t.Fatalf("Bob 不应访问 Alice 的登录会话：%v", err)
	}
	codeRes, err := mgr.SubmitCode(ctx, subAlice, loginRes.LoginID, "12345")
	if err != nil || codeRes.Step != StepAwaitingPassword || codeRes.PasswordHint != "work-2fa" {
		t.Fatalf("提交验证码后应进入 2FA 密码阶段：%v %+v", err, codeRes)
	}
	doneRes, err := mgr.SubmitPassword(ctx, subAlice, loginRes.LoginID, "s3cret")
	if err != nil || doneRes.Step != StepConnected || doneRes.Account == nil || doneRes.Account.Username != "alice_bd" {
		t.Fatalf("提交 2FA 密码完成登录失败：%v %+v", err, doneRes)
	}
	acctID := doneRes.Account.ID

	gotAcct, err := mgr.GetAccount(ctx, subAlice, acctID)
	if err != nil || gotAcct.ID != acctID || !gotAcct.Sync.SyncOutgoing || gotAcct.Sync.GroupMode != GroupSyncAll {
		t.Fatalf("GetAccount 异常：%v %+v", err, gotAcct)
	}
	if _, err := mgr.GetAccount(ctx, subBob, acctID); !errors.Is(err, channel.ErrNotFound) {
		t.Fatalf("Bob 不应读取 Alice 的个人号详情：%v", err)
	}

	rawCh, err := channel.Find(ctx, env.DB, alpha.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	rawCfg, err := settingsOf(rawCh)
	if err != nil || rawCfg.SessionCipher == "" || strings.Contains(rawCfg.SessionCipher, "secret-2fa-session-payload") {
		t.Fatalf("Telegram 会话未正确加密落库：%+v", rawCfg)
	}
	plainSession, err := decryptSessionBytes(env.Crypt, rawCfg.SessionCipher)
	if err != nil || string(plainSession) != `{"dc":2,"key":"secret-2fa-session-payload"}` {
		t.Fatalf("解密 Telegram 会话异常：%v %q", err, string(plainSession))
	}

	// 同成员支持绑定第二个 Telegram 个人号
	backend.mu.Lock()
	backend.nextProfile = TelegramProfile{UserID: 88002, Username: "alice_eu", DisplayName: "Alice EU"}
	backend.need2FA = false
	backend.mu.Unlock()
	login2, err := mgr.StartLogin(ctx, subAlice, LoginModePhone, "Alice 欧洲号", "+447700900123", "")
	if err != nil {
		t.Fatal(err)
	}
	done2, err := mgr.SubmitCode(ctx, subAlice, login2.LoginID, "12345")
	if err != nil || done2.Account == nil || done2.Account.ID == acctID {
		t.Fatalf("绑定第二个 Telegram 个人号失败：%v %+v", err, done2)
	}
	aliceAccounts, err := mgr.ListAccounts(ctx, subAlice)
	if err != nil || len(aliceAccounts) != 2 {
		t.Fatalf("Alice 应有 2 个绑定账号：%v %+v", err, aliceAccounts)
	}
	bobAccounts, err := mgr.ListAccounts(ctx, subBob)
	if err != nil || len(bobAccounts) != 0 {
		t.Fatalf("Bob 不应看到 Alice 的个人号：%v %+v", err, bobAccounts)
	}

	// 3. 启动常驻长连接：就绪后自动同步全部会话列表及最后一条预览
	runCtx, stopRun := context.WithCancel(ctx)
	doneRun := make(chan struct{})
	go func() {
		_ = mgr.Run(runCtx)
		close(doneRun)
	}()
	t.Cleanup(func() {
		stopRun()
		<-doneRun
	})

	const acct1Session = `{"dc":2,"key":"secret-2fa-session-payload"}`
	waitRunnerReady := func() func(context.Context, IncomingMessage) error {
		deadline := time.After(3 * time.Second)
		for {
			backend.mu.Lock()
			fn, ready := backend.onMessages[acct1Session]
			backend.mu.Unlock()
			if ready {
				return fn
			}
			select {
			case <-backend.startedCh:
			case <-deadline:
				t.Fatal("等待 Telegram 个人号长连接就绪超时")
			}
		}
	}
	onMsg := waitRunnerReady()

	listChats := conversation.NewListChats(env.DB)
	var chatItems []conversation.ChatDTO
	waitUntil(t, 3*time.Second, func() bool {
		c, err := listChats.Handle(ctx, subAlice, &conversation.ListChatsInput{
			CursorParams: page.CursorParams{PerPage: 20},
			Scope:        conversation.ChatExternal,
			ChannelID:    acctID,
		})
		if err != nil || len(c.Items) < 2 {
			return false
		}
		chatItems = c.Items
		return true
	})

	// 确认账号详情返回已同步聊天数
	acctWithCount, err := mgr.GetAccount(ctx, subAlice, acctID)
	if err != nil || acctWithCount.ChatCount != 2 {
		t.Fatalf("已同步聊天数异常：count=%d err=%v", acctWithCount.ChatCount, err)
	}

	var grpChatID, dmChatID string
	for _, ch := range chatItems {
		if ch.Mode == conversation.ChatGroup {
			grpChatID = ch.ID
		} else {
			dmChatID = ch.ID
		}
		if ch.AutoTranslate {
			t.Fatalf("Telegram 个人号会话默认应关闭自动翻译：%+v", ch)
		}
	}

	// 4. 向上翻页按需加载历史消息（第 1 页加载 1 条 -> 第 2 页加载剩余 1 条并标记 history_exhausted）
	loadHistory := conversation.NewLoadChatHistory(env.DB, down)
	page1, err := loadHistory.Handle(ctx, subAlice, dmChatID, 1)
	if err != nil || page1.Imported != 1 || page1.Exhausted {
		t.Fatalf("第 1 次向上加载历史结果异常：%+v err=%v", page1, err)
	}
	page2, err := loadHistory.Handle(ctx, subAlice, dmChatID, 2)
	if err != nil || page2.Imported != 1 || !page2.Exhausted {
		t.Fatalf("第 2 次向上加载历史应耗尽：%+v err=%v", page2, err)
	}
	dmItems, err := conversation.NewTimeline(env.DB).Handle(ctx, subAlice, dmChatID, 0, 50)
	if err != nil || len(dmItems) != 3 {
		t.Fatalf("单聊时间线应包含全部 3 条按时间正序排列的消息：len=%d err=%v", len(dmItems), err)
	}
	if dmItems[0].Content.Text != "Oldest DM message 13" || dmItems[1].Content.Text != "Older DM message 14" || dmItems[2].Content.Text != "Latest DM preview" {
		t.Fatalf("历史回填后时间线顺序异常：%q -> %q -> %q", dmItems[0].Content.Text, dmItems[1].Content.Text, dmItems[2].Content.Text)
	}
	if !(dmItems[0].Seq < dmItems[1].Seq && dmItems[1].Seq < dmItems[2].Seq && dmItems[2].Seq <= 0) {
		t.Fatalf("历史消息 seq 应保持非正递增顺序：%d, %d, %d", dmItems[0].Seq, dmItems[1].Seq, dmItems[2].Seq)
	}

	// 5. 推送实时消息（含媒体附件 + 全新陌生商务对象自动建会话）与双向收发
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: dmPeer.ExternalChatID,
		Peer:           dmPeer,
		MessageID:      20,
		SenderID:       dmPeer.ExternalChatID,
		SenderName:     dmPeer.Title,
		Text:           "Hi Alice, checking contract status",
		Media: []IncomingMedia{{
			Kind:        conversation.AttachmentImage,
			Filename:    "contract.jpg",
			ContentType: "image/jpeg",
			Size:        10,
			SourceRef:   "fake-media-ref-1",
			AutoFetch:   true,
		}},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	fetcher := mgr.Connector().(channel.MediaFetcher)
	fetched, err := fetcher.FetchMedia(ctx, rawCh, "fake-media-ref-1", 1024)
	if err != nil {
		t.Fatalf("FetchMedia 失败：%v", err)
	}
	gotBytes, _ := io.ReadAll(fetched.Body)
	_ = fetched.Body.Close()
	if string(gotBytes) != "jpeg-bytes" {
		t.Fatalf("FetchMedia 返回内容异常：%q", string(gotBytes))
	}

	// 平台发出回复 -> Deliver 发送到 Telegram -> 回声去重 -> 手机端另发消息同步入库
	reply, err := conversation.NewSendChatMessage(env.DB, down).Handle(ctx, subAlice, grpChatID, conversation.SendChatMessageBody{
		Text: "Approved from agents-desk!",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conversation.NewDeliver(env.DB, reg, down).Job(ctx, conversation.Appended{
		TenantID: alpha.ID, ConversationID: grpChatID, ItemID: reply.ID, Seq: reply.Seq,
	}); err != nil {
		t.Fatalf("投递 Telegram 个人号消息失败：%v", err)
	}
	if len(live.sent) != 1 || live.sent[0].Peer.ExternalChatID != groupPeer.ExternalChatID || live.sent[0].Text != "Approved from agents-desk!" {
		t.Fatalf("出站消息记录异常：%+v", live.sent)
	}
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: groupPeer.ExternalChatID,
		Peer:           groupPeer,
		MessageID:      501,
		Text:           "Approved from agents-desk!",
		FromOwner:      true,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: groupPeer.ExternalChatID,
		Peer:           groupPeer,
		MessageID:      502,
		Text:           "Sent directly from my phone TG",
		FromOwner:      true,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	items, err := conversation.NewTimeline(env.DB).Handle(ctx, subAlice, grpChatID, 0, 50)
	if err != nil || len(items) != 3 {
		t.Fatalf("外部群聊应包含 1 条预览 + 1 条平台回复（回声已去重）+ 1 条手机端同步消息：len=%d err=%v", len(items), err)
	}

	// 6. 更新同步策略：关闭 sync_outgoing、群聊改为 mentions_only、写入商务策略，并验证实时生效
	syncCfg := SyncConfig{
		SyncOutgoing: false,
		SyncMedia:    false,
		GroupMode:    GroupSyncMentionsOnly,
	}
	bizPol := channel.BusinessPolicy{
		DefaultCollaboratorIDs: []string{bob.ID},
		TranslationTone:        "formal",
	}
	upd, err := mgr.UpdateAccount(ctx, subAlice, acctID, UpdateAccountParams{
		Name:     "Alice 商务主号",
		Enabled:  true,
		Sync:     &syncCfg,
		Business: &bizPol,
	})
	if err != nil || upd.Name != "Alice 商务主号" || upd.Sync.SyncOutgoing || upd.Sync.GroupMode != GroupSyncMentionsOnly || upd.Business.TranslationTone != "formal" {
		t.Fatalf("更新个人号同步与商务策略失败：%v %+v", err, upd)
	}
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: groupPeer.ExternalChatID,
		Peer:           groupPeer,
		MessageID:      503,
		Text:           "Should be skipped because sync_outgoing=false",
		FromOwner:      true,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: groupPeer.ExternalChatID,
		Peer:           groupPeer,
		MessageID:      504,
		SenderID:       "tg:user:2001",
		SenderName:     "Rajesh Partner",
		Text:           "Chatter without mention",
		Mentioned:      false,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := onMsg(ctx, IncomingMessage{
		ExternalChatID: groupPeer.ExternalChatID,
		Peer:           groupPeer,
		MessageID:      505,
		SenderID:       "tg:user:2001",
		SenderName:     "Rajesh Partner",
		Text:           "@alice_bd please confirm invoice",
		Mentioned:      true,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	itemsAfterPolicy, err := conversation.NewTimeline(env.DB).Handle(ctx, subAlice, grpChatID, 0, 50)
	if err != nil || len(itemsAfterPolicy) != 4 {
		t.Fatalf("策略生效后群聊应仅新增 1 条被 @ 消息（共 4 条），实际 %d err=%v", len(itemsAfterPolicy), err)
	}

	// 7. 手动重连 + 原地重新授权（带 accountID 跳过新建配额检查并保留原渠道配置）
	quotaHit := false
	mgr.SetPolicyChecker(func(_ context.Context, _ identity.Subject, isReconnect bool) error {
		if !isReconnect {
			quotaHit = true
			return errors.New("quota exceeded")
		}
		return nil
	})
	if _, err := mgr.ReconnectAccount(ctx, subAlice, acctID); err != nil {
		t.Fatalf("手动重连失败：%v", err)
	}
	backend.mu.Lock()
	backend.nextProfile = TelegramProfile{UserID: 88001, Username: "alice_bd_new", DisplayName: "Alice BD"}
	backend.need2FA = false
	backend.mu.Unlock()
	reLogin, err := mgr.StartLogin(ctx, subAlice, LoginModePhone, "", "+8613800138000", acctID)
	if err != nil || quotaHit {
		t.Fatalf("原地重新授权应跳过新建配额检查：err=%v quotaHit=%v", err, quotaHit)
	}
	reDone, err := mgr.SubmitCode(ctx, subAlice, reLogin.LoginID, "12345")
	if err != nil || reDone.Account == nil || reDone.Account.ID != acctID || reDone.Account.Name != "Alice 商务主号" || reDone.Account.Username != "alice_bd_new" {
		t.Fatalf("原地重新授权应保留原 ID 与名称并刷新资料：%v %+v", err, reDone)
	}

	// 8. 解绑未产生聊天的账号直接删除；解绑已有聊天记录的主账号则清空密文并停用
	backend.mu.Lock()
	backend.nextProfile = TelegramProfile{UserID: 88003, Username: "alice_unused", DisplayName: "Alice Unused"}
	backend.need2FA = false
	backend.live = &fakeLiveClient{}
	backend.mu.Unlock()
	mgr.SetPolicyChecker(nil)
	login3, err := mgr.StartLogin(ctx, subAlice, LoginModePhone, "Alice 临时号", "+447700900999", "")
	if err != nil {
		t.Fatal(err)
	}
	done3, err := mgr.SubmitCode(ctx, subAlice, login3.LoginID, "12345")
	if err != nil || done3.Account == nil {
		t.Fatalf("绑定第三个临时账号失败：%v %+v", err, done3)
	}
	if err := mgr.DisconnectAccount(ctx, subAlice, done3.Account.ID); err != nil {
		t.Fatalf("解绑未使用账号失败：%v", err)
	}
	if err := mgr.DisconnectAccount(ctx, subAlice, acctID); err != nil {
		t.Fatalf("解绑已使用账号失败：%v", err)
	}
	after, err := mgr.ListAccounts(ctx, subAlice)
	if err != nil || len(after) != 2 {
		t.Fatalf("解绑后应删除未使用的第 3 个账号并保留前 2 个账号：%v %+v", err, after)
	}
	var mainAfter *AccountDTO
	for i := range after {
		if after[i].ID == acctID {
			mainAfter = &after[i]
		}
		if after[i].ID == done3.Account.ID {
			t.Fatalf("未产生聊天的账号解绑后应直接删除：%+v", after[i])
		}
	}
	if mainAfter == nil || mainAfter.Enabled || mainAfter.Status != StatusDisconnected {
		t.Fatalf("主账号解绑后应停用并置为 disconnected：%+v", mainAfter)
	}
	rawAfter, err := channel.Find(ctx, env.DB, alpha.ID, acctID)
	if err != nil {
		t.Fatal(err)
	}
	cfgAfter, _ := settingsOf(rawAfter)
	if cfgAfter.SessionCipher != "" {
		t.Fatal("解绑后应清空加密会话密文")
	}
}

// TestTenantCredentialsIsolationAndValidation 验证 Telegram API 凭据与代理按工作区严格隔离、校验规则及变更重连通知。
func TestTenantCredentialsIsolationAndValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Alpha", Slug: "alpha", OwnerEmail: "owner@alpha.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Beta", Slug: "beta", OwnerEmail: "owner@beta.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	subAlpha := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID}
	subBeta := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID}

	tgCreds := NewCredentialsGroup(env.DB, env.Crypt)
	var reconnected []string
	save := NewSaveCredentials(env.DB, tgCreds, func(tenantID string) { reconnected = append(reconnected, tenantID) })
	get := NewGetCredentials(tgCreds)
	testConn := NewTestConnection(tgCreds)
	mgr := NewManager(env.DB, env.Crypt, env.Files, tgCreds, &fakeBackend{})

	// 1. 校验规则：API ID 与 API Hash 须同时填写，代理须为 socks5 / socks5h
	if _, err := save.Handle(ctx, subAlpha, Credentials{APIID: 12345}); !errors.Is(err, ErrCredentialsIncomplete) {
		t.Fatalf("仅填 API ID 应返回 ErrCredentialsIncomplete：%v", err)
	}
	if _, err := save.Handle(ctx, subAlpha, Credentials{APIID: 12345, APIHash: "abcdef", ProxyURL: "http://127.0.0.1:8080"}); !errors.Is(err, ErrInvalidProxyURL) {
		t.Fatalf("HTTP 代理应返回 ErrInvalidProxyURL：%v", err)
	}
	if _, err := testConn.Handle(ctx, subAlpha, "http://127.0.0.1:8080"); !errors.Is(err, ErrInvalidProxyURL) {
		t.Fatalf("连通性测试收到非法代理应返回 ErrInvalidProxyURL：%v", err)
	}

	// 2. 仅 alpha 配置凭据：alpha 可读写并触发重连回调，beta 仍未配置且拒绝发起登录
	saved, err := save.Handle(ctx, subAlpha, Credentials{
		APIID: 12345, APIHash: "alpha-secret-hash", ProxyURL: "socks5h://u:p@127.0.0.1:1080",
	})
	if err != nil || !saved.Configured() || len(reconnected) != 1 || reconnected[0] != alpha.ID {
		t.Fatalf("保存 alpha 凭据异常：saved=%+v err=%v reconnected=%v", saved, err, reconnected)
	}
	loadedAlpha, err := get.Handle(ctx, subAlpha)
	if err != nil || loadedAlpha.APIID != 12345 || loadedAlpha.APIHash != "alpha-secret-hash" || loadedAlpha.ProxyURL != "socks5h://u:p@127.0.0.1:1080" {
		t.Fatalf("读取 alpha 凭据失败：%+v err=%v", loadedAlpha, err)
	}
	loadedBeta, err := get.Handle(ctx, subBeta)
	if err != nil || loadedBeta.Configured() {
		t.Fatalf("beta 不应读到 alpha 的凭据：%+v err=%v", loadedBeta, err)
	}
	if ok, err := mgr.Configured(ctx, alpha.ID); err != nil || !ok {
		t.Fatalf("alpha 应为已配置：ok=%v err=%v", ok, err)
	}
	if ok, err := mgr.Configured(ctx, beta.ID); err != nil || ok {
		t.Fatalf("beta 应为未配置：ok=%v err=%v", ok, err)
	}
	if _, err := mgr.StartLogin(ctx, subBeta, LoginModePhone, "Beta 号", "+8613800138000", ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("beta 未配置凭据时应返回 ErrNotConfigured：%v", err)
	}

	// 3. SSRF 防护：内网 SOCKS5 代理地址被 outbound 拦截，不探测内网端口
	if _, err := DialTelegram(ctx, "socks5://127.0.0.1:1080", "tcp", "149.154.167.50:443"); !errors.Is(err, outbound.ErrForbidden) {
		t.Fatalf("内网代理应被 outbound.ErrForbidden 拦截，实际：%v", err)
	}
	if _, err := testConn.Handle(ctx, subAlpha, "socks5://127.0.0.1:1080"); !errors.Is(err, ErrInvalidProxyURL) {
		t.Fatalf("连通性测试遇到内网代理应返回 ErrInvalidProxyURL，实际：%v", err)
	}
}

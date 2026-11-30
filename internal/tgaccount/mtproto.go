package tgaccount

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/gotd/td/session"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"rsc.io/qr"

	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/file"
)

// MTProtoConfig 是建立 MTProto 连接所需的应用凭据与可选 SOCKS5 代理配置。
type MTProtoConfig struct {
	APIID    int
	APIHash  string
	ProxyURL string
}

// TelegramProfile 是成功登录后的 Telegram 个人号基础资料。
type TelegramProfile struct {
	UserID      int64
	Phone       string
	Username    string
	DisplayName string
}

// LoginState 是交互式登录驱动器当前的快照状态。
type LoginState struct {
	Step         LoginStep
	QRDataURL    string
	QRExpiresAt  *time.Time
	PasswordHint string
	Error        string
	Profile      TelegramProfile
	SessionData  []byte
}

// IncomingMedia 是从 MTProto 消息中提取的一个入站媒体附件元数据与下载引用。
type IncomingMedia struct {
	Kind           conversation.AttachmentKind
	Filename       string
	ContentType    string
	Size           int64
	Width          int
	Height         int
	DurationMs     int
	IsVoice        bool
	SourceRef      string
	ThumbSourceRef string
	AutoFetch      bool
}

// IncomingMessage 是从 MTProto 实时更新或历史拉取中解析出的一条 Telegram 消息。
type IncomingMessage struct {
	ExternalChatID string
	Peer           Peer // 该消息所属对端的访问元数据（由 MTProto 实体解析）
	MessageID      int
	SenderID       string // 发送者的渠道外部标识，如 tg:user:12345
	SenderName     string
	Text           string
	FromOwner      bool
	Mentioned      bool // 群聊中是否 @ 提及或回复了当前账号
	Media          []IncomingMedia
	CreatedAt      time.Time
	EditedAt       *time.Time // 可选：该消息在 Telegram 中最近一次编辑时间
}

// MessageEditEvent 是 MTProto 实时收到的消息编辑事件（单聊、普通群或超级群）。
type MessageEditEvent struct {
	ScopeKey  string
	MessageID int
	Text      string
	EditedAt  time.Time
}

// MessageDeleteEvent 是 MTProto 实时收到的消息删除事件（单聊/普通群按 ScopeKey="account" 定位，超级群按 "channel:<id>" 定位）。
type MessageDeleteEvent struct {
	ScopeKey   string
	MessageIDs []int
}

// LoginDriver 封装一次交互式登录（扫码或手机号）的后台 MTProto 生命周期，支持在测试中替换模拟实现。
type LoginDriver interface {
	State() LoginState
	SubmitCode(ctx context.Context, code string) (LoginState, error)
	SubmitPassword(ctx context.Context, password string) (LoginState, error)
	Close()
}

// LiveClient 封装单个已连接 Telegram 个人号的 MTProto 操作，供同步对话列表、静音状态、群机器人命令、按需分页拉历史、媒体下载、发送、编辑与删除消息使用。
type LiveClient interface {
	ListDialogs(ctx context.Context, limit int) ([]DialogEntry, error)
	FetchHistory(ctx context.Context, peer Peer, offsetID int, limit int) ([]IncomingMessage, error)
	ListGroupBotCommands(ctx context.Context, peer Peer) ([]conversation.ExternalBotCommand, error)
	DownloadMedia(ctx context.Context, ref string, maxBytes int64) (*channel.FetchedMedia, error)
	SendText(ctx context.Context, peer Peer, text string, replyToMsgID int, randomID int64) (int, error)
	SendMedia(ctx context.Context, peer Peer, att channel.Attachment, data io.Reader, caption string, replyToMsgID int, randomID int64) (int, error)
	EditMessage(ctx context.Context, peer Peer, msgID int, text string) (time.Time, error)
	DeleteMessages(ctx context.Context, peer Peer, msgIDs []int, revoke bool) error
	GetNotifyDefaults(ctx context.Context) (NotifyDefaults, error)
	GetPeerMuteState(ctx context.Context, peer Peer) (MuteState, error)
	SetPeerMuted(ctx context.Context, peer Peer, muted bool) error
}

// AccountCallbacks 是长连接运行期间由 MTProto 后端回调的实时事件钩子。
type AccountCallbacks struct {
	OnMessage         func(context.Context, IncomingMessage) error
	OnMessageEdited   func(context.Context, MessageEditEvent) error
	OnMessagesDeleted func(context.Context, MessageDeleteEvent) error
	OnNotify          func(context.Context, NotifyUpdate) error
	OnBotCommands     func(context.Context, string)
	OnReady           func(LiveClient)
}

// Backend 抽象底层 MTProto 运行时，默认使用纯 Go 的 GotdBackend（github.com/gotd/td）。
type Backend interface {
	StartPhoneLogin(ctx context.Context, cfg MTProtoConfig, phone string) (LoginDriver, error)
	StartQRLogin(ctx context.Context, cfg MTProtoConfig) (LoginDriver, error)
	RunAccount(ctx context.Context, cfg MTProtoConfig, storage session.Storage, cb AccountCallbacks) error
	RunOneShot(ctx context.Context, cfg MTProtoConfig, storage session.Storage, fn func(context.Context, LiveClient) error) error
}

// GotdBackend 是基于纯 Go github.com/gotd/td 的默认 MTProto 实现。
type GotdBackend struct{}

// NewGotdBackend 返回纯 Go MTProto 后端。
func NewGotdBackend() Backend { return GotdBackend{} }

// gotdOptions 按 MTProtoConfig 构造 gotd.Options；配置了 SOCKS5 代理时通过 DialTelegram 拨号。
func gotdOptions(cfg MTProtoConfig, storage session.Storage, handler gotd.UpdateHandler, noUpdates bool) gotd.Options {
	opts := gotd.Options{
		SessionStorage: storage,
		UpdateHandler:  handler,
		NoUpdates:      noUpdates,
	}
	if proxyURL := strings.TrimSpace(cfg.ProxyURL); proxyURL != "" {
		opts.Resolver = dcs.Plain(dcs.PlainOptions{
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return DialTelegram(ctx, proxyURL, network, addr)
			},
		})
	}
	return opts
}

// StartPhoneLogin 启动后台 MTProto 客户端并向手机号 phone 发送登录验证码。
func (GotdBackend) StartPhoneLogin(ctx context.Context, cfg MTProtoConfig, phone string) (LoginDriver, error) {
	d := newGotdLoginDriver(cfg, LoginModePhone, phone)
	if err := d.waitInitial(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// StartQRLogin 启动后台 MTProto 客户端并生成首个扫码登录二维码。
func (GotdBackend) StartQRLogin(ctx context.Context, cfg MTProtoConfig) (LoginDriver, error) {
	d := newGotdLoginDriver(cfg, LoginModeQR, "")
	if err := d.waitInitial(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// RunAccount 为已授权的 Telegram 个人号建立长连接，监听 1:1 单聊与群聊新消息及通知静音设置变更并保持 LiveClient 可用。
// 通过 updates.Manager 维护 pts/qts/channel pts，重连时从服务端补齐离线期间遗漏的更新。
func (GotdBackend) RunAccount(ctx context.Context, cfg MTProtoConfig, storage session.Storage, cb AccountCallbacks) error {
	var selfID atomic.Int64
	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		if cb.OnMessage == nil {
			return nil
		}
		msg, ok := parseTGMessage(u.Message, e, selfID.Load(), true)
		if !ok {
			return nil
		}
		return cb.OnMessage(ctx, msg)
	})
	dispatcher.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		if cb.OnMessage == nil {
			return nil
		}
		msg, ok := parseTGMessage(u.Message, e, selfID.Load(), true)
		if !ok {
			return nil
		}
		return cb.OnMessage(ctx, msg)
	})
	dispatcher.OnEditMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateEditMessage) error {
		if cb.OnMessageEdited == nil {
			return nil
		}
		ev, ok := parseTGEditEvent(u.Message)
		if !ok {
			return nil
		}
		return cb.OnMessageEdited(ctx, ev)
	})
	dispatcher.OnEditChannelMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateEditChannelMessage) error {
		if cb.OnMessageEdited == nil {
			return nil
		}
		ev, ok := parseTGEditEvent(u.Message)
		if !ok {
			return nil
		}
		return cb.OnMessageEdited(ctx, ev)
	})
	dispatcher.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		if cb.OnMessagesDeleted == nil || len(u.Messages) == 0 {
			return nil
		}
		return cb.OnMessagesDeleted(ctx, MessageDeleteEvent{
			ScopeKey:   "account",
			MessageIDs: u.Messages,
		})
	})
	dispatcher.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if cb.OnMessagesDeleted == nil || len(u.Messages) == 0 {
			return nil
		}
		return cb.OnMessagesDeleted(ctx, MessageDeleteEvent{
			ScopeKey:   channelScopeKey(u.ChannelID),
			MessageIDs: u.Messages,
		})
	})
	dispatcher.OnNotifySettings(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNotifySettings) error {
		if cb.OnNotify == nil {
			return nil
		}
		upd, ok := parseNotifyUpdate(u, time.Now().UTC())
		if !ok {
			return nil
		}
		return cb.OnNotify(ctx, upd)
	})
	dispatcher.OnBotCommands(func(ctx context.Context, _ tg.Entities, u *tg.UpdateBotCommands) error {
		if cb.OnBotCommands == nil || u == nil || u.Peer == nil {
			return nil
		}
		if extChatID, _, _, ok := peerKeyFromTG(u.Peer); ok {
			cb.OnBotCommands(ctx, extChatID)
		}
		return nil
	})

	gaps := updates.New(updates.Config{
		Handler: dispatcher,
	})
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, storage, gaps, false))
	err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return errors.Wrap(err, "check telegram auth status")
		}
		if !status.Authorized {
			return ErrNotConnected.New()
		}
		self, err := client.Self(ctx)
		if err != nil {
			return errors.Wrap(err, "get telegram self")
		}
		selfID.Store(self.ID)
		if cb.OnReady != nil {
			cb.OnReady(&gotdLiveClient{api: client.API(), selfID: self.ID})
		}
		return gaps.Run(ctx, client.API(), self.ID, updates.AuthOptions{
			Forget: false,
		})
	})
	if isAuthRevokedError(err) {
		return ErrNotConnected.Wrap(err)
	}
	return err
}

// RunOneShot 用已保存的会话临时连接 Telegram 执行一次操作（用于无 NATS 的单进程模式复用）。
func (GotdBackend) RunOneShot(ctx context.Context, cfg MTProtoConfig, storage session.Storage, fn func(context.Context, LiveClient) error) error {
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, storage, nil, true))
	err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return errors.Wrap(err, "check telegram auth status")
		}
		if !status.Authorized {
			return ErrNotConnected.New()
		}
		self, _ := client.Self(ctx)
		var sid int64
		if self != nil {
			sid = self.ID
		}
		return fn(ctx, &gotdLiveClient{api: client.API(), selfID: sid})
	})
	if isAuthRevokedError(err) {
		return ErrNotConnected.Wrap(err)
	}
	return err
}

// gotdLoginDriver 在单个长生命周期 MTProto 连接中驱动扫码或手机号登录（含 2FA），保证 DC 迁移与会话一致性。
type gotdLoginDriver struct {
	cancel     context.CancelFunc
	storage    *memSessionStorage
	readyCh    chan error
	codeCh     chan codeSubmission
	passwordCh chan passwordSubmission

	mu    sync.RWMutex
	state LoginState
}

type codeSubmission struct {
	code string
	resp chan submitResult
}

type passwordSubmission struct {
	password string
	resp     chan submitResult
}

type submitResult struct {
	state LoginState
	err   error
}

func newGotdLoginDriver(cfg MTProtoConfig, mode LoginMode, phone string) *gotdLoginDriver {
	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	d := &gotdLoginDriver{
		cancel:     cancel,
		storage:    &memSessionStorage{},
		readyCh:    make(chan error, 1),
		codeCh:     make(chan codeSubmission, 1),
		passwordCh: make(chan passwordSubmission, 1),
	}
	go d.run(runCtx, cfg, mode, phone)
	return d
}

func (d *gotdLoginDriver) waitInitial(ctx context.Context) error {
	select {
	case err := <-d.readyCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *gotdLoginDriver) signalReady(err error) {
	select {
	case d.readyCh <- err:
	default:
	}
}

func (d *gotdLoginDriver) setState(fn func(*LoginState)) LoginState {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(&d.state)
	return d.state
}

func (d *gotdLoginDriver) State() LoginState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state
}

func (d *gotdLoginDriver) Close() { d.cancel() }

func (d *gotdLoginDriver) SubmitCode(ctx context.Context, code string) (LoginState, error) {
	resp := make(chan submitResult, 1)
	select {
	case d.codeCh <- codeSubmission{code: strings.TrimSpace(code), resp: resp}:
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
	select {
	case r := <-resp:
		return r.state, r.err
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
}

func (d *gotdLoginDriver) SubmitPassword(ctx context.Context, password string) (LoginState, error) {
	resp := make(chan submitResult, 1)
	select {
	case d.passwordCh <- passwordSubmission{password: password, resp: resp}:
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
	select {
	case r := <-resp:
		return r.state, r.err
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
}

func (d *gotdLoginDriver) run(ctx context.Context, cfg MTProtoConfig, mode LoginMode, phone string) {
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, d.storage, dispatcher, false))
	err := client.Run(ctx, func(ctx context.Context) error {
		if mode == LoginModeQR {
			return d.runQR(ctx, client, cfg.APIID, cfg.APIHash, loggedIn)
		}
		return d.runPhone(ctx, client, phone)
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("telegram account login ended with error", "mode", mode, "error", err)
		d.setState(func(s *LoginState) {
			if s.Step != StepConnected {
				s.Step = StepFailed
				s.Error = err.Error()
			}
		})
		d.signalReady(err)
	}
}

func (d *gotdLoginDriver) runQR(ctx context.Context, client *gotd.Client, appID int, appHash string, loggedIn qrlogin.LoggedIn) error {
	qrAuth := qrlogin.NewQR(client.API(), appID, appHash, qrlogin.Options{})
	authorized, err := qrAuth.Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
		dataURL, encErr := encodeQRDataURL(token)
		if encErr != nil {
			return encErr
		}
		exp := token.Expires()
		d.setState(func(s *LoginState) {
			s.Step = StepAwaitingQR
			s.QRDataURL = dataURL
			s.QRExpiresAt = &exp
			s.Error = ""
		})
		d.signalReady(nil)
		return nil
	})
	if err != nil {
		if errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
			return d.finishPassword(ctx, client)
		}
		return err
	}
	d.finishAuthorized(authorized, "")
	return nil
}

func (d *gotdLoginDriver) runPhone(ctx context.Context, client *gotd.Client, phone string) error {
	sent, err := client.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		return errors.Wrap(err, "send telegram login code")
	}
	sentCode, ok := sent.(*tg.AuthSentCode)
	if !ok {
		return errors.New("telegram login code already confirmed")
	}
	codeHash := sentCode.PhoneCodeHash
	d.setState(func(s *LoginState) {
		s.Step = StepAwaitingCode
		s.Error = ""
	})
	d.signalReady(nil)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sub := <-d.codeCh:
			authorized, err := client.Auth().SignIn(ctx, phone, sub.code, codeHash)
			if err != nil {
				if errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
					hint := loadPasswordHint(ctx, client.API())
					st := d.setState(func(s *LoginState) {
						s.Step = StepAwaitingPassword
						s.PasswordHint = hint
						s.Error = ""
					})
					sub.resp <- submitResult{state: st}
					return d.waitPasswordLoop(ctx, client, phone)
				}
				st := d.setState(func(s *LoginState) { s.Error = err.Error() })
				sub.resp <- submitResult{state: st, err: ErrLoginFailed.Wrap(err)}
				continue
			}
			st := d.finishAuthorized(authorized, phone)
			sub.resp <- submitResult{state: st}
			return nil
		}
	}
}

func (d *gotdLoginDriver) finishPassword(ctx context.Context, client *gotd.Client) error {
	hint := loadPasswordHint(ctx, client.API())
	d.setState(func(s *LoginState) {
		s.Step = StepAwaitingPassword
		s.PasswordHint = hint
		s.Error = ""
	})
	return d.waitPasswordLoop(ctx, client, "")
}

func (d *gotdLoginDriver) waitPasswordLoop(ctx context.Context, client *gotd.Client, phone string) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sub := <-d.passwordCh:
			authorized, err := client.Auth().Password(ctx, sub.password)
			if err != nil {
				st := d.setState(func(s *LoginState) { s.Error = err.Error() })
				sub.resp <- submitResult{state: st, err: ErrLoginFailed.Wrap(err)}
				continue
			}
			st := d.finishAuthorized(authorized, phone)
			sub.resp <- submitResult{state: st}
			return nil
		}
	}
}

func (d *gotdLoginDriver) finishAuthorized(authorized *tg.AuthAuthorization, fallbackPhone string) LoginState {
	prof := TelegramProfile{Phone: fallbackPhone}
	if u, ok := authorized.User.AsNotEmpty(); ok {
		prof.UserID = u.ID
		prof.Username = u.Username
		if u.Phone != "" {
			prof.Phone = u.Phone
		}
		prof.DisplayName = formatUserName(u)
	}
	raw := d.storage.Bytes()
	return d.setState(func(s *LoginState) {
		s.Step = StepConnected
		s.Profile = prof
		s.SessionData = raw
		s.QRDataURL = ""
		s.Error = ""
	})
}

func loadPasswordHint(ctx context.Context, api *tg.Client) string {
	pw, err := api.AccountGetPassword(ctx)
	if err != nil {
		return ""
	}
	return pw.Hint
}

func encodeQRDataURL(token qrlogin.Token) (string, error) {
	code, err := qr.Encode(token.URL(), qr.M)
	if err != nil {
		return "", errors.Wrap(err, "render telegram qr image")
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()), nil
}

// gotdLiveClient 实现 LiveClient，直接通过 MTProto tg.Client 读取对话列表、分页拉取历史、下载媒体与发送文字/媒体消息。
type gotdLiveClient struct {
	api    *tg.Client
	selfID int64
}

// ListDialogs 按分页拉取最多 limit 条 1:1 单聊与超级群/普通群对话（自动排除单向广播频道、Bot、Saved Messages 与官方系统号），
// 同时提取每个对话的最新一条消息用于无感列表预览与排序。
func (c *gotdLiveClient) ListDialogs(ctx context.Context, limit int) ([]DialogEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 300 {
		limit = 300
	}
	const pageSize = 100

	var offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
	var offsetDate, offsetID int
	seen := map[string]bool{}
	out := make([]DialogEntry, 0, min(limit, pageSize))
	now := time.Now().UTC()

	for len(out) < limit {
		batch := min(pageSize, limit-len(out))
		res, err := c.api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetDate: offsetDate,
			OffsetID:   offsetID,
			OffsetPeer: offsetPeer,
			Limit:      batch,
		})
		if err != nil {
			return nil, wrapTGError(err, "telegram get dialogs")
		}
		var dialogs []tg.DialogClass
		var messages []tg.MessageClass
		var users []tg.UserClass
		var chats []tg.ChatClass
		switch d := res.(type) {
		case *tg.MessagesDialogs:
			dialogs, messages, users, chats = d.Dialogs, d.Messages, d.Users, d.Chats
		case *tg.MessagesDialogsSlice:
			dialogs, messages, users, chats = d.Dialogs, d.Messages, d.Users, d.Chats
		default:
			return out, nil
		}
		if len(dialogs) == 0 {
			break
		}

		msgDates := map[int]int{}
		msgByPeerAndID := map[string]tg.MessageClass{}
		for _, mc := range messages {
			switch m := mc.(type) {
			case *tg.Message:
				msgDates[m.ID] = m.Date
				if k, _, _, ok := peerKeyFromTG(m.PeerID); ok {
					msgByPeerAndID[formatExternalMessageID(k, m.ID)] = m
				}
			case *tg.MessageService:
				msgDates[m.ID] = m.Date
			}
		}
		entities := tg.Entities{
			Users:    map[int64]*tg.User{},
			Chats:    map[int64]*tg.Chat{},
			Channels: map[int64]*tg.Channel{},
		}
		for _, uc := range users {
			if u, ok := uc.(*tg.User); ok {
				entities.Users[u.ID] = u
			}
		}
		for _, cc := range chats {
			switch ch := cc.(type) {
			case *tg.Chat:
				entities.Chats[ch.ID] = ch
			case *tg.Channel:
				entities.Channels[ch.ID] = ch
			}
		}

		var lastPeer tg.InputPeerClass
		var lastMsgID, lastDate int
		for _, dc := range dialogs {
			dlg, ok := dc.(*tg.Dialog)
			if !ok {
				continue
			}
			lastMsgID = dlg.TopMessage
			if dt, ok := msgDates[dlg.TopMessage]; ok {
				lastDate = dt
			}
			var peer Peer
			var include bool
			switch p := dlg.Peer.(type) {
			case *tg.PeerUser:
				u, ok := entities.Users[p.UserID]
				if !ok {
					continue
				}
				lastPeer = &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}
				if u.Self || u.ID == c.selfID || u.Bot || u.Deleted || u.ID == telegramServiceUserID {
					continue
				}
				peer = Peer{
					ExternalChatID: formatPeerKey("user", u.ID),
					PeerType:       "user",
					PeerID:         u.ID,
					AccessHash:     AccessHash(u.AccessHash),
					Title:          formatUserName(u),
					Username:       u.Username,
					IsGroup:        false,
				}
				include = true
			case *tg.PeerChat:
				ch, ok := entities.Chats[p.ChatID]
				if !ok {
					continue
				}
				lastPeer = &tg.InputPeerChat{ChatID: ch.ID}
				if ch.Deactivated || ch.Left {
					continue
				}
				peer = Peer{
					ExternalChatID: formatPeerKey("chat", ch.ID),
					PeerType:       "chat",
					PeerID:         ch.ID,
					Title:          ch.Title,
					IsGroup:        true,
				}
				include = true
			case *tg.PeerChannel:
				ch, ok := entities.Channels[p.ChannelID]
				if !ok {
					continue
				}
				lastPeer = &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
				// 仅同步群聊（Megagroup），忽略单向广播频道
				if !ch.Megagroup || ch.Left {
					continue
				}
				peer = Peer{
					ExternalChatID: formatPeerKey("channel", ch.ID),
					PeerType:       "channel",
					PeerID:         ch.ID,
					AccessHash:     AccessHash(ch.AccessHash),
					Title:          ch.Title,
					Username:       ch.Username,
					IsGroup:        true,
				}
				include = true
			}
			if !include || seen[peer.ExternalChatID] {
				continue
			}
			seen[peer.ExternalChatID] = true
			entry := DialogEntry{
				Peer:       peer,
				NotifyMute: parseMuteState(dlg.NotifySettings, now),
			}
			if dt, ok := msgDates[dlg.TopMessage]; ok && dt > 0 {
				t := time.Unix(int64(dt), 0).UTC()
				entry.LastMessageAt = &t
			}
			if mc, ok := msgByPeerAndID[formatExternalMessageID(peer.ExternalChatID, dlg.TopMessage)]; ok {
				if parsed, ok := parseTGMessage(mc, entities, c.selfID, false); ok {
					parsed.ExternalChatID = peer.ExternalChatID
					parsed.Peer = peer
					entry.LastMessage = &parsed
				}
			}
			out = append(out, entry)
		}
		if len(dialogs) < batch || lastPeer == nil || (lastDate == offsetDate && lastMsgID == offsetID) {
			break
		}
		offsetPeer = lastPeer
		offsetID = lastMsgID
		offsetDate = lastDate
	}
	return out, nil
}

// FetchHistory 拉取指定对端早于 offsetID 的最多 limit 条历史消息（offsetID 为 0 时拉取最新一页），按时间从旧到新返回。
func (c *gotdLiveClient) FetchHistory(ctx context.Context, peer Peer, offsetID int, limit int) ([]IncomingMessage, error) {
	if limit <= 0 || limit > 50 {
		limit = 30
	}
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return nil, err
	}
	res, err := c.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:     inputPeer,
		OffsetID: offsetID,
		Limit:    limit,
	})
	if err != nil {
		return nil, wrapTGError(err, "telegram get history")
	}
	var msgs []tg.MessageClass
	var users []tg.UserClass
	var chats []tg.ChatClass
	switch m := res.(type) {
	case *tg.MessagesMessages:
		msgs, users, chats = m.Messages, m.Users, m.Chats
	case *tg.MessagesMessagesSlice:
		msgs, users, chats = m.Messages, m.Users, m.Chats
	case *tg.MessagesChannelMessages:
		msgs, users, chats = m.Messages, m.Users, m.Chats
	default:
		return nil, nil
	}

	entities := tg.Entities{
		Users:    map[int64]*tg.User{},
		Chats:    map[int64]*tg.Chat{},
		Channels: map[int64]*tg.Channel{},
	}
	for _, uc := range users {
		if u, ok := uc.(*tg.User); ok {
			entities.Users[u.ID] = u
		}
	}
	for _, cc := range chats {
		switch ch := cc.(type) {
		case *tg.Chat:
			entities.Chats[ch.ID] = ch
		case *tg.Channel:
			entities.Channels[ch.ID] = ch
		}
	}

	// MTProto 历史消息按时间倒序返回，反转为时间升序返回
	out := make([]IncomingMessage, 0, len(msgs))
	for i := len(msgs) - 1; i >= 0; i-- {
		parsed, ok := parseTGMessage(msgs[i], entities, c.selfID, false)
		if !ok {
			continue
		}
		parsed.ExternalChatID = peer.ExternalChatID
		parsed.Peer = peer
		out = append(out, parsed)
	}
	return out, nil
}

// ListGroupBotCommands 读取普通群或超级群的完整群信息，并提取群内所有机器人的可用斜杠命令列表。
func (c *gotdLiveClient) ListGroupBotCommands(ctx context.Context, peer Peer) ([]conversation.ExternalBotCommand, error) {
	var full *tg.MessagesChatFull
	var err error
	switch peer.PeerType {
	case "chat":
		full, err = c.api.MessagesGetFullChat(ctx, peer.PeerID)
		if err != nil {
			return nil, wrapTGError(err, "telegram get full chat")
		}
	case "channel":
		inputCh, chErr := peer.toInputChannel()
		if chErr != nil {
			return nil, chErr
		}
		full, err = c.api.ChannelsGetFullChannel(ctx, inputCh)
		if err != nil {
			return nil, wrapTGError(err, "telegram get full channel")
		}
	default:
		return nil, nil
	}
	return parseGroupBotCommands(full), nil
}

// parseGroupBotCommands 从 MTProto MessagesChatFull 中解析群内机器人的命令目录与所属机器人资料。
func parseGroupBotCommands(full *tg.MessagesChatFull) []conversation.ExternalBotCommand {
	if full == nil || full.FullChat == nil {
		return nil
	}
	var botInfos []tg.BotInfo
	switch fc := full.FullChat.(type) {
	case *tg.ChatFull:
		botInfos = fc.BotInfo
	case *tg.ChannelFull:
		botInfos = fc.BotInfo
	default:
		return nil
	}
	if len(botInfos) == 0 {
		return nil
	}
	usersByID := make(map[int64]*tg.User, len(full.Users))
	for _, uc := range full.Users {
		if u, ok := uc.(*tg.User); ok && u != nil {
			usersByID[u.ID] = u
		}
	}
	var out []conversation.ExternalBotCommand
	for _, bi := range botInfos {
		if len(bi.Commands) == 0 {
			continue
		}
		botID := formatPeerKey("user", bi.UserID)
		botName := "Bot"
		var botUsername string
		if u, ok := usersByID[bi.UserID]; ok {
			botName = formatUserName(u)
			botUsername = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
		}
		for _, bc := range bi.Commands {
			cmd := strings.TrimPrefix(strings.TrimSpace(bc.Command), "/")
			if cmd == "" {
				continue
			}
			out = append(out, conversation.ExternalBotCommand{
				Command:     cmd,
				Description: strings.TrimSpace(bc.Description),
				BotID:       botID,
				BotName:     botName,
				BotUsername: botUsername,
			})
		}
	}
	return out
}

// mediaRef 是保存在 IncomingAttachment.SourceRef 中的 MTProto 文件下载定位信息。
type mediaRef struct {
	Kind        string `json:"k"`
	ID          int64  `json:"id"`
	AccessHash  int64  `json:"ah"`
	FileRef     []byte `json:"fr,omitempty"`
	ThumbSize   string `json:"ts,omitempty"`
	Filename    string `json:"fn,omitempty"`
	ContentType string `json:"ct,omitempty"`
	Size        int64  `json:"sz,omitempty"`
}

func encodeMediaRef(r mediaRef) string {
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeMediaRef(raw string) (mediaRef, error) {
	var r mediaRef
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return r, channel.ErrMediaUnavailable.New()
	}
	if err := json.Unmarshal(b, &r); err != nil || r.ID == 0 {
		return r, channel.ErrMediaUnavailable.New()
	}
	return r, nil
}

// limitedWriter 限制单次媒体流写入的字节上限，超过 maxBytes 时立刻终止下载并返回 channel.ErrMediaTooLarge。
type limitedWriter struct {
	w        io.Writer
	written  int64
	maxBytes int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.maxBytes > 0 && l.written+int64(len(p)) > l.maxBytes {
		return 0, channel.ErrMediaTooLarge.New()
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	return n, err
}

const (
	// parallelDownloadMinSize 是启用 MTProto 多线程并发分块下载的文件体积阈值（2 MiB）。
	parallelDownloadMinSize = 2 << 20
	// parallelDownloadThreads 是单文件 MTProto 并发下载协程数，在加速传输与避免触发 FLOOD_WAIT 之间取得平衡。
	parallelDownloadThreads = 4
	// maxParallelReorderBytes 是乱序重组窗口允许缓存的最大字节数，防止极端网络抖动撑大内存。
	maxParallelReorderBytes = 32 << 20
)

// orderedPipeWriter 实现 io.WriterAt，将 gotd 并行下载乱序到达的块按偏移量重组并顺序写入底层 io.Writer。
// gotd 的 parallel 写入循环在单协程内串行调用 WriteAt，因此本实现在 WriteAt 中缓存在途乱序块并立即刷出已连续的块。
type orderedPipeWriter struct {
	w          io.Writer
	nextOffset int64
	maxBytes   int64
	pending    map[int64][]byte
	buffered   int64
}

// WriteAt 将偏移 off 处的分块 p 按序刷出到底层写入器，乱序块暂存于 pending 直到前驱块到达。
func (o *orderedPipeWriter) WriteAt(p []byte, off int64) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if off < o.nextOffset {
		return 0, errors.Newf("tgaccount: overlapping download offset %d < %d", off, o.nextOffset)
	}
	if o.maxBytes > 0 && off+int64(n) > o.maxBytes {
		return 0, channel.ErrMediaTooLarge.New()
	}
	if off == o.nextOffset {
		if _, err := o.w.Write(p); err != nil {
			return 0, err
		}
		o.nextOffset += int64(n)
		for {
			chunk, ok := o.pending[o.nextOffset]
			if !ok {
				break
			}
			delete(o.pending, o.nextOffset)
			o.buffered -= int64(len(chunk))
			if _, err := o.w.Write(chunk); err != nil {
				return 0, err
			}
			o.nextOffset += int64(len(chunk))
		}
		return n, nil
	}
	if o.buffered+int64(n) > maxParallelReorderBytes {
		return 0, errors.New("tgaccount: parallel download reorder buffer exceeded")
	}
	if o.pending == nil {
		o.pending = make(map[int64][]byte, parallelDownloadThreads*2)
	}
	cp := make([]byte, n)
	copy(cp, p)
	o.pending[off] = cp
	o.buffered += int64(n)
	return n, nil
}

// CheckComplete 核对所有乱序块都已按序刷出，没有残留空洞。
func (o *orderedPipeWriter) CheckComplete() error {
	if len(o.pending) > 0 {
		return errors.New("tgaccount: incomplete parallel download with gap")
	}
	return nil
}

// DownloadMedia 根据编码的 MTProto mediaRef 流式下载图片或文档附件正文。
// 超过 2 MiB 的大文件自动启用多线程分块并发下载并通过有序窗口流式喂给下游，小文件保持单流零开销。
func (c *gotdLiveClient) DownloadMedia(ctx context.Context, ref string, maxBytes int64) (*channel.FetchedMedia, error) {
	mr, err := decodeMediaRef(ref)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && mr.Size > maxBytes {
		return nil, channel.ErrMediaTooLarge.New()
	}
	var loc tg.InputFileLocationClass
	switch mr.Kind {
	case "photo":
		loc = &tg.InputPhotoFileLocation{
			ID:            mr.ID,
			AccessHash:    mr.AccessHash,
			FileReference: mr.FileRef,
			ThumbSize:     mr.ThumbSize,
		}
	case "doc":
		loc = &tg.InputDocumentFileLocation{
			ID:            mr.ID,
			AccessHash:    mr.AccessHash,
			FileReference: mr.FileRef,
			ThumbSize:     mr.ThumbSize,
		}
	default:
		return nil, channel.ErrMediaUnavailable.New()
	}

	pr, pw := io.Pipe()
	go func() {
		b := downloader.NewDownloader().Download(c.api, loc)
		if mr.Size > 0 {
			b = b.WithSize(mr.Size)
		}
		var dlErr error
		if mr.Size >= parallelDownloadMinSize {
			ow := &orderedPipeWriter{w: pw, maxBytes: maxBytes}
			_, dlErr = b.WithThreads(parallelDownloadThreads).Parallel(ctx, ow)
			if dlErr == nil {
				dlErr = ow.CheckComplete()
			}
		} else {
			lw := &limitedWriter{w: pw, maxBytes: maxBytes}
			_, dlErr = b.Stream(ctx, lw)
		}
		if dlErr != nil {
			if tgerr.Is(dlErr, "FILE_REFERENCE_EXPIRED", "FILE_ID_INVALID", "LOCATION_INVALID") {
				dlErr = channel.ErrMediaUnavailable.Wrap(dlErr)
			}
			_ = pw.CloseWithError(dlErr)
			return
		}
		_ = pw.Close()
	}()

	size := mr.Size
	if size <= 0 {
		size = -1
	}
	return &channel.FetchedMedia{
		Body:        pr,
		Filename:    mr.Filename,
		ContentType: mr.ContentType,
		Size:        size,
	}, nil
}

func (c *gotdLiveClient) SendText(ctx context.Context, peer Peer, text string, replyToMsgID int, randomID int64) (int, error) {
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return 0, err
	}
	if randomID == 0 {
		randomID = randomInt64()
	}
	req := &tg.MessagesSendMessageRequest{
		Peer:     inputPeer,
		Message:  text,
		RandomID: randomID,
	}
	if replyToMsgID > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyToMsgID})
	}
	upd, err := c.api.MessagesSendMessage(ctx, req)
	if err != nil {
		return 0, wrapTGError(err, "telegram send message")
	}
	return extractMessageID(upd), nil
}

func (c *gotdLiveClient) SendMedia(ctx context.Context, peer Peer, att channel.Attachment, data io.Reader, caption string, replyToMsgID int, randomID int64) (int, error) {
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return 0, err
	}
	filename := att.Filename
	if filename == "" {
		filename = "attachment"
	}
	uploaded, err := uploader.NewUploader(c.api).FromReader(ctx, filename, data)
	if err != nil {
		return 0, wrapTGError(err, "telegram upload media")
	}
	var media tg.InputMediaClass
	if att.Kind == "image" {
		media = &tg.InputMediaUploadedPhoto{File: uploaded}
	} else {
		mimeType := att.ContentType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		media = &tg.InputMediaUploadedDocument{
			File:       uploaded,
			MimeType:   mimeType,
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: filename}},
		}
	}
	if randomID == 0 {
		randomID = randomInt64()
	}
	req := &tg.MessagesSendMediaRequest{
		Peer:     inputPeer,
		Media:    media,
		Message:  caption,
		RandomID: randomID,
	}
	if replyToMsgID > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyToMsgID})
	}
	upd, err := c.api.MessagesSendMedia(ctx, req)
	if err != nil {
		return 0, wrapTGError(err, "telegram send media")
	}
	return extractMessageID(upd), nil
}

// EditMessage 调用 MTProto messages.editMessage 原地修改指定消息的正文或媒体说明，返回远端编辑时间。
func (c *gotdLiveClient) EditMessage(ctx context.Context, peer Peer, msgID int, text string) (time.Time, error) {
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return time.Time{}, err
	}
	req := &tg.MessagesEditMessageRequest{
		Peer: inputPeer,
		ID:   msgID,
	}
	req.SetMessage(text)
	upd, err := c.api.MessagesEditMessage(ctx, req)
	if err != nil {
		if tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
			return time.Now().UTC(), nil
		}
		if tgerr.Is(err, "MESSAGE_EDIT_TIME_EXPIRED") {
			return time.Time{}, channel.ErrEditExpired.Wrap(err)
		}
		if tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED") || tgerr.Is(err, "CHAT_ADMIN_REQUIRED") || tgerr.Is(err, "MESSAGE_ID_INVALID") {
			return time.Time{}, channel.ErrEditForbidden.Wrap(err)
		}
		return time.Time{}, wrapTGError(err, "telegram edit message")
	}
	return extractEditDate(upd), nil
}

// DeleteMessages 调用 MTProto 删除指定消息列表：超级群/频道调用 channels.deleteMessages（全局删除），单聊/普通群调用 messages.deleteMessages（按 revoke 控制是否双向删除）。
func (c *gotdLiveClient) DeleteMessages(ctx context.Context, peer Peer, msgIDs []int, revoke bool) error {
	if len(msgIDs) == 0 {
		return nil
	}
	var err error
	if peer.PeerType == "channel" {
		inputCh, chErr := peer.toInputChannel()
		if chErr != nil {
			return chErr
		}
		_, err = c.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: inputCh,
			ID:      msgIDs,
		})
	} else {
		_, err = c.api.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
			Revoke: revoke,
			ID:     msgIDs,
		})
	}
	if err != nil {
		if tgerr.Is(err, "MESSAGE_ID_INVALID") {
			return nil
		}
		if tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") || tgerr.Is(err, "CHAT_ADMIN_REQUIRED") || tgerr.Is(err, "CHANNEL_PRIVATE") {
			return channel.ErrDeleteForbidden.Wrap(err)
		}
		return wrapTGError(err, "telegram delete messages")
	}
	return nil
}

// GetNotifyDefaults 拉取账号在 Telegram 官方客户端中的全局私聊与群聊默认通知静音设置。
func (c *gotdLiveClient) GetNotifyDefaults(ctx context.Context) (NotifyDefaults, error) {
	now := time.Now().UTC()
	users, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyUsers{})
	if err != nil {
		return NotifyDefaults{}, wrapTGError(err, "telegram get users notify settings")
	}
	chats, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyChats{})
	if err != nil {
		return NotifyDefaults{}, wrapTGError(err, "telegram get chats notify settings")
	}
	return NotifyDefaults{
		UsersMuted: parseMuteState(*users, now) == MuteMuted,
		ChatsMuted: parseMuteState(*chats, now) == MuteMuted,
	}, nil
}

// GetPeerMuteState 拉取指定单聊或群聊对端在 Telegram 中的三态静音覆写设置。
func (c *gotdLiveClient) GetPeerMuteState(ctx context.Context, peer Peer) (MuteState, error) {
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return MuteDefault, err
	}
	ns, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyPeer{Peer: inputPeer})
	if err != nil {
		return MuteDefault, wrapTGError(err, "telegram get peer notify settings")
	}
	return parseMuteState(*ns, time.Now().UTC()), nil
}

// SetPeerMuted 将指定单聊或群聊对端的静音状态写回 Telegram 官方客户端（静音时设为永久静音，取消静音时显式开启提醒）。
func (c *gotdLiveClient) SetPeerMuted(ctx context.Context, peer Peer, muted bool) error {
	inputPeer, err := peer.toInputPeer()
	if err != nil {
		return err
	}
	var settings tg.InputPeerNotifySettings
	if muted {
		settings.SetSilent(true)
		settings.SetMuteUntil(math.MaxInt32)
	} else {
		settings.SetSilent(false)
		settings.SetMuteUntil(0)
	}
	_, err = c.api.AccountUpdateNotifySettings(ctx, &tg.AccountUpdateNotifySettingsRequest{
		Peer:     &tg.InputNotifyPeer{Peer: inputPeer},
		Settings: settings,
	})
	if err != nil {
		return wrapTGError(err, "telegram update notify settings")
	}
	return nil
}

// parseMuteState 将 MTProto PeerNotifySettings 解析为三态静音覆写值：
// 显式静音或处于有效 mute_until 期内返回 MuteMuted，显式关闭或已取消返回 MuteUnmuted，未覆写时返回 MuteDefault。
func parseMuteState(ns tg.PeerNotifySettings, now time.Time) MuteState {
	if silent, ok := ns.GetSilent(); ok {
		if silent {
			return MuteMuted
		}
		if until, ok := ns.GetMuteUntil(); ok && int64(until) > now.Unix() {
			return MuteMuted
		}
		return MuteUnmuted
	}
	if until, ok := ns.GetMuteUntil(); ok {
		if int64(until) > now.Unix() {
			return MuteMuted
		}
		return MuteUnmuted
	}
	return MuteDefault
}

// parseNotifyUpdate 将 MTProto UpdateNotifySettings 解析为单对话或全局默认静音变更事件。
func parseNotifyUpdate(u *tg.UpdateNotifySettings, now time.Time) (NotifyUpdate, bool) {
	if u == nil || u.Peer == nil {
		return NotifyUpdate{}, false
	}
	state := parseMuteState(u.NotifySettings, now)
	switch p := u.Peer.(type) {
	case *tg.NotifyPeer:
		key, peerType, _, ok := peerKeyFromTG(p.Peer)
		if !ok {
			return NotifyUpdate{}, false
		}
		return NotifyUpdate{
			Scope:          NotifyScopePeer,
			ExternalChatID: key,
			IsGroup:        peerType == "chat" || peerType == "channel",
			State:          state,
		}, true
	case *tg.NotifyUsers:
		return NotifyUpdate{Scope: NotifyScopeUsers, State: state}, true
	case *tg.NotifyChats:
		return NotifyUpdate{Scope: NotifyScopeChats, State: state}, true
	default:
		return NotifyUpdate{}, false
	}
}

// extractMessageID 从 MTProto 发送消息返回的 Updates 中提取真实消息编号。
func extractMessageID(u tg.UpdatesClass) int {
	switch v := u.(type) {
	case *tg.UpdateShortSentMessage:
		return v.ID
	case *tg.Updates:
		for _, upd := range v.Updates {
			if id := extractFromUpdate(upd); id > 0 {
				return id
			}
		}
	case *tg.UpdatesCombined:
		for _, upd := range v.Updates {
			if id := extractFromUpdate(upd); id > 0 {
				return id
			}
		}
	}
	return 0
}

// extractFromUpdate 从单条 MTProto Update 中提取消息编号。
func extractFromUpdate(upd tg.UpdateClass) int {
	switch u := upd.(type) {
	case *tg.UpdateMessageID:
		return u.ID
	case *tg.UpdateNewMessage:
		if m, ok := u.Message.(*tg.Message); ok {
			return m.ID
		}
	case *tg.UpdateNewChannelMessage:
		if m, ok := u.Message.(*tg.Message); ok {
			return m.ID
		}
	}
	return 0
}

// extractEditDate 从 MTProto messages.editMessage 返回的 Updates 中提取编辑时间，缺省时回退为当前 UTC 时间。
func extractEditDate(u tg.UpdatesClass) time.Time {
	pick := func(upds []tg.UpdateClass) time.Time {
		for _, upd := range upds {
			switch v := upd.(type) {
			case *tg.UpdateEditMessage:
				if m, ok := v.Message.(*tg.Message); ok && m.EditDate > 0 {
					return time.Unix(int64(m.EditDate), 0).UTC()
				}
			case *tg.UpdateEditChannelMessage:
				if m, ok := v.Message.(*tg.Message); ok && m.EditDate > 0 {
					return time.Unix(int64(m.EditDate), 0).UTC()
				}
			}
		}
		return time.Time{}
	}
	var ts time.Time
	switch v := u.(type) {
	case *tg.Updates:
		ts = pick(v.Updates)
	case *tg.UpdatesCombined:
		ts = pick(v.Updates)
	}
	if ts.IsZero() {
		return time.Now().UTC()
	}
	return ts
}

// parseTGEditEvent 将 MTProto UpdateEditMessage / UpdateEditChannelMessage 中的消息解析为编辑同步事件。
func parseTGEditEvent(mc tg.MessageClass) (MessageEditEvent, bool) {
	m, ok := mc.(*tg.Message)
	if !ok || m.ID <= 0 || m.PeerID == nil {
		return MessageEditEvent{}, false
	}
	scopeKey := "account"
	if ch, ok := m.PeerID.(*tg.PeerChannel); ok {
		scopeKey = channelScopeKey(ch.ChannelID)
	}
	editedAt := time.Now().UTC()
	if m.EditDate > 0 {
		editedAt = time.Unix(int64(m.EditDate), 0).UTC()
	}
	return MessageEditEvent{
		ScopeKey:  scopeKey,
		MessageID: m.ID,
		Text:      strings.TrimSpace(m.Message),
		EditedAt:  editedAt,
	}, true
}

// parseTGMessage 将 MTProto 消息对象解析为统一的 IncomingMessage，同时提取对端访问元数据与媒体信息。
// filterNonChat 为 true 时自动忽略单向广播频道、Bot、Saved Messages、已注销账号与 Telegram 官方系统号（777000）。
func parseTGMessage(mc tg.MessageClass, e tg.Entities, selfID int64, filterNonChat bool) (IncomingMessage, bool) {
	m, ok := mc.(*tg.Message)
	if !ok {
		return IncomingMessage{}, false
	}
	text := strings.TrimSpace(m.Message)
	media := extractTGMedia(m.Media)
	if text == "" && len(media) == 0 {
		return IncomingMessage{}, false
	}
	extChatID, peerType, peerID, ok := peerKeyFromTG(m.PeerID)
	if !ok {
		return IncomingMessage{}, false
	}
	peer := Peer{
		ExternalChatID: extChatID,
		PeerType:       peerType,
		PeerID:         peerID,
		IsGroup:        peerType == "chat" || peerType == "channel",
	}
	switch peerType {
	case "user":
		if filterNonChat && (peerID == telegramServiceUserID || (selfID > 0 && peerID == selfID)) {
			return IncomingMessage{}, false
		}
		if u, ok := e.Users[peerID]; ok && u != nil {
			if filterNonChat && (u.Self || u.Bot || u.Deleted) {
				return IncomingMessage{}, false
			}
			peer.AccessHash = AccessHash(u.AccessHash)
			peer.Title = formatUserName(u)
			peer.Username = u.Username
		}
	case "chat":
		if ch, ok := e.Chats[peerID]; ok && ch != nil {
			if filterNonChat && (ch.Deactivated || ch.Left) {
				return IncomingMessage{}, false
			}
			peer.Title = ch.Title
		}
	case "channel":
		if ch, ok := e.Channels[peerID]; ok && ch != nil {
			if filterNonChat && (!ch.Megagroup || ch.Left) {
				return IncomingMessage{}, false
			}
			peer.AccessHash = AccessHash(ch.AccessHash)
			peer.Title = ch.Title
			peer.Username = ch.Username
		} else if filterNonChat {
			// 未带 Channel 实体且无法确认是超级群（而非单向广播频道）时跳过，避免把公告频道当群同步
			return IncomingMessage{}, false
		}
	}
	var senderID, senderName string
	if m.FromID != nil {
		if k, st, sid, ok := peerKeyFromTG(m.FromID); ok {
			senderID = k
			senderName = resolveEntityName(st, sid, e)
		}
	}
	if senderID == "" && peerType == "user" {
		senderID = formatPeerKey("user", peerID)
		senderName = resolveEntityName("user", peerID, e)
	}
	var editedAt *time.Time
	if m.EditDate > 0 {
		t := time.Unix(int64(m.EditDate), 0).UTC()
		editedAt = &t
	}
	return IncomingMessage{
		ExternalChatID: extChatID,
		Peer:           peer,
		MessageID:      m.ID,
		SenderID:       senderID,
		SenderName:     senderName,
		Text:           text,
		FromOwner:      m.Out,
		Mentioned:      m.Mentioned,
		Media:          media,
		CreatedAt:      time.Unix(int64(m.Date), 0).UTC(),
		EditedAt:       editedAt,
	}, true
}

// extractTGMedia 从 MTProto MessageMediaClass 中解析照片或文档附件的元数据与下载引用。
func extractTGMedia(mc tg.MessageMediaClass) []IncomingMedia {
	if mc == nil {
		return nil
	}
	switch m := mc.(type) {
	case *tg.MessageMediaPhoto:
		p, ok := m.Photo.(*tg.Photo)
		if !ok || p == nil {
			return nil
		}
		var bestType string
		var bestW, bestH int
		var bestSize int64
		for _, sz := range p.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				if s.W*s.H >= bestW*bestH {
					bestType, bestW, bestH, bestSize = s.Type, s.W, s.H, int64(s.Size)
				}
			case *tg.PhotoSizeProgressive:
				if s.W*s.H >= bestW*bestH {
					bestType, bestW, bestH = s.Type, s.W, s.H
					if len(s.Sizes) > 0 {
						bestSize = int64(s.Sizes[len(s.Sizes)-1])
					}
				}
			}
		}
		if bestType == "" {
			return nil
		}
		filename := fmt.Sprintf("photo_%d.jpg", p.ID)
		ref := encodeMediaRef(mediaRef{
			Kind:        "photo",
			ID:          p.ID,
			AccessHash:  p.AccessHash,
			FileRef:     p.FileReference,
			ThumbSize:   bestType,
			Filename:    filename,
			ContentType: "image/jpeg",
			Size:        bestSize,
		})
		return []IncomingMedia{{
			Kind:        conversation.AttachmentImage,
			Filename:    filename,
			ContentType: "image/jpeg",
			Size:        bestSize,
			Width:       bestW,
			Height:      bestH,
			SourceRef:   ref,
			AutoFetch:   true,
		}}
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil
		}
		mime := strings.TrimSpace(doc.MimeType)
		if mime == "" {
			mime = "application/octet-stream"
		}
		var filename string
		var width, height, durationMs int
		var isVoice bool
		kind := conversation.AttachmentFile
		if strings.HasPrefix(mime, "image/") {
			kind = conversation.AttachmentImage
		} else if strings.HasPrefix(mime, "video/") || m.Video {
			kind = conversation.AttachmentVideo
		} else if strings.HasPrefix(mime, "audio/") || m.Voice {
			kind = conversation.AttachmentAudio
			isVoice = m.Voice
		}
		for _, attr := range doc.Attributes {
			switch a := attr.(type) {
			case *tg.DocumentAttributeFilename:
				filename = strings.TrimSpace(a.FileName)
			case *tg.DocumentAttributeImageSize:
				width, height = a.W, a.H
			case *tg.DocumentAttributeVideo:
				kind = conversation.AttachmentVideo
				width, height = a.W, a.H
				durationMs = int(a.Duration * 1000)
			case *tg.DocumentAttributeAudio:
				kind = conversation.AttachmentAudio
				durationMs = a.Duration * 1000
				if a.Voice {
					isVoice = true
				}
			}
		}
		if filename == "" {
			filename = fmt.Sprintf("document_%d", doc.ID)
		}
		ref := encodeMediaRef(mediaRef{
			Kind:        "doc",
			ID:          doc.ID,
			AccessHash:  doc.AccessHash,
			FileRef:     doc.FileReference,
			Filename:    filename,
			ContentType: mime,
			Size:        doc.Size,
		})
		// 提取视频/文档的清晰封面缩略图引用（几 KB JPEG），供界面在未拉取大文件前直接展示封面
		var thumbRef string
		if thumbType, thumbSize := pickBestThumb(doc.Thumbs); thumbType != "" {
			thumbRef = encodeMediaRef(mediaRef{
				Kind:        "doc",
				ID:          doc.ID,
				AccessHash:  doc.AccessHash,
				FileRef:     doc.FileReference,
				ThumbSize:   thumbType,
				Filename:    fmt.Sprintf("thumb_%d.jpg", doc.ID),
				ContentType: "image/jpeg",
				Size:        thumbSize,
			})
		}
		// 图片、语音与 5 MiB 以内小文件自动拉取；视频与大文件保持 remote 按需点击拉取
		defaultAudioLimit := file.DefaultAttachmentPolicy.MemberLimits(0).MaxAudioBytes
		autoFetch := kind == conversation.AttachmentImage ||
			(kind == conversation.AttachmentAudio && doc.Size <= defaultAudioLimit) ||
			(kind == conversation.AttachmentFile && doc.Size > 0 && doc.Size <= 5*1024*1024)
		return []IncomingMedia{{
			Kind:           kind,
			Filename:       filename,
			ContentType:    mime,
			Size:           doc.Size,
			Width:          width,
			Height:         height,
			DurationMs:     durationMs,
			IsVoice:        isVoice,
			SourceRef:      ref,
			ThumbSourceRef: thumbRef,
			AutoFetch:      autoFetch,
		}}
	default:
		return nil
	}
}

// pickBestThumb 从 MTProto 缩略图列表中挑选像素面积最大的清晰静态封面（PhotoSize 或 PhotoSizeProgressive）。
func pickBestThumb(thumbs []tg.PhotoSizeClass) (sizeType string, byteSize int64) {
	var bestArea int
	for _, sz := range thumbs {
		switch s := sz.(type) {
		case *tg.PhotoSize:
			if s.Type != "" && s.W*s.H >= bestArea {
				sizeType, byteSize, bestArea = s.Type, int64(s.Size), s.W*s.H
			}
		case *tg.PhotoSizeProgressive:
			if s.Type != "" && s.W*s.H >= bestArea {
				sizeType, bestArea = s.Type, s.W*s.H
				if len(s.Sizes) > 0 {
					byteSize = int64(s.Sizes[len(s.Sizes)-1])
				}
			}
		}
	}
	return sizeType, byteSize
}

func resolveEntityName(peerType string, id int64, e tg.Entities) string {
	switch peerType {
	case "user":
		if u, ok := e.Users[id]; ok {
			return formatUserName(u)
		}
	case "chat":
		if c, ok := e.Chats[id]; ok {
			return c.Title
		}
	case "channel":
		if c, ok := e.Channels[id]; ok {
			return c.Title
		}
	}
	return ""
}

func formatUserName(u *tg.User) string {
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return "Telegram User"
}

func randomInt64() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]))
}

// deterministicRandomID 为同一个时间线消息片段生成确定的 MTProto random_id，确保跨重试发送幂等去重。
func deterministicRandomID(itemID string, partIdx int) int64 {
	if strings.TrimSpace(itemID) == "" {
		return randomInt64()
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", itemID, partIdx)))
	v := int64(binary.LittleEndian.Uint64(sum[:8]))
	if v == 0 {
		return 1
	}
	return v
}

// isAuthRevokedError 判断 MTProto 错误是否属于会话撤销、注销或封号，无法通过重连恢复。
func isAuthRevokedError(err error) bool {
	return tgerr.Is(err,
		"AUTH_KEY_UNREGISTERED",
		"AUTH_KEY_INVALID",
		"USER_DEACTIVATED",
		"USER_DEACTIVATED_BAN",
		"SESSION_REVOKED",
		"SESSION_EXPIRED",
		"UNAUTHORIZED",
	)
}

// wrapTGError 将 MTProto RPC 错误按语义分类为鉴权失效、限流等待、永久业务拒绝或可退避重试的临时错误。
func wrapTGError(err error, msg string) error {
	if err == nil {
		return nil
	}
	wrapped := errors.Wrap(err, msg)
	if isAuthRevokedError(err) {
		return ErrNotConnected.Wrap(wrapped)
	}
	if rpcErr, ok := tgerr.As(err); ok {
		switch rpcErr.Type {
		case "FLOOD_WAIT", "FLOOD_PREMIUM_WAIT", "SLOWMODE_WAIT":
			wait := time.Duration(rpcErr.Argument) * time.Second
			if wait <= 0 {
				wait = 5 * time.Second
			}
			return queue.RetryAfter(wrapped, wait)
		case "PEER_ID_INVALID",
			"USER_IS_BLOCKED",
			"INPUT_USER_DEACTIVATED",
			"CHAT_WRITE_FORBIDDEN",
			"CHANNEL_PRIVATE",
			"USER_BANNED_IN_CHANNEL",
			"PEER_FLOOD",
			"CHAT_RESTRICTED",
			"MESSAGE_TOO_LONG",
			"USER_PRIVACY_RESTRICTED",
			"CHAT_ADMIN_REQUIRED":
			return queue.Permanent(wrapped)
		}
	}
	return wrapped
}

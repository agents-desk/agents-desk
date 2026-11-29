// Package tgaccount 实现基于纯 Go MTProto（github.com/gotd/td）的 Telegram 个人号商务渠道连接器：
// 支持成员自助通过手机号验证码或扫码（含 2FA 两步验证）绑定一个或多个 Telegram 个人号，
// 加密保存会话凭据，默认自动同步全部 1:1 单聊与群聊到商务沟通，并支持上滚按需分页拉取更早历史消息与出站投递。
package tgaccount

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/contract"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/enum"
	"github.com/go-tenon/tenon/v2/errorx"

	"agents-desk/internal/channel"
)

var (
	// ErrNotConfigured 是当前工作区管理员尚未配置 Telegram API ID 与 API Hash。
	ErrNotConfigured = errorx.Define(errorx.Conflict, "tgaccount.not_configured")
	// ErrLoginNotFound 是登录会话不存在、已过期或不属于当前成员。
	ErrLoginNotFound = errorx.Define(errorx.NotFound, "tgaccount.login_not_found")
	// ErrLoginFailed 是 Telegram 登录验证失败（验证码错误、密码错误或连接中断）。
	ErrLoginFailed = errorx.Define(errorx.InvalidArgument, "tgaccount.login_failed")
	// ErrNotConnected 是该 Telegram 个人号当前未连接或授权已失效，需要重新登录。
	ErrNotConnected = errorx.Define(errorx.Conflict, "tgaccount.not_connected")
	// ErrTemporarilyUnavailable 表示 Telegram 个人号长连接正在跨实例切换或重连中，队列任务应稍后重试。
	ErrTemporarilyUnavailable = errorx.Define(errorx.Unavailable, "tgaccount.temporarily_unavailable")
	// ErrPeerNotFound 是目标 Telegram 单聊或群聊缺少访问凭据。
	ErrPeerNotFound = errorx.Define(errorx.NotFound, "tgaccount.peer_not_found")
	// ErrPhoneRequired 是选择手机号登录时未填写带国际区号的手机号。
	ErrPhoneRequired = errorx.Define(errorx.InvalidArgument, "tgaccount.phone_required")
)

// telegramServiceUserID 是 Telegram 官方系统通知账号 ID，协议层自动忽略。
const telegramServiceUserID int64 = 777000

// AccountStatus 是 Telegram 个人号的连接状态。
type AccountStatus string

const (
	StatusConnected    AccountStatus = "connected"    // 已连接并持续同步
	StatusDisconnected AccountStatus = "disconnected" // 已断开或暂停
	StatusAuthExpired  AccountStatus = "auth_expired" // 授权已过期，需重新登录
)

// AccountStatuses 是全部连接状态枚举。
var AccountStatuses = enum.New("tgaccount.status", enum.Item(StatusConnected), enum.Item(StatusDisconnected), enum.Item(StatusAuthExpired))

// Schema 让 OpenAPI 中的 AccountStatus 只接受目录取值。
func (AccountStatus) Schema(r huma.Registry) *huma.Schema {
	return contract.EnumSchema(r, AccountStatuses)
}

// LoginMode 是 Telegram 个人号登录方式：扫码或手机号验证码。
type LoginMode string

const (
	LoginModeQR    LoginMode = "qr"    // 扫码登录（手机 Telegram 扫描二维码）
	LoginModePhone LoginMode = "phone" // 手机号 + 验证码登录
)

// LoginModes 是全部登录方式枚举。
var LoginModes = enum.New("tgaccount.login_mode", enum.Item(LoginModeQR), enum.Item(LoginModePhone))

// Schema 让 OpenAPI 中的 LoginMode 只接受目录取值。
func (LoginMode) Schema(r huma.Registry) *huma.Schema { return contract.EnumSchema(r, LoginModes) }

// LoginStep 是交互式登录向导所处的阶段。
type LoginStep string

const (
	StepAwaitingQR       LoginStep = "awaiting_qr"       // 等待手机扫码
	StepAwaitingCode     LoginStep = "awaiting_code"     // 等待输入短信或 Telegram App 验证码
	StepAwaitingPassword LoginStep = "awaiting_password" // 等待输入 2FA 两步验证云密码
	StepConnected        LoginStep = "connected"         // 登录成功并已保存为个人商务渠道
	StepFailed           LoginStep = "failed"            // 登录失败或已超时
)

// LoginSteps 是全部登录阶段枚举。
var LoginSteps = enum.New("tgaccount.login_step",
	enum.Item(StepAwaitingQR), enum.Item(StepAwaitingCode), enum.Item(StepAwaitingPassword),
	enum.Item(StepConnected), enum.Item(StepFailed))

// Schema 让 OpenAPI 中的 LoginStep 只接受目录取值。
func (LoginStep) Schema(r huma.Registry) *huma.Schema { return contract.EnumSchema(r, LoginSteps) }

// GroupSyncMode 是 Telegram 外部群聊的入站过滤策略。
type GroupSyncMode string

const (
	GroupSyncAll          GroupSyncMode = "all"           // 同步群聊中的全部消息
	GroupSyncMentionsOnly GroupSyncMode = "mentions_only" // 仅同步群聊中提及或回复自己的消息
)

// SyncConfig 是单个 Telegram 个人号的同步行为偏好，保存在 channels.settings.sync 中。
type SyncConfig struct {
	SyncOutgoing bool          `json:"sync_outgoing" doc:"是否同步自己在手机/桌面 Telegram 客户端发出的消息"`
	SyncMedia    bool          `json:"sync_media" doc:"是否同步对方发来的图片与文档附件"`
	GroupMode    GroupSyncMode `json:"group_mode" enum:"all,mentions_only" doc:"群聊消息同步策略：all 或 mentions_only"`
}

// DefaultSyncConfig 返回 Telegram 个人号的默认同步策略。
func DefaultSyncConfig() SyncConfig {
	return SyncConfig{
		SyncOutgoing: true,
		SyncMedia:    true,
		GroupMode:    GroupSyncAll,
	}
}

// NormalizeSyncConfig 规范化同步策略取值并填充缺省项。
func NormalizeSyncConfig(in SyncConfig) SyncConfig {
	out := in
	if out.GroupMode != GroupSyncMentionsOnly {
		out.GroupMode = GroupSyncAll
	}
	return out
}

// AccessHash 是 MTProto 对端访问哈希（64 位有符号整数），在 JSON 与数据库 JSONB 中以十进制字符串保存，避免 53 位浮点截断。
type AccessHash int64

// Schema 在 OpenAPI 中将 AccessHash 声明为字符串，避免浏览器 JSON 解析截断 64 位整数。
func (AccessHash) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString}
}

// MarshalJSON 将 AccessHash 编码为十进制 JSON 字符串。
func (h AccessHash) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(h), 10))
}

// UnmarshalJSON 将十进制 JSON 字符串或 JSON 数字解析为 AccessHash。
func (h *AccessHash) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*h = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			*h = 0
			return nil
		}
		v, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return errors.Wrap(err, "parse telegram access_hash")
		}
		*h = AccessHash(v)
		return nil
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		*h = AccessHash(v)
		return nil
	}
	// JSONB 经 map[string]any 读取时超长整数会被解码为科学计数法浮点数；低位已失真，归零以便后续自动刷新。
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		*h = 0
		return nil
	}
	return errors.Newf("invalid telegram access_hash: %s", s)
}

// Peer 表示一个 Telegram 1:1 单聊或群聊对端的 MTProto 访问元数据，保存在 chats.peer_meta 中。
type Peer struct {
	ExternalChatID string     `json:"external_chat_id,omitempty"`
	PeerType       string     `json:"peer_type"`
	PeerID         int64      `json:"peer_id"`
	AccessHash     AccessHash `json:"access_hash,omitempty"`
	Title          string     `json:"title,omitempty"`
	Username       string     `json:"username,omitempty"`
	IsGroup        bool       `json:"is_group"`
}

// toMetaMap 将 Peer 转换为写入 chats.peer_meta 的 JSONB map（AccessHash 以字符串保存，避免 64 位精度丢失）。
func (p Peer) toMetaMap() map[string]any {
	out := map[string]any{
		"peer_type": p.PeerType,
		"peer_id":   p.PeerID,
		"is_group":  p.IsGroup,
	}
	if p.AccessHash != 0 {
		out["access_hash"] = strconv.FormatInt(int64(p.AccessHash), 10)
	}
	if p.Title != "" {
		out["title"] = p.Title
	}
	if p.Username != "" {
		out["username"] = p.Username
	}
	return out
}

// peerFromMeta 从 chats.external_chat_id 与 chats.peer_meta 解析出 MTProto Peer。
func peerFromMeta(externalChatID string, meta map[string]any) (Peer, bool) {
	var p Peer
	if len(meta) > 0 {
		raw, err := json.Marshal(meta)
		if err == nil {
			_ = json.Unmarshal(raw, &p)
		}
	}
	if p.ExternalChatID == "" {
		p.ExternalChatID = externalChatID
	}
	if p.PeerType == "" || p.PeerID == 0 {
		pt, pid, ok := parsePeerKey(externalChatID)
		if !ok {
			return Peer{}, false
		}
		p.PeerType = pt
		p.PeerID = pid
		p.IsGroup = pt == "chat" || pt == "channel"
	}
	return p, true
}

// peerMetaNotifyMuteKey 是 chats.peer_meta 中记录 Telegram 单对话三态静音覆写的键名。
const peerMetaNotifyMuteKey = "notify_mute"

// MuteState 表示 Telegram 对话通知设置相对于全局默认规则的三态静音覆盖状态。
type MuteState string

const (
	MuteDefault MuteState = "default" // 未单独覆写，继承账号对应类别（单聊/群聊）的全局默认通知设置
	MuteMuted   MuteState = "muted"   // 明确开启静音
	MuteUnmuted MuteState = "unmuted" // 明确开启提醒（覆盖全局静音）
)

// NotifyDefaults 是 Telegram 个人号在官方客户端中的全局默认静音策略。
type NotifyDefaults struct {
	UsersMuted bool `json:"users_muted"` // 全部 1:1 单聊（inputNotifyUsers）是否默认静音
	ChatsMuted bool `json:"chats_muted"` // 全部普通群与超级群（inputNotifyChats）是否默认静音
}

// Resolve 结合全局默认策略与单对话覆写状态计算该对话当前是否静音。
func (d NotifyDefaults) Resolve(isGroup bool, override MuteState) bool {
	switch override {
	case MuteMuted:
		return true
	case MuteUnmuted:
		return false
	default:
		if isGroup {
			return d.ChatsMuted
		}
		return d.UsersMuted
	}
}

// NotifyScope 表示 Telegram 通知设置实时变更的作用范围。
type NotifyScope string

const (
	NotifyScopePeer  NotifyScope = "peer"  // 单个 1:1 单聊或群聊的通知设置变更
	NotifyScopeUsers NotifyScope = "users" // 全部 1:1 单聊的全局默认通知设置变更
	NotifyScopeChats NotifyScope = "chats" // 全部普通群与超级群的全局默认通知设置变更
)

// NotifyUpdate 是从 MTProto UpdateNotifySettings 解析出的静音设置实时变更事件。
type NotifyUpdate struct {
	Scope          NotifyScope
	ExternalChatID string    // Scope == NotifyScopePeer 时的外部会话标识
	IsGroup        bool      // Scope == NotifyScopePeer 时是否为群聊
	State          MuteState // 单对话为三态覆盖；全局级中 MuteMuted 表示默认静音，其余表示默认提醒
}

// DialogEntry 是从 MTProto MessagesGetDialogs 解析出的一个 Telegram 对话及其可选最近一条消息与静音覆写状态。
type DialogEntry struct {
	Peer          Peer
	LastMessage   *IncomingMessage
	LastMessageAt *time.Time
	NotifyMute    MuteState
}

// Settings 是 Telegram 个人号渠道保存在 channels.settings 中的数据结构。
type Settings struct {
	Phone          string                 `json:"phone,omitempty"`
	TelegramUserID int64                  `json:"telegram_user_id,omitempty"`
	Username       string                 `json:"username,omitempty"`
	DisplayName    string                 `json:"display_name,omitempty"`
	SessionCipher  string                 `json:"session_cipher,omitempty"` // crypt 加密的 gotd/td MTProto Session JSON
	Status         AccountStatus          `json:"status"`
	LastError      string                 `json:"last_error,omitempty"`
	LastSyncedAt   *time.Time             `json:"last_synced_at,omitempty"`
	Sync           *SyncConfig            `json:"sync,omitempty"`
	Business       channel.BusinessPolicy `json:"business,omitempty"`
}

// resolvedSync 返回归一化后的同步配置，兼容历史数据缺失 sync 字段的情况。
func (s Settings) resolvedSync() SyncConfig {
	if s.Sync == nil {
		return DefaultSyncConfig()
	}
	return NormalizeSyncConfig(*s.Sync)
}

// AccountDTO 是接口中展示给成员的 Telegram 个人号商务渠道视图（不含加密会话密文）。
type AccountDTO struct {
	ID             string                 `json:"id"`
	Name           string                 `json:"name" doc:"账号显示名称，便于在商务沟通列表中区分多个个人号"`
	Phone          string                 `json:"phone,omitempty" doc:"绑定的手机号（如有）"`
	TelegramUserID int64                  `json:"telegram_user_id,omitempty" doc:"Telegram 用户数字 ID"`
	Username       string                 `json:"username,omitempty" doc:"Telegram @username"`
	DisplayName    string                 `json:"display_name,omitempty" doc:"Telegram 账号昵称"`
	Status         AccountStatus          `json:"status" doc:"连接状态：connected / disconnected / auth_expired"`
	LastError      string                 `json:"last_error,omitempty" doc:"最近一次连接或授权失败的原因"`
	LastSyncedAt   *time.Time             `json:"last_synced_at,omitempty" doc:"最近一次收到或同步消息的时间"`
	Enabled        bool                   `json:"enabled"`
	ChatCount      int                    `json:"chat_count" doc:"当前已同步到商务沟通的对话数量"`
	Sync           SyncConfig             `json:"sync" doc:"账号同步偏好设置"`
	Business       channel.BusinessPolicy `json:"business" doc:"商务沟通通用策略（默认协作者、默认标签、翻译语气）"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"updated_at"`
}

// LoginSessionDTO 是交互式登录向导返回给前端的当前状态。
type LoginSessionDTO struct {
	LoginID      string      `json:"login_id"`
	Mode         LoginMode   `json:"mode"`
	Step         LoginStep   `json:"step"`
	QRDataURL    string      `json:"qr_data_url,omitempty" doc:"扫码登录时展示的二维码 PNG Data URL"`
	QRExpiresAt  *time.Time  `json:"qr_expires_at,omitempty" doc:"当前二维码过期时间"`
	PasswordHint string      `json:"password_hint,omitempty" doc:"2FA 两步验证密码提示（如有）"`
	Error        string      `json:"error,omitempty" doc:"登录失败时的错误原因"`
	Account      *AccountDTO `json:"account,omitempty" doc:"登录成功后创建的 Telegram 个人号渠道信息"`
}

func settingsOf(ch *channel.Channel) (Settings, error) {
	var s Settings
	if len(ch.Settings) == 0 {
		return s, nil
	}
	raw, err := json.Marshal(ch.Settings)
	if err != nil {
		return s, errors.Wrap(err, "marshal telegram account settings")
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, errors.Wrap(err, "unmarshal telegram account settings")
	}
	return s, nil
}

func (s Settings) toMap() (map[string]any, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, errors.Wrap(err, "encode telegram account settings")
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.Wrap(err, "decode telegram account settings map")
	}
	return m, nil
}

func toAccountDTO(ch *channel.Channel, chatCount int) (AccountDTO, error) {
	s, err := settingsOf(ch)
	if err != nil {
		return AccountDTO{}, err
	}
	status := s.Status
	if status == "" {
		status = StatusDisconnected
	}
	bp := channel.BusinessPolicyOf(ch.Settings)
	if bp.DefaultCollaboratorIDs == nil {
		bp.DefaultCollaboratorIDs = []string{}
	}
	if bp.DefaultTagIDs == nil {
		bp.DefaultTagIDs = []string{}
	}
	return AccountDTO{
		ID:             ch.ID,
		Name:           ch.Name,
		Phone:          s.Phone,
		TelegramUserID: s.TelegramUserID,
		Username:       s.Username,
		DisplayName:    s.DisplayName,
		Status:         status,
		LastError:      s.LastError,
		LastSyncedAt:   s.LastSyncedAt,
		Enabled:        ch.Enabled,
		ChatCount:      chatCount,
		Sync:           s.resolvedSync(),
		Business:       bp,
		CreatedAt:      ch.CreatedAt,
		UpdatedAt:      ch.UpdatedAt,
	}, nil
}

// formatPeerKey 生成稳定的外部对话唯一标识（tg:user:<id> / tg:chat:<id> / tg:channel:<id>）。
func formatPeerKey(peerType string, peerID int64) string {
	return fmt.Sprintf("tg:%s:%d", peerType, peerID)
}

// parsePeerKey 从 tg:<type>:<id> 还原对端类型与数字 ID。
func parsePeerKey(extChatID string) (string, int64, bool) {
	parts := strings.Split(strings.TrimSpace(extChatID), ":")
	if len(parts) != 3 || parts[0] != "tg" {
		return "", 0, false
	}
	if parts[1] != "user" && parts[1] != "chat" && parts[1] != "channel" {
		return "", 0, false
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id == 0 {
		return "", 0, false
	}
	return parts[1], id, true
}

// peerKeyFromTG 将 MTProto tg.PeerClass 转换为 (external_chat_id, peer_type, peer_id, ok)。
func peerKeyFromTG(p tg.PeerClass) (string, string, int64, bool) {
	switch v := p.(type) {
	case *tg.PeerUser:
		return formatPeerKey("user", v.UserID), "user", v.UserID, true
	case *tg.PeerChat:
		return formatPeerKey("chat", v.ChatID), "chat", v.ChatID, true
	case *tg.PeerChannel:
		return formatPeerKey("channel", v.ChannelID), "channel", v.ChannelID, true
	default:
		return "", "", 0, false
	}
}

// toInputPeer 将 Peer 转换为 MTProto 请求使用的 tg.InputPeerClass。
func (p Peer) toInputPeer() (tg.InputPeerClass, error) {
	switch p.PeerType {
	case "user":
		return &tg.InputPeerUser{UserID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
	case "chat":
		return &tg.InputPeerChat{ChatID: p.PeerID}, nil
	case "channel":
		return &tg.InputPeerChannel{ChannelID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
	default:
		return nil, errors.Newf("unsupported telegram peer type %q", p.PeerType)
	}
}

// toInputChannel 将超级群/频道 Peer 转换为 MTProto 的 tg.InputChannel。
func (p Peer) toInputChannel() (*tg.InputChannel, error) {
	if p.PeerType != "channel" {
		return nil, errors.Newf("peer %q is not a telegram channel", p.PeerType)
	}
	return &tg.InputChannel{ChannelID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
}

// scopeKey 返回该 Peer 在 timeline_item_external_refs 中的命名空间：
// 单聊和普通群共用账号全局消息 ID 空间（"account"），超级群与频道使用独立命名空间（"channel:<id>"）。
func (p Peer) scopeKey() string {
	if p.PeerType == "channel" {
		return fmt.Sprintf("channel:%d", p.PeerID)
	}
	return "account"
}

// channelScopeKey 返回指定超级群/频道 ID 对应的外部消息命名空间。
func channelScopeKey(channelID int64) string {
	return fmt.Sprintf("channel:%d", channelID)
}

// formatExternalMessageID 生成与 Deliver 与 Receive 统一的消息去重外部编号。
func formatExternalMessageID(extChatID string, msgID int) string {
	return extChatID + ":" + strconv.Itoa(msgID)
}

// parseExternalMessageID 从 "<extChatID>:<msgID>" 中解析出 Telegram 消息数字 ID。
func parseExternalMessageID(extID string) (int, bool) {
	idx := strings.LastIndex(strings.TrimSpace(extID), ":")
	if idx < 0 || idx+1 >= len(extID) {
		return 0, false
	}
	id, err := strconv.Atoi(strings.TrimSpace(extID[idx+1:]))
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// encryptSessionBytes 使用应用密钥加密 gotd/td 序列化后的会话字节。
func encryptSessionBytes(c *crypt.Crypt, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	if c == nil {
		return encoded
	}
	return c.Encrypt(encoded)
}

// decryptSessionBytes 解密保存在 channels.settings.session_cipher 中的 gotd/td 会话字节。
func decryptSessionBytes(c *crypt.Crypt, cipherText string) ([]byte, error) {
	if cipherText == "" {
		return nil, nil
	}
	encoded := cipherText
	if c != nil {
		var err error
		encoded, err = c.Decrypt(cipherText)
		if err != nil {
			return nil, errors.Wrap(err, "decrypt telegram session")
		}
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	return raw, errors.Wrap(err, "decode telegram session")
}

// findOwnedAccount 读取工作区 tenant 中属于成员 memberID 的个人 Telegram 账号渠道。
func findOwnedAccount(ctx context.Context, db bun.IDB, tenant, memberID, id string, lock bool) (*channel.Channel, error) {
	ch := new(channel.Channel)
	q := db.NewSelect().Model(ch).
		Where("id = ? AND tenant_id = ? AND kind = ? AND owner_member_id = ?", id, tenant, channel.TelegramAccount, memberID)
	if lock {
		q = q.For("UPDATE")
	}
	err := q.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, channel.ErrNotFound.New()
	}
	return ch, errors.Wrap(err, "load owned telegram account")
}

// dbSessionStorage 实现 gotd/td session.Storage，将 MTProto 会话状态加密持久化在 channels.settings.session_cipher 中。
type dbSessionStorage struct {
	db        *bun.DB
	crypt     *crypt.Crypt
	tenantID  string
	channelID string
	mu        sync.Mutex
}

// LoadSession 从数据库解密加载 MTProto 会话。
func (s *dbSessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, err := channel.Find(ctx, s.db, s.tenantID, s.channelID)
	if err != nil {
		return nil, err
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return nil, err
	}
	if cfg.SessionCipher == "" {
		return nil, session.ErrNotFound
	}
	return decryptSessionBytes(s.crypt, cfg.SessionCipher)
}

// StoreSession 将更新后的 MTProto 会话加密写回 channels.settings.session_cipher（保留其余配置不变）。
func (s *dbSessionStorage) StoreSession(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cipherText := encryptSessionBytes(s.crypt, data)
	_, err := s.db.NewRaw(`UPDATE channels
		SET settings = jsonb_set(settings, '{session_cipher}', to_jsonb(?::text), true), updated_at = ?
		WHERE id = ? AND tenant_id = ?`,
		cipherText, time.Now().UTC(), s.channelID, s.tenantID).Exec(ctx)
	return errors.Wrap(err, "persist telegram session")
}

// memSessionStorage 在交互式登录流程中暂存 MTProto 会话字节，登录完成后再一次性加密写入数据库。
type memSessionStorage struct {
	mu   sync.Mutex
	data []byte
}

// LoadSession 读取内存中的 MTProto 会话数据。
func (m *memSessionStorage) LoadSession(_ context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) == 0 {
		return nil, session.ErrNotFound
	}
	return bytes.Clone(m.data), nil
}

// StoreSession 保存内存中的 MTProto 会话数据。
func (m *memSessionStorage) StoreSession(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = bytes.Clone(data)
	return nil
}

// Bytes 返回内存会话数据的副本。
func (m *memSessionStorage) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Clone(m.data)
}

package tgaccount

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/gotd/td/tgerr"
	"github.com/nats-io/nats.go"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/lock"
	"github.com/go-tenon/tenon/v2/settings"

	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
)

// loginEntry 保存进行中的单次 Telegram 个人号交互式登录会话，归属隔离到 (tenantID, memberID)。
type loginEntry struct {
	id              string
	tenantID        string
	memberID        string
	targetAccountID string // 可选：原地重新授权已有渠道时指向目标 channel.ID
	name            string
	mode            LoginMode
	driver          LoginDriver
	createdAt       time.Time
	accountDTO      *AccountDTO
	persisted       bool
	sub             *nats.Subscription
	mu              sync.Mutex
}

func (e *loginEntry) close() {
	e.mu.Lock()
	sub := e.sub
	e.sub = nil
	drv := e.driver
	e.mu.Unlock()
	if sub != nil {
		_ = sub.Unsubscribe()
	}
	if drv != nil {
		drv.Close()
	}
}

// accountRunner 管理单个已绑定 Telegram 个人号的长连接协程与同步策略。
type accountRunner struct {
	channelID string
	tenantID  string
	creds     MTProtoConfig

	mu             sync.RWMutex
	client         LiveClient
	syncCfg        SyncConfig
	notifyDefaults NotifyDefaults
	lastSyncTouch  time.Time
}

type tgSpec struct {
	channel channel.Channel
	creds   MTProtoConfig
	sync    SyncConfig
}

func tgSpecEqual(a, b tgSpec) bool {
	return a.creds == b.creds &&
		a.sync.SyncOutgoing == b.sync.SyncOutgoing &&
		a.sync.SyncMedia == b.sync.SyncMedia &&
		a.sync.GroupMode == b.sync.GroupMode
}

func (r *accountRunner) setClient(c LiveClient) {
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
}

func (r *accountRunner) getClient() LiveClient {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.client
}

func (r *accountRunner) setSync(cfg SyncConfig) {
	r.mu.Lock()
	r.syncCfg = cfg
	r.mu.Unlock()
}

func (r *accountRunner) getSync() SyncConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.syncCfg
}

func (r *accountRunner) setNotifyDefaults(d NotifyDefaults) {
	r.mu.Lock()
	r.notifyDefaults = d
	r.mu.Unlock()
}

func (r *accountRunner) getNotifyDefaults() NotifyDefaults {
	if r == nil {
		return NotifyDefaults{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.notifyDefaults
}

func (r *accountRunner) updateNotifyDefaults(fn func(*NotifyDefaults)) NotifyDefaults {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.notifyDefaults)
	return r.notifyDefaults
}

// shouldTouchSync 按 30 秒节流窗口判断是否需要将 last_synced_at 写回数据库。
func (r *accountRunner) shouldTouchSync(now time.Time) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lastSyncTouch.IsZero() && now.Sub(r.lastSyncTouch) < 30*time.Second {
		return false
	}
	r.lastSyncTouch = now
	return true
}

// UpdateAccountParams 是修改 Telegram 个人号名称、启停、同步策略与通用商务策略的参数。
type UpdateAccountParams struct {
	Name     string
	Enabled  bool
	Sync     *SyncConfig
	Business *channel.BusinessPolicy
}

// botCommandsCacheTTL 是群内机器人命令列表的进程内缓存有效期，减少反复切群触发 MTProto FloodWait。
const botCommandsCacheTTL = 5 * time.Minute

type botCommandsCacheEntry struct {
	items     []conversation.ExternalBotCommand
	expiresAt time.Time
}

// Manager 统一管理 Telegram 个人号交互式登录、长连接同步协程与出站消息投递连接器。
type Manager struct {
	db         *bun.DB
	crypt      *crypt.Crypt
	files      *filesystem.Service
	locker     *lock.Locker
	nc         *nats.Conn
	hub        *broadcast.Hub
	tgCreds    *settings.Group[Credentials]
	receive    *conversation.Receive
	syncEdit   *conversation.SyncExternalEdit
	syncDelete *conversation.SyncExternalDelete
	backend    Backend
	checkQuota func(ctx context.Context, sub identity.Subject, isReconnect bool) error

	loginsMu sync.Mutex
	logins   map[string]*loginEntry

	supMu     sync.Mutex
	sup       *lock.Supervisor[string, tgSpec]
	runnersMu sync.RWMutex
	runners   map[string]*accountRunner

	botCommandsMu sync.RWMutex
	botCommands   map[string]botCommandsCacheEntry
}

// ManagerOption 配置 Telegram 个人号管理器的可选运行依赖。
type ManagerOption func(*Manager)

// WithLocker 绑定分布式锁，多实例部署时保证每个 Telegram 个人号只由单个实例持有 MTProto 长连接。
func WithLocker(l *lock.Locker) ManagerOption {
	return func(m *Manager) { m.locker = l }
}

// WithNATS 绑定 NATS 连接，用于跨实例转发个人号 RPC、控制信号与交互式登录请求。
func WithNATS(nc *nats.Conn) ManagerOption {
	return func(m *Manager) { m.nc = nc }
}

// WithHub 绑定实时广播中心，供 Telegram 官方客户端静音状态实时同步后刷新成员多端红标。
func WithHub(h *broadcast.Hub) ManagerOption {
	return func(m *Manager) { m.hub = h }
}

// WithPolicyChecker 绑定工作区商务策略与配额校验函数。
func WithPolicyChecker(fn func(ctx context.Context, sub identity.Subject, isReconnect bool) error) ManagerOption {
	return func(m *Manager) { m.checkQuota = fn }
}

// NewManager 返回 Telegram 个人号管理器；backend 为空时使用纯 Go GotdBackend。
func NewManager(db *bun.DB, c *crypt.Crypt, files *filesystem.Service, tgCreds *settings.Group[Credentials], backend Backend, opts ...ManagerOption) *Manager {
	if backend == nil {
		backend = NewGotdBackend()
	}
	m := &Manager{
		db:          db,
		crypt:       c,
		files:       files,
		tgCreds:     tgCreds,
		backend:     backend,
		logins:      map[string]*loginEntry{},
		runners:     map[string]*accountRunner{},
		botCommands: map[string]botCommandsCacheEntry{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

var _ channel.Runner = (*Manager)(nil)
var _ conversation.ExternalHistoryLoader = (*Manager)(nil)
var _ conversation.ExternalMuteSyncer = (*Manager)(nil)
var _ conversation.ExternalBotCommandsLoader = (*Manager)(nil)

// Name 返回后台长连接运行器名称，实现 channel.Runner。
func (*Manager) Name() string { return "tgaccount" }

// SetLocker 绑定分布式锁，多实例部署时保证每个 Telegram 个人号只由单个实例持有 MTProto 长连接。
func (m *Manager) SetLocker(l *lock.Locker) {
	m.supMu.Lock()
	m.locker = l
	m.sup = nil
	m.supMu.Unlock()
}

func (m *Manager) ensureSupervisor() *lock.Supervisor[string, tgSpec] {
	m.supMu.Lock()
	defer m.supMu.Unlock()
	if m.sup == nil {
		m.sup = lock.NewSupervisor(lock.SupervisorOptions[string, tgSpec]{
			Locker:         m.locker,
			LockName:       func(id string) string { return "tgaccount:conn:" + id },
			LeaseTTL:       45 * time.Second,
			SyncInterval:   15 * time.Second,
			AcquireWait:    10 * time.Second,
			LostWait:       2 * time.Second,
			InitialBackoff: 3 * time.Second,
			MaxBackoff:     time.Minute,
			Equal:          tgSpecEqual,
			OnUpdate: func(id string, spec tgSpec) {
				m.runnersMu.RLock()
				r := m.runners[id]
				m.runnersMu.RUnlock()
				if r == nil {
					return
				}
				if r.creds != spec.creds {
					m.ensureSupervisor().Restart(id)
					return
				}
				r.setSync(spec.sync)
			},
			Load: m.loadDesiredAccounts,
			Run:  m.runAccount,
			OnError: func(ctx context.Context, id string, spec tgSpec, err error) {
				if errors.Is(err, errCtrlStopped) {
					return
				}
				if errors.Is(err, ErrNotConnected) {
					m.recordStatus(ctx, spec.channel.TenantID, id, StatusAuthExpired, err.Error())
					return
				}
				m.recordStatus(ctx, spec.channel.TenantID, id, StatusDisconnected, err.Error())
			},
		})
	}
	return m.sup
}

// SetNATS 绑定 NATS 连接，用于跨实例转发个人号 RPC、控制信号与交互式登录请求。
func (m *Manager) SetNATS(nc *nats.Conn) { m.nc = nc }

// SetHub 绑定实时广播中心，供 Telegram 官方客户端静音状态实时同步后刷新成员多端红标。
func (m *Manager) SetHub(h *broadcast.Hub) { m.hub = h }

// SetReceive 绑定消息入库动作，并复用同一份下游配置初始化外部编辑与删除同步动作。
func (m *Manager) SetReceive(r *conversation.Receive) {
	m.receive = r
	if r != nil {
		down := r.Downstream()
		m.syncEdit = conversation.NewSyncExternalEdit(m.db, down)
		m.syncDelete = conversation.NewSyncExternalDelete(m.db, down)
	}
}

// SetPolicyChecker 绑定工作区商务策略与配额校验函数。
func (m *Manager) SetPolicyChecker(fn func(ctx context.Context, sub identity.Subject, isReconnect bool) error) {
	m.checkQuota = fn
}

// Wake 通知后台常驻循环立即重新对齐已启用的个人号连接列表（供管理员启停渠道后触发）。
func (m *Manager) Wake() { m.wake() }

// wake 通知后台常驻循环立即重新对齐已启用的个人号连接列表。
func (m *Manager) wake() {
	m.supMu.Lock()
	sup := m.sup
	m.supMu.Unlock()
	if sup != nil {
		sup.Wake()
	}
}

func (m *Manager) restartLocal(id string) {
	m.supMu.Lock()
	sup := m.sup
	m.supMu.Unlock()
	if sup != nil {
		sup.Restart(id)
	}
}

// ReconnectTenant 断开指定工作区当前全部个人号长连接并触发重连（含跨实例广播），供该工作区更新 API 凭据或代理后调用，不影响其他工作区。
func (m *Manager) ReconnectTenant(tenantID string) {
	m.runnersMu.RLock()
	var localIDs []string
	for id, r := range m.runners {
		if r.tenantID == tenantID {
			localIDs = append(localIDs, id)
		}
	}
	m.runnersMu.RUnlock()
	for _, id := range localIDs {
		m.restartLocal(id)
	}
	if m.nc != nil && m.db != nil && strings.TrimSpace(tenantID) != "" {
		qCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var ids []string
		err := m.db.NewSelect().Model((*channel.Channel)(nil)).Column("id").
			Where("tenant_id = ? AND kind = ?", tenantID, channel.TelegramAccount).Scan(qCtx, &ids)
		cancel()
		if err != nil {
			slog.Warn("list tenant telegram accounts for reconnect broadcast failed", "tenant_id", tenantID, "error", err)
		} else {
			for _, id := range ids {
				m.publishAccountCtrl(id, ctrlRestart)
			}
		}
	}
	m.wake()
}

// credentials 读取工作区 tenantID 配置的 Telegram API ID、API Hash 与独立代理地址，未配置时返回 ErrNotConfigured。
func (m *Manager) credentials(ctx context.Context, tenantID string) (Credentials, error) {
	if m.tgCreds == nil || strings.TrimSpace(tenantID) == "" {
		return Credentials{}, ErrNotConfigured.New()
	}
	cfg, err := m.tgCreds.Tenant(tenantID).Get(ctx)
	if err != nil {
		return Credentials{}, errors.Wrap(err, "load tenant telegram credentials")
	}
	if !cfg.Configured() {
		return Credentials{}, ErrNotConfigured.New()
	}
	return cfg, nil
}

func mtprotoConfig(creds Credentials) MTProtoConfig {
	return MTProtoConfig{APIID: creds.APIID, APIHash: creds.APIHash, ProxyURL: creds.ProxyURL}
}

// Configured 报告工作区 tenantID 是否已配置 Telegram API 凭据。
func (m *Manager) Configured(ctx context.Context, tenantID string) (bool, error) {
	if m.tgCreds == nil || strings.TrimSpace(tenantID) == "" {
		return false, nil
	}
	cfg, err := m.tgCreds.Tenant(tenantID).Get(ctx)
	if err != nil {
		return false, errors.Wrap(err, "load tenant telegram credentials")
	}
	return cfg.Configured(), nil
}

// StartLogin 为成员 sub 启动一次交互式 Telegram 个人号登录（扫码或手机号验证码）。
// accountID 非空时原地重新授权对应个人号（跳过新建配额检查并保留原名称、已有聊天与同步策略）。
func (m *Manager) StartLogin(ctx context.Context, sub identity.Subject, mode LoginMode, name, phone, accountID string) (*LoginSessionDTO, error) {
	if sub.Type != member.Type {
		return nil, channel.ErrNotFound.New()
	}
	accountID = strings.TrimSpace(accountID)
	isReconnect := accountID != ""
	name = strings.TrimSpace(name)
	if isReconnect {
		existing, err := findOwnedAccount(ctx, m.db, sub.Tenant, sub.ID, accountID, false)
		if err != nil {
			return nil, err
		}
		if name == "" {
			name = existing.Name
		}
	}
	if m.checkQuota != nil {
		if err := m.checkQuota(ctx, sub, isReconnect); err != nil {
			return nil, err
		}
	}
	creds, err := m.credentials(ctx, sub.Tenant)
	if err != nil {
		return nil, err
	}
	if mode == "" {
		mode = LoginModeQR
	}
	phone = strings.TrimSpace(phone)
	if mode == LoginModePhone && phone == "" {
		return nil, ErrPhoneRequired.New()
	}

	var drv LoginDriver
	mc := mtprotoConfig(creds)
	if mode == LoginModePhone {
		drv, err = m.backend.StartPhoneLogin(ctx, mc, phone)
	} else {
		drv, err = m.backend.StartQRLogin(ctx, mc)
	}
	if err != nil {
		return nil, ErrLoginFailed.Wrap(err)
	}

	m.pruneExpiredLogins()
	entry := &loginEntry{
		id:              database.NewID(),
		tenantID:        sub.Tenant,
		memberID:        sub.ID,
		targetAccountID: accountID,
		name:            name,
		mode:            mode,
		driver:          drv,
		createdAt:       time.Now().UTC(),
	}
	if m.nc != nil {
		subNATS, err := m.nc.Subscribe(natsLoginPrefix+entry.id, func(msg *nats.Msg) {
			go m.handleLoginRPC(entry, msg)
		})
		if err != nil {
			drv.Close()
			return nil, errors.Wrap(err, "subscribe tgaccount login nats subject")
		}
		entry.sub = subNATS
		_ = m.nc.Flush()
	}
	m.loginsMu.Lock()
	m.logins[entry.id] = entry
	m.loginsMu.Unlock()

	return m.buildLoginDTO(ctx, entry)
}

// GetLogin 查询进行中登录会话的当前状态；若扫码已完成则自动落库并启动长连接。
func (m *Manager) GetLogin(ctx context.Context, sub identity.Subject, loginID string) (*LoginSessionDTO, error) {
	entry, err := m.findLogin(sub, loginID)
	if errors.Is(err, ErrLoginNotFound) && m.nc != nil {
		return m.forwardLoginRPC(ctx, sub, loginID, loginRPCRequest{Op: "get"})
	}
	if err != nil {
		return nil, err
	}
	return m.buildLoginDTO(ctx, entry)
}

// SubmitCode 向手机号登录会话提交短信或 Telegram App 验证码。
func (m *Manager) SubmitCode(ctx context.Context, sub identity.Subject, loginID, code string) (*LoginSessionDTO, error) {
	entry, err := m.findLogin(sub, loginID)
	if errors.Is(err, ErrLoginNotFound) && m.nc != nil {
		return m.forwardLoginRPC(ctx, sub, loginID, loginRPCRequest{Op: "code", Code: code})
	}
	if err != nil {
		return nil, err
	}
	if _, err := entry.driver.SubmitCode(ctx, code); err != nil {
		return nil, err
	}
	return m.buildLoginDTO(ctx, entry)
}

// SubmitPassword 向需要两步验证的登录会话提交 2FA 云密码。
func (m *Manager) SubmitPassword(ctx context.Context, sub identity.Subject, loginID, password string) (*LoginSessionDTO, error) {
	entry, err := m.findLogin(sub, loginID)
	if errors.Is(err, ErrLoginNotFound) && m.nc != nil {
		return m.forwardLoginRPC(ctx, sub, loginID, loginRPCRequest{Op: "password", Password: password})
	}
	if err != nil {
		return nil, err
	}
	if _, err := entry.driver.SubmitPassword(ctx, password); err != nil {
		return nil, err
	}
	return m.buildLoginDTO(ctx, entry)
}

func (m *Manager) findLogin(sub identity.Subject, loginID string) (*loginEntry, error) {
	m.pruneExpiredLogins()
	m.loginsMu.Lock()
	entry := m.logins[loginID]
	m.loginsMu.Unlock()
	if entry == nil || entry.tenantID != sub.Tenant || entry.memberID != sub.ID {
		return nil, ErrLoginNotFound.New()
	}
	return entry, nil
}

func (m *Manager) pruneExpiredLogins() {
	cutoff := time.Now().UTC().Add(-15 * time.Minute)
	m.loginsMu.Lock()
	defer m.loginsMu.Unlock()
	for id, e := range m.logins {
		if e.createdAt.Before(cutoff) {
			e.close()
			delete(m.logins, id)
		}
	}
}

func (m *Manager) closeAllLogins() {
	m.loginsMu.Lock()
	defer m.loginsMu.Unlock()
	for id, e := range m.logins {
		e.close()
		delete(m.logins, id)
	}
}

func (m *Manager) buildLoginDTO(ctx context.Context, entry *loginEntry) (*LoginSessionDTO, error) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	st := entry.driver.State()
	dto := &LoginSessionDTO{
		LoginID:      entry.id,
		Mode:         entry.mode,
		Step:         st.Step,
		QRDataURL:    st.QRDataURL,
		QRExpiresAt:  st.QRExpiresAt,
		PasswordHint: st.PasswordHint,
		Error:        st.Error,
	}
	if st.Step == StepConnected {
		if !entry.persisted {
			acct, err := m.persistConnectedAccount(ctx, entry, st)
			if err != nil {
				return nil, err
			}
			entry.accountDTO = acct
			entry.persisted = true
			entry.driver.Close()
			m.restartLocal(acct.ID)
			m.publishAccountCtrl(acct.ID, ctrlRestart)
			m.wake()
		}
		dto.Account = entry.accountDTO
	}
	return dto, nil
}

// persistConnectedAccount 将登录成功的 Telegram 个人号加密持久化为成员个人商务渠道（指定 targetAccountID 或同号重新登录时原地刷新会话）。
func (m *Manager) persistConnectedAccount(ctx context.Context, entry *loginEntry, st LoginState) (*AccountDTO, error) {
	cipher := encryptSessionBytes(m.crypt, st.SessionData)
	displayName := st.Profile.DisplayName
	if displayName == "" {
		displayName = st.Profile.Username
	}
	name := entry.name
	if name == "" {
		if st.Profile.Username != "" {
			name = "Telegram (@" + st.Profile.Username + ")"
		} else if displayName != "" {
			name = "Telegram (" + displayName + ")"
		} else {
			name = "Telegram 个人号"
		}
	}

	var saved *channel.Channel
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		updateExisting := func(target *channel.Channel) error {
			cfg, err := settingsOf(target)
			if err != nil {
				return err
			}
			cfg.Phone = st.Profile.Phone
			if st.Profile.UserID != 0 {
				cfg.TelegramUserID = st.Profile.UserID
			}
			cfg.Username = st.Profile.Username
			cfg.DisplayName = displayName
			cfg.SessionCipher = cipher
			cfg.Status = StatusConnected
			cfg.LastError = ""
			sm, err := cfg.toMap()
			if err != nil {
				return err
			}
			if entry.name != "" {
				target.Name = entry.name
			}
			target.Enabled = true
			target.Settings = sm
			if _, err := tx.NewUpdate().Model(target).Column("name", "enabled", "settings", "updated_at").WherePK().Exec(ctx); err != nil {
				return errors.Wrap(err, "update reconnected telegram account")
			}
			saved = target
			return nil
		}

		// 1. 若指定了原地重新授权的目标账号 ID，优先更新该渠道行
		if entry.targetAccountID != "" {
			target, err := findOwnedAccount(ctx, tx, entry.tenantID, entry.memberID, entry.targetAccountID, true)
			if err != nil {
				return err
			}
			return updateExisting(target)
		}

		// 2. 若该成员在当前工作区已绑定同一个 Telegram UserID，则原地更新加密会话与状态
		if st.Profile.UserID != 0 {
			var existing []channel.Channel
			if err := tx.NewSelect().Model(&existing).
				Where("tenant_id = ? AND kind = ? AND owner_member_id = ?", entry.tenantID, channel.TelegramAccount, entry.memberID).
				For("UPDATE").Scan(ctx); err != nil {
				return errors.Wrap(err, "find existing telegram account")
			}
			for i := range existing {
				cfg, err := settingsOf(&existing[i])
				if err != nil {
					return err
				}
				if cfg.TelegramUserID == st.Profile.UserID {
					return updateExisting(&existing[i])
				}
			}
		}

		syncDef := DefaultSyncConfig()
		cfg := Settings{
			Phone:          st.Profile.Phone,
			TelegramUserID: st.Profile.UserID,
			Username:       st.Profile.Username,
			DisplayName:    displayName,
			SessionCipher:  cipher,
			Status:         StatusConnected,
			Sync:           &syncDef,
		}
		sm, err := cfg.toMap()
		if err != nil {
			return err
		}
		ownerID := entry.memberID
		ch := &channel.Channel{
			ID:            database.NewID(),
			TenantID:      entry.tenantID,
			Kind:          channel.TelegramAccount,
			Audience:      channel.AudiencePartner,
			Name:          name,
			Settings:      sm,
			OwnerMemberID: &ownerID,
			Enabled:       true,
		}
		if _, err := tx.NewInsert().Model(ch).Exec(ctx); err != nil {
			return errors.Wrap(err, "insert telegram account channel")
		}
		saved = ch
		return nil
	})
	if err != nil {
		return nil, err
	}
	count, err := m.chatCountOf(ctx, saved.TenantID, saved.ID)
	if err != nil {
		return nil, err
	}
	dto, err := toAccountDTO(saved, count)
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// chatCountOf 统计单个 Telegram 个人号渠道在工作区中已同步的商务聊天数量。
func (m *Manager) chatCountOf(ctx context.Context, tenantID, channelID string) (int, error) {
	n, err := m.db.NewSelect().Table("chats").
		Where("tenant_id = ? AND channel_id = ?", tenantID, channelID).
		Count(ctx)
	return int(n), errors.Wrap(err, "count telegram account chats")
}

// chatCountsOf 批量统计多个 Telegram 个人号渠道已同步的商务聊天数量。
func (m *Manager) chatCountsOf(ctx context.Context, tenantID string, channelIDs []string) (map[string]int, error) {
	out := make(map[string]int, len(channelIDs))
	if len(channelIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		ChannelID string `bun:"channel_id"`
		Count     int    `bun:"cnt"`
	}
	err := m.db.NewSelect().Table("chats").
		Column("channel_id").ColumnExpr("count(*) AS cnt").
		Where("tenant_id = ? AND channel_id IN (?)", tenantID, bun.In(channelIDs)).
		Group("channel_id").Scan(ctx, &rows)
	if err != nil {
		return nil, errors.Wrap(err, "count telegram accounts chats")
	}
	for _, r := range rows {
		out[r.ChannelID] = r.Count
	}
	return out, nil
}

// ListAccounts 返回成员 sub 在当前工作区绑定的全部 Telegram 个人号。
func (m *Manager) ListAccounts(ctx context.Context, sub identity.Subject) ([]AccountDTO, error) {
	if sub.Type != member.Type {
		return nil, channel.ErrNotFound.New()
	}
	var rows []channel.Channel
	err := m.db.NewSelect().Model(&rows).
		Where("tenant_id = ? AND kind = ? AND owner_member_id = ?", sub.Tenant, channel.TelegramAccount, sub.ID).
		OrderExpr("created_at ASC, id ASC").Scan(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "list telegram accounts")
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	counts, err := m.chatCountsOf(ctx, sub.Tenant, ids)
	if err != nil {
		return nil, err
	}
	out := make([]AccountDTO, len(rows))
	for i := range rows {
		dto, err := toAccountDTO(&rows[i], counts[rows[i].ID])
		if err != nil {
			return nil, err
		}
		out[i] = dto
	}
	return out, nil
}

// GetAccount 返回成员 sub 拥有的单个 Telegram 个人号完整配置，供个人号配置工作台加载。
func (m *Manager) GetAccount(ctx context.Context, sub identity.Subject, id string) (*AccountDTO, error) {
	if sub.Type != member.Type {
		return nil, channel.ErrNotFound.New()
	}
	ch, err := findOwnedAccount(ctx, m.db, sub.Tenant, sub.ID, id, false)
	if err != nil {
		return nil, err
	}
	count, err := m.chatCountOf(ctx, sub.Tenant, ch.ID)
	if err != nil {
		return nil, err
	}
	dto, err := toAccountDTO(ch, count)
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// UpdateAccount 修改成员个人 Telegram 账号的名称、启用状态、同步策略与通用商务策略，并立即刷新常驻连接器。
func (m *Manager) UpdateAccount(ctx context.Context, sub identity.Subject, id string, params UpdateAccountParams) (*AccountDTO, error) {
	if sub.Type != member.Type {
		return nil, channel.ErrNotFound.New()
	}
	var updated *channel.Channel
	var resolvedSync SyncConfig
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		ch, err := findOwnedAccount(ctx, tx, sub.Tenant, sub.ID, id, true)
		if err != nil {
			return err
		}
		cfg, err := settingsOf(ch)
		if err != nil {
			return err
		}
		if !params.Enabled {
			cfg.Status = StatusDisconnected
		} else if cfg.SessionCipher != "" && cfg.Status == StatusDisconnected {
			cfg.Status = StatusConnected
			cfg.LastError = ""
		}
		if params.Sync != nil {
			norm := NormalizeSyncConfig(*params.Sync)
			cfg.Sync = &norm
		}
		if params.Business != nil {
			bp, err := channel.NormalizeBusinessPolicy(*params.Business)
			if err != nil {
				return err
			}
			cfg.Business = bp
		}
		resolvedSync = cfg.resolvedSync()
		sm, err := cfg.toMap()
		if err != nil {
			return err
		}
		if trimmed := strings.TrimSpace(params.Name); trimmed != "" {
			ch.Name = trimmed
		}
		ch.Enabled = params.Enabled
		ch.Settings = sm
		if _, err := tx.NewUpdate().Model(ch).Column("name", "enabled", "settings", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "update telegram account")
		}
		updated = ch
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 立即更新内存中的同步策略并广播控制信号给长连接持有实例
	m.runnersMu.RLock()
	if r := m.runners[id]; r != nil {
		r.setSync(resolvedSync)
	}
	m.runnersMu.RUnlock()

	if updated.Enabled {
		m.publishAccountCtrl(id, ctrlReload)
	} else {
		m.publishAccountCtrl(id, ctrlDisconnect)
	}
	m.wake()
	count, err := m.chatCountOf(ctx, sub.Tenant, updated.ID)
	if err != nil {
		return nil, err
	}
	dto, err := toAccountDTO(updated, count)
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// ReconnectAccount 清除错误状态并强制重建成员个人 Telegram 账号的 MTProto 长连接。
func (m *Manager) ReconnectAccount(ctx context.Context, sub identity.Subject, id string) (*AccountDTO, error) {
	if sub.Type != member.Type {
		return nil, channel.ErrNotFound.New()
	}
	var updated *channel.Channel
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		ch, err := findOwnedAccount(ctx, tx, sub.Tenant, sub.ID, id, true)
		if err != nil {
			return err
		}
		cfg, err := settingsOf(ch)
		if err != nil {
			return err
		}
		if cfg.SessionCipher == "" {
			return ErrNotConnected.New()
		}
		cfg.Status = StatusDisconnected
		cfg.LastError = ""
		sm, err := cfg.toMap()
		if err != nil {
			return err
		}
		ch.Enabled = true
		ch.Settings = sm
		if _, err := tx.NewUpdate().Model(ch).Column("enabled", "settings", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "reconnect telegram account")
		}
		updated = ch
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.restartLocal(id)
	m.publishAccountCtrl(id, ctrlRestart)
	m.wake()
	slog.InfoContext(ctx, "telegram personal account manual reconnect requested", "channel_id", id)
	count, err := m.chatCountOf(ctx, sub.Tenant, updated.ID)
	if err != nil {
		return nil, err
	}
	dto, err := toAccountDTO(updated, count)
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// DisconnectAccount 断开并清除成员个人 Telegram 账号的加密会话凭据；若尚未产生历史聊天则直接删除渠道行。
func (m *Manager) DisconnectAccount(ctx context.Context, sub identity.Subject, id string) error {
	if sub.Type != member.Type {
		return channel.ErrNotFound.New()
	}
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		ch, err := findOwnedAccount(ctx, tx, sub.Tenant, sub.ID, id, true)
		if err != nil {
			return err
		}
		hasRef, err := tx.NewSelect().Table("conversations").
			Where("tenant_id = ? AND (channel_id = ? OR reply_channel_id = ?)", sub.Tenant, id, id).Exists(ctx)
		if err != nil {
			return errors.Wrap(err, "check telegram account conversations")
		}
		if !hasRef {
			hasIdent, err := tx.NewSelect().Table("contact_identities").
				Where("tenant_id = ? AND channel_id = ?", sub.Tenant, id).Exists(ctx)
			if err != nil {
				return errors.Wrap(err, "check telegram account identities")
			}
			hasRef = hasIdent
		}
		if !hasRef {
			_, err = tx.NewDelete().Model((*channel.Channel)(nil)).Where("id = ? AND tenant_id = ?", id, sub.Tenant).Exec(ctx)
			return errors.Wrap(err, "delete unused telegram account")
		}
		cfg, err := settingsOf(ch)
		if err != nil {
			return err
		}
		cfg.SessionCipher = ""
		cfg.Status = StatusDisconnected
		cfg.LastError = ""
		sm, err := cfg.toMap()
		if err != nil {
			return err
		}
		ch.Enabled = false
		ch.Settings = sm
		_, err = tx.NewUpdate().Model(ch).Column("enabled", "settings", "updated_at").WherePK().Exec(ctx)
		return errors.Wrap(err, "disconnect telegram account")
	})
	if err != nil {
		return err
	}
	m.publishAccountCtrl(id, ctrlDisconnect)
	m.wake()
	return nil
}

// LoadOlderHistory 实现 conversation.ExternalHistoryLoader：
// 按本地最早一条消息的 Telegram 编号（offset_id）向上分页拉取更早历史消息，并以负序号回填至时间线最前端。
func (m *Manager) LoadOlderHistory(ctx context.Context, ch *channel.Channel, chat *conversation.ChatMeta, beforeExternalID string, limit int) (conversation.ExternalHistoryResult, error) {
	if ch == nil || ch.Kind != channel.TelegramAccount || chat == nil || chat.ExternalChatID == "" {
		return conversation.ExternalHistoryResult{Exhausted: true}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 30
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return conversation.ExternalHistoryResult{}, err
	}
	if cfg.SessionCipher == "" {
		return conversation.ExternalHistoryResult{}, ErrNotConnected.New()
	}
	peer, ok := peerFromMeta(chat.ExternalChatID, chat.PeerMeta)
	if !ok {
		return conversation.ExternalHistoryResult{}, ErrPeerNotFound.New()
	}
	offsetID := 0
	if id, parsed := parseExternalMessageID(beforeExternalID); parsed {
		offsetID = id
	}
	msgs, resolvedPeer, err := m.fetchHistory(ctx, ch, peer, offsetID, limit)
	if err != nil {
		return conversation.ExternalHistoryResult{}, err
	}
	// 按消息编号降序排列：commitBackfill 为每条历史分配递减的非正序号，保证时间线按 seq ASC 严格从旧到新有序
	slices.SortFunc(msgs, func(a, b IncomingMessage) int { return b.MessageID - a.MessageID })
	syncCfg := cfg.resolvedSync()
	imported := 0
	for _, msg := range msgs {
		if offsetID > 0 && msg.MessageID >= offsetID {
			continue
		}
		added, err := m.ingestMessage(ctx, ch, syncCfg, nil, resolvedPeer, msg, true)
		if err != nil {
			slog.WarnContext(ctx, "backfill telegram history message failed", "channel_id", ch.ID, "peer", resolvedPeer.ExternalChatID, "error", err)
			continue
		}
		if added {
			imported++
		}
	}
	exhausted := len(msgs) < limit
	return conversation.ExternalHistoryResult{
		Imported:  imported,
		Exhausted: exhausted,
	}, nil
}

// SyncMute 实现 conversation.ExternalMuteSyncer：将渠道归属成员在工作区切换的静音免打扰状态写回 Telegram 官方客户端，
// 同步成功后更新本地 chats.peer_meta.notify_mute 以与单对话显式覆写保持一致。
func (m *Manager) SyncMute(ctx context.Context, ch *channel.Channel, chat *conversation.ChatMeta, muted bool) error {
	if ch == nil || ch.Kind != channel.TelegramAccount || !ch.Enabled || chat == nil || chat.ExternalChatID == "" {
		return nil
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return err
	}
	if cfg.SessionCipher == "" {
		return ErrNotConnected.New()
	}
	peer, ok := peerFromMeta(chat.ExternalChatID, chat.PeerMeta)
	if !ok {
		return ErrPeerNotFound.New()
	}
	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			peer = refreshed
		}
	}
	err = m.setPeerMutedOnce(ctx, ch, peer, muted)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			peer = refreshed
			err = m.setPeerMutedOnce(ctx, ch, peer, muted)
		}
	}
	if err != nil {
		return err
	}
	state := MuteUnmuted
	if muted {
		state = MuteMuted
	}
	if err := m.updateChatNotifyMute(ctx, ch.TenantID, ch.ID, peer.ExternalChatID, state); err != nil {
		return err
	}
	slog.InfoContext(ctx, "synced mute state to telegram", "channel_id", ch.ID, "peer", peer.ExternalChatID, "muted", muted)
	return nil
}

// setPeerMutedOnce 通过本地长连接、跨实例 NATS RPC 或单次连接向 Telegram 写入单个对话的静音状态。
func (m *Manager) setPeerMutedOnce(ctx context.Context, ch *channel.Channel, peer Peer, muted bool) error {
	if cli := m.localClient(ch.ID); cli != nil {
		return cli.SetPeerMuted(ctx, peer, muted)
	}
	if m.nc != nil {
		_, err := m.requestAccountRPC(ctx, ch.ID, accountRPCRequest{Op: "set_peer_muted", Peer: peer, Muted: muted}, rpcCallTimeout)
		return err
	}
	return m.withOneShotClient(ctx, ch, func(ctx context.Context, cli LiveClient) error {
		return cli.SetPeerMuted(ctx, peer, muted)
	})
}

// ListGroupBotCommands 实现 conversation.ExternalBotCommandsLoader：读取 Telegram 个人号群聊内全部机器人的斜杠命令，
// 并使用短期进程内缓存避免频繁切群触发 MTProto 限流；当收到 UpdateBotCommands 事件或连接重置时自动失效缓存。
func (m *Manager) ListGroupBotCommands(ctx context.Context, ch *channel.Channel, chat *conversation.ChatMeta) ([]conversation.ExternalBotCommand, error) {
	if ch == nil || ch.Kind != channel.TelegramAccount || !ch.Enabled || chat == nil || chat.ExternalChatID == "" {
		return []conversation.ExternalBotCommand{}, nil
	}
	peer, ok := peerFromMeta(chat.ExternalChatID, chat.PeerMeta)
	if !ok {
		return nil, ErrPeerNotFound.New()
	}
	if !peer.IsGroup {
		return []conversation.ExternalBotCommand{}, nil
	}
	cacheKey := botCommandsCacheKey(ch.ID, peer.ExternalChatID)
	now := time.Now()
	if cached, hit := m.getCachedBotCommands(cacheKey, now); hit {
		return cached, nil
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return nil, err
	}
	if cfg.SessionCipher == "" {
		return nil, ErrNotConnected.New()
	}
	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			peer = refreshed
		}
	}
	cmds, err := m.listGroupBotCommandsOnce(ctx, ch, peer)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			peer = refreshed
			cmds, err = m.listGroupBotCommandsOnce(ctx, ch, peer)
		}
	}
	if err != nil {
		return nil, err
	}
	if cmds == nil {
		cmds = []conversation.ExternalBotCommand{}
	}
	m.setCachedBotCommands(cacheKey, cmds, time.Now().Add(botCommandsCacheTTL))
	return slices.Clone(cmds), nil
}

// listGroupBotCommandsOnce 通过本地长连接、跨实例 NATS RPC 或单次连接拉取群内机器人命令列表。
func (m *Manager) listGroupBotCommandsOnce(ctx context.Context, ch *channel.Channel, peer Peer) ([]conversation.ExternalBotCommand, error) {
	if cli := m.localClient(ch.ID); cli != nil {
		return cli.ListGroupBotCommands(ctx, peer)
	}
	if m.nc != nil {
		resp, err := m.requestAccountRPC(ctx, ch.ID, accountRPCRequest{Op: "list_group_bot_commands", Peer: peer}, rpcCallTimeout)
		if err != nil {
			return nil, err
		}
		return resp.BotCommands, nil
	}
	var out []conversation.ExternalBotCommand
	err := m.withOneShotClient(ctx, ch, func(ctx context.Context, cli LiveClient) error {
		var err error
		out, err = cli.ListGroupBotCommands(ctx, peer)
		return err
	})
	return out, err
}

// botCommandsCacheKey 组合渠道与外部群标识作为机器人命令缓存键。
func botCommandsCacheKey(channelID, externalChatID string) string {
	return channelID + "|" + externalChatID
}

// getCachedBotCommands 返回未过期的群机器人命令副本，未命中或已过期时返回 false。
func (m *Manager) getCachedBotCommands(key string, now time.Time) ([]conversation.ExternalBotCommand, bool) {
	m.botCommandsMu.RLock()
	entry, ok := m.botCommands[key]
	m.botCommandsMu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return slices.Clone(entry.items), true
}

// setCachedBotCommands 将群机器人命令副本写入进程内短期缓存。
func (m *Manager) setCachedBotCommands(key string, items []conversation.ExternalBotCommand, expiresAt time.Time) {
	m.botCommandsMu.Lock()
	m.botCommands[key] = botCommandsCacheEntry{
		items:     slices.Clone(items),
		expiresAt: expiresAt,
	}
	m.botCommandsMu.Unlock()
}

// invalidateBotCommands 清除指定群聊的机器人命令缓存。
func (m *Manager) invalidateBotCommands(channelID, externalChatID string) {
	m.botCommandsMu.Lock()
	delete(m.botCommands, botCommandsCacheKey(channelID, externalChatID))
	m.botCommandsMu.Unlock()
}

// invalidateChannelBotCommands 清除指定个人号渠道下的全部群机器人命令缓存。
func (m *Manager) invalidateChannelBotCommands(channelID string) {
	prefix := channelID + "|"
	m.botCommandsMu.Lock()
	for k := range m.botCommands {
		if strings.HasPrefix(k, prefix) {
			delete(m.botCommands, k)
		}
	}
	m.botCommandsMu.Unlock()
}

// updateChatNotifyMute 更新 chats.peer_meta 中的单对话三态静音覆写标记。
func (m *Manager) updateChatNotifyMute(ctx context.Context, tenantID, channelID, externalChatID string, state MuteState) error {
	if state == "" {
		state = MuteDefault
	}
	patch := map[string]any{peerMetaNotifyMuteKey: string(state)}
	_, err := m.db.NewUpdate().Table("chats").
		Set("peer_meta = COALESCE(peer_meta, '{}'::jsonb) || ?::jsonb", patch).
		Set("updated_at = ?", database.Now()).
		Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", tenantID, channelID, externalChatID).
		Exec(ctx)
	return errors.Wrap(err, "persist telegram chat notify mute state")
}

// handleNotifyUpdate 处理来自 Telegram 官方客户端的实时通知静音变更：
// 单对话变更立即更新对应会话静音状态；全局单聊/群聊默认变更重算该类别下所有未单独覆写的会话。
func (m *Manager) handleNotifyUpdate(ctx context.Context, ch *channel.Channel, runner *accountRunner, upd NotifyUpdate) error {
	if !ch.IsPersonal() {
		return nil
	}
	ownerID := *ch.OwnerMemberID
	switch upd.Scope {
	case NotifyScopePeer:
		var row struct {
			ConversationID string                `bun:"conversation_id"`
			Mode           conversation.ChatMode `bun:"mode"`
		}
		err := m.db.NewSelect().Table("chats").Column("conversation_id", "mode").
			Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", ch.TenantID, ch.ID, upd.ExternalChatID).
			Scan(ctx, &row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "load telegram chat for notify update")
		}
		state := upd.State
		if state == "" {
			state = MuteDefault
		}
		if err := m.updateChatNotifyMute(ctx, ch.TenantID, ch.ID, upd.ExternalChatID, state); err != nil {
			return err
		}
		effective := runner.getNotifyDefaults().Resolve(row.Mode == conversation.ChatGroup, state)
		changed, err := conversation.SyncMemberMute(ctx, m.db, m.hub, ch.TenantID, ownerID, row.ConversationID, effective)
		if err != nil {
			return err
		}
		if changed {
			slog.InfoContext(ctx, "synced telegram peer mute update", "channel_id", ch.ID, "peer", upd.ExternalChatID, "muted", effective)
		}
		return nil
	case NotifyScopeUsers, NotifyScopeChats:
		defaultMuted := upd.State == MuteMuted
		mode := conversation.ChatDirect
		if upd.Scope == NotifyScopeChats {
			mode = conversation.ChatGroup
		}
		runner.updateNotifyDefaults(func(d *NotifyDefaults) {
			if upd.Scope == NotifyScopeChats {
				d.ChatsMuted = defaultMuted
			} else {
				d.UsersMuted = defaultMuted
			}
		})
		var convIDs []string
		err := m.db.NewSelect().Table("chats").Column("conversation_id").
			Where("tenant_id = ? AND channel_id = ? AND mode = ? AND COALESCE(peer_meta->>?, ?) = ?",
				ch.TenantID, ch.ID, mode, peerMetaNotifyMuteKey, string(MuteDefault), string(MuteDefault)).
			Scan(ctx, &convIDs)
		if err != nil {
			return errors.Wrap(err, "load telegram chats inheriting notify defaults")
		}
		if len(convIDs) == 0 {
			return nil
		}
		states := make(map[string]bool, len(convIDs))
		for _, id := range convIDs {
			states[id] = defaultMuted
		}
		changed, err := conversation.SyncMemberMutes(ctx, m.db, m.hub, ch.TenantID, ownerID, states)
		if err != nil {
			return err
		}
		if changed > 0 {
			slog.InfoContext(ctx, "synced telegram default notify update", "channel_id", ch.ID, "scope", upd.Scope, "muted", defaultMuted, "changed", changed)
		}
		return nil
	default:
		return nil
	}
}

// syncDialogsOnReady 在 Telegram 个人号长连接就绪后自动同步全局通知默认规则、最近活跃的单聊与群聊、静音状态及其最新预览消息。
func (m *Manager) syncDialogsOnReady(ctx context.Context, ch *channel.Channel, runner *accountRunner, cli LiveClient) {
	if m.receive == nil || cli == nil {
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	defaults, err := cli.GetNotifyDefaults(syncCtx)
	if err != nil {
		slog.WarnContext(ctx, "load telegram notify defaults failed", "channel_id", ch.ID, "error", err)
	} else if runner != nil {
		runner.setNotifyDefaults(defaults)
	}
	dialogs, err := cli.ListDialogs(syncCtx, 100)
	if err != nil {
		slog.WarnContext(ctx, "initial telegram dialogs sync failed", "channel_id", ch.ID, "error", err)
		return
	}
	sys := identity.Subject{Type: identity.System, ID: "tgaccount:" + ch.ID, Tenant: ch.TenantID}
	syncCfg := runner.getSync()
	synced := 0
	muteStates := make(map[string]bool, len(dialogs))
	for _, entry := range dialogs {
		if syncCtx.Err() != nil {
			return
		}
		peer := entry.Peer
		from := ""
		fromName := ""
		if !peer.IsGroup {
			from = peer.ExternalChatID
			fromName = peer.Title
		}
		notifyMute := entry.NotifyMute
		if notifyMute == "" {
			notifyMute = MuteDefault
		}
		peerMeta := peer.toMetaMap()
		peerMeta[peerMetaNotifyMuteKey] = string(notifyMute)
		convID, _, err := m.receive.EnsureExternalChat(syncCtx, sys, conversation.EnsureExternalChatParams{
			ChannelID:      ch.ID,
			ExternalChatID: peer.ExternalChatID,
			IsGroup:        peer.IsGroup,
			ChatTitle:      peer.Title,
			From:           from,
			FromName:       fromName,
			LastMessageAt:  entry.LastMessageAt,
			PeerMeta:       peerMeta,
		})
		if err != nil {
			slog.WarnContext(ctx, "ensure telegram external chat failed", "channel_id", ch.ID, "peer", peer.ExternalChatID, "error", err)
			continue
		}
		if convID != "" {
			muteStates[convID] = defaults.Resolve(peer.IsGroup, notifyMute)
		}
		if entry.LastMessage != nil {
			if added, err := m.ingestMessage(syncCtx, ch, syncCfg, runner, peer, *entry.LastMessage, true); err != nil {
				slog.WarnContext(ctx, "ingest initial telegram preview failed", "channel_id", ch.ID, "peer", peer.ExternalChatID, "error", err)
			} else if added {
				synced++
			}
		}
	}
	mutesChanged := 0
	if ch.IsPersonal() && len(muteStates) > 0 {
		n, err := conversation.SyncMemberMutes(syncCtx, m.db, m.hub, ch.TenantID, *ch.OwnerMemberID, muteStates)
		if err != nil {
			slog.WarnContext(ctx, "sync initial telegram dialog mutes failed", "channel_id", ch.ID, "error", err)
		} else {
			mutesChanged = n
		}
	}
	slog.InfoContext(ctx, "telegram personal account dialogs synced",
		"channel_id", ch.ID, "dialogs", len(dialogs), "previews_imported", synced, "mutes_changed", mutesChanged)
}

func (m *Manager) localClient(channelID string) LiveClient {
	m.runnersMu.RLock()
	r := m.runners[channelID]
	m.runnersMu.RUnlock()
	if r == nil {
		return nil
	}
	return r.getClient()
}

// withOneShotClient 仅在无 NATS 的单进程场景下使用已加密会话临时连接 Telegram。
func (m *Manager) withOneShotClient(ctx context.Context, ch *channel.Channel, fn func(context.Context, LiveClient) error) error {
	creds, err := m.credentials(ctx, ch.TenantID)
	if err != nil {
		return err
	}
	storage := &dbSessionStorage{db: m.db, crypt: m.crypt, tenantID: ch.TenantID, channelID: ch.ID}
	return m.backend.RunOneShot(ctx, mtprotoConfig(creds), storage, fn)
}

func (m *Manager) fetchDialogs(ctx context.Context, ch *channel.Channel, limit int) ([]DialogEntry, error) {
	if cli := m.localClient(ch.ID); cli != nil {
		return cli.ListDialogs(ctx, limit)
	}
	if m.nc != nil {
		resp, err := m.requestAccountRPC(ctx, ch.ID, accountRPCRequest{Op: "list_dialogs", Limit: limit}, rpcCallTimeout)
		if err != nil {
			return nil, err
		}
		return resp.Dialogs, nil
	}
	var out []DialogEntry
	err := m.withOneShotClient(ctx, ch, func(ctx context.Context, cli LiveClient) error {
		var err error
		out, err = cli.ListDialogs(ctx, limit)
		return err
	})
	return out, err
}

// needsAccessHash 报告目标 Telegram 对端类型在 MTProto 请求中是否依赖 access_hash。
func needsAccessHash(peerType string) bool {
	return peerType == "user" || peerType == "channel"
}

// lookupChatPeer 从 chats.peer_meta 读取目标外部对话的 MTProto 访问元数据；无记录时按 externalChatID 兜底解析。
func (m *Manager) lookupChatPeer(ctx context.Context, tenantID, channelID, externalChatID string) (Peer, error) {
	var row struct {
		PeerMeta map[string]any `bun:"peer_meta,type:jsonb"`
	}
	err := m.db.NewSelect().Table("chats").Column("peer_meta").
		Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", tenantID, channelID, externalChatID).
		Scan(ctx, &row)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Peer{}, errors.Wrap(err, "load telegram chat peer meta")
	}
	peer, ok := peerFromMeta(externalChatID, row.PeerMeta)
	if !ok {
		return Peer{}, ErrPeerNotFound.New()
	}
	return peer, nil
}

// refreshPeerAccessHash 从 Telegram 重新拉取对话列表以更新单个对端的 access_hash，并写回 chats.peer_meta。
func (m *Manager) refreshPeerAccessHash(ctx context.Context, ch *channel.Channel, peer Peer) (Peer, bool) {
	if !needsAccessHash(peer.PeerType) {
		return peer, false
	}
	dialogs, err := m.fetchDialogs(ctx, ch, 300)
	if err != nil {
		slog.WarnContext(ctx, "refresh telegram peer access_hash failed", "channel_id", ch.ID, "peer", peer.ExternalChatID, "error", err)
		return peer, false
	}
	var fresh *Peer
	for i := range dialogs {
		if dialogs[i].Peer.ExternalChatID == peer.ExternalChatID {
			p := dialogs[i].Peer
			fresh = &p
			break
		}
	}
	if fresh == nil || fresh.AccessHash == 0 || fresh.AccessHash == peer.AccessHash {
		return peer, false
	}

	refreshed := peer
	refreshed.AccessHash = fresh.AccessHash
	if fresh.Title != "" {
		refreshed.Title = fresh.Title
	}
	if fresh.Username != "" {
		refreshed.Username = fresh.Username
	}
	if _, err := m.db.NewUpdate().Table("chats").
		Set("peer_meta = COALESCE(peer_meta, '{}'::jsonb) || ?::jsonb", refreshed.toMetaMap()).
		Set("updated_at = ?", database.Now()).
		Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", ch.TenantID, ch.ID, peer.ExternalChatID).
		Exec(ctx); err != nil {
		slog.WarnContext(ctx, "persist refreshed telegram peer access_hash failed", "channel_id", ch.ID, "peer", peer.ExternalChatID, "error", err)
		return refreshed, true
	}
	slog.InfoContext(ctx, "refreshed telegram peer access_hash", "channel_id", ch.ID, "peer", peer.ExternalChatID)
	return refreshed, true
}

// fetchHistoryOnce 通过本地长连接、NATS RPC 或单次连接拉取指定对端早于 offsetID 的历史消息。
func (m *Manager) fetchHistoryOnce(ctx context.Context, ch *channel.Channel, peer Peer, offsetID int, limit int) ([]IncomingMessage, error) {
	if cli := m.localClient(ch.ID); cli != nil {
		return cli.FetchHistory(ctx, peer, offsetID, limit)
	}
	if m.nc != nil {
		resp, err := m.requestAccountRPC(ctx, ch.ID, accountRPCRequest{Op: "fetch_history", Peer: peer, OffsetID: offsetID, Limit: limit}, rpcCallTimeout)
		if err != nil {
			return nil, err
		}
		return resp.History, nil
	}
	var out []IncomingMessage
	err := m.withOneShotClient(ctx, ch, func(ctx context.Context, cli LiveClient) error {
		var err error
		out, err = cli.FetchHistory(ctx, peer, offsetID, limit)
		return err
	})
	return out, err
}

// fetchHistory 拉取指定对端早于 offsetID 的历史消息；当 access_hash 缺失或触发 PEER_ID_INVALID 时自动刷新一次并重试。
func (m *Manager) fetchHistory(ctx context.Context, ch *channel.Channel, peer Peer, offsetID int, limit int) ([]IncomingMessage, Peer, error) {
	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			peer = refreshed
		}
	}
	msgs, err := m.fetchHistoryOnce(ctx, ch, peer, offsetID, limit)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := m.refreshPeerAccessHash(ctx, ch, peer); ok {
			msgs, err = m.fetchHistoryOnce(ctx, ch, refreshed, offsetID, limit)
			return msgs, refreshed, err
		}
	}
	return msgs, peer, err
}

// Run 常驻同步循环：按周期或变更通知自动为每个启用且已授权的 Telegram 个人号维护 MTProto 长连接。
func (m *Manager) Run(ctx context.Context) error {
	defer m.closeAllLogins()
	return m.ensureSupervisor().Run(ctx)
}

func (m *Manager) loadDesiredAccounts(ctx context.Context) (map[string]tgSpec, error) {
	if m.tgCreds == nil {
		return map[string]tgSpec{}, nil
	}
	var rows []channel.Channel
	err := m.db.NewSelect().Model(&rows).
		Where("kind = ? AND enabled = TRUE AND owner_member_id IS NOT NULL", channel.TelegramAccount).
		Where("EXISTS (SELECT 1 FROM tenants t WHERE t.id = channel.tenant_id AND t.disabled_at IS NULL)").
		Scan(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "load active telegram accounts for sync")
	}

	// 按工作区独立加载 MTProto 凭据与代理，单个工作区未配置或读取失败不影响其他工作区
	tenantCreds := map[string]MTProtoConfig{}
	tenantLoaded := map[string]bool{}
	desired := map[string]tgSpec{}
	for _, ch := range rows {
		cfg, err := settingsOf(&ch)
		if err != nil || cfg.SessionCipher == "" || cfg.Status == StatusAuthExpired {
			continue
		}
		if !tenantLoaded[ch.TenantID] {
			tenantLoaded[ch.TenantID] = true
			creds, err := m.credentials(ctx, ch.TenantID)
			if err == nil {
				tenantCreds[ch.TenantID] = mtprotoConfig(creds)
			} else if !errors.Is(err, ErrNotConfigured) {
				slog.WarnContext(ctx, "load tenant telegram credentials during reconcile", "tenant_id", ch.TenantID, "error", err)
			}
		}
		mc, ok := tenantCreds[ch.TenantID]
		if !ok {
			continue
		}
		desired[ch.ID] = tgSpec{
			channel: ch,
			creds:   mc,
			sync:    cfg.resolvedSync(),
		}
	}
	return desired, nil
}

func (m *Manager) runAccount(runCtx context.Context, id string, spec tgSpec, ready func()) error {
	ch := spec.channel
	storage := &dbSessionStorage{db: m.db, crypt: m.crypt, tenantID: ch.TenantID, channelID: id}
	runner := &accountRunner{channelID: id, tenantID: ch.TenantID, creds: spec.creds}
	runner.setSync(spec.sync)

	m.runnersMu.Lock()
	m.runners[id] = runner
	m.runnersMu.Unlock()
	defer func() {
		m.runnersMu.Lock()
		if m.runners[id] == runner {
			delete(m.runners, id)
		}
		m.runnersMu.Unlock()
		runner.setClient(nil)
		m.invalidateChannelBotCommands(id)
	}()

	runCtx, cancelRun := context.WithCancel(runCtx)
	defer cancelRun()

	var restartRequested, stopRequested atomic.Bool
	var subsMu sync.Mutex
	var subs []*nats.Subscription
	cleanupSubs := func() {
		subsMu.Lock()
		list := subs
		subs = nil
		subsMu.Unlock()
		for _, s := range list {
			_ = s.Unsubscribe()
		}
	}
	defer cleanupSubs()

	runErr := m.backend.RunAccount(runCtx, spec.creds, storage, AccountCallbacks{
		OnMessage: func(msgCtx context.Context, msg IncomingMessage) error {
			peer := msg.Peer
			if peer.ExternalChatID == "" {
				peer.ExternalChatID = msg.ExternalChatID
			}
			if peer.PeerType == "" || peer.PeerID == 0 {
				pt, pid, ok := parsePeerKey(peer.ExternalChatID)
				if !ok {
					return nil
				}
				peer.PeerType = pt
				peer.PeerID = pid
				peer.IsGroup = pt == "chat" || pt == "channel"
			}
			_, ingestErr := m.ingestMessage(msgCtx, &ch, runner.getSync(), runner, peer, msg, false)
			return ingestErr
		},
		OnMessageEdited: func(editCtx context.Context, ev MessageEditEvent) error {
			if m.syncEdit == nil || ev.MessageID <= 0 {
				return nil
			}
			_, err := m.syncEdit.Handle(editCtx, conversation.SyncExternalEditParams{
				TenantID:      ch.TenantID,
				ChannelID:     ch.ID,
				ScopeKey:      ev.ScopeKey,
				ExternalMsgID: strconv.Itoa(ev.MessageID),
				Text:          ev.Text,
				EditedAt:      ev.EditedAt,
			})
			return err
		},
		OnMessagesDeleted: func(delCtx context.Context, ev MessageDeleteEvent) error {
			if m.syncDelete == nil || len(ev.MessageIDs) == 0 {
				return nil
			}
			ids := make([]string, 0, len(ev.MessageIDs))
			for _, mid := range ev.MessageIDs {
				if mid > 0 {
					ids = append(ids, strconv.Itoa(mid))
				}
			}
			if len(ids) == 0 {
				return nil
			}
			_, err := m.syncDelete.Handle(delCtx, conversation.SyncExternalDeleteParams{
				TenantID:       ch.TenantID,
				ChannelID:      ch.ID,
				ScopeKey:       ev.ScopeKey,
				ExternalMsgIDs: ids,
				DeletedAt:      database.Now(),
			})
			return err
		},
		OnNotify: func(notifyCtx context.Context, upd NotifyUpdate) error {
			return m.handleNotifyUpdate(notifyCtx, &ch, runner, upd)
		},
		OnBotCommands: func(cmdCtx context.Context, externalChatID string) {
			m.invalidateBotCommands(id, externalChatID)
			slog.InfoContext(cmdCtx, "invalidated telegram group bot commands cache", "channel_id", id, "peer", externalChatID)
		},
		OnReady: func(cli LiveClient) {
			runner.setClient(cli)
			ready()
			if m.nc != nil {
				if rpcSub, subErr := m.nc.Subscribe(natsRPCPrefix+id, func(msg *nats.Msg) {
					go m.handleAccountRPC(runCtx, &ch, cli, msg)
				}); subErr != nil {
					slog.WarnContext(runCtx, "subscribe tgaccount nats rpc failed", "channel_id", id, "error", subErr)
				} else {
					subsMu.Lock()
					subs = append(subs, rpcSub)
					subsMu.Unlock()
				}
				if ctrlSub, subErr := m.nc.Subscribe(natsCtrlPrefix+id, func(msg *nats.Msg) {
					m.handleAccountCtrl(runCtx, ch.TenantID, id, runner, &restartRequested, &stopRequested, cancelRun, msg.Data)
				}); subErr != nil {
					slog.WarnContext(runCtx, "subscribe tgaccount nats ctrl failed", "channel_id", id, "error", subErr)
				} else {
					subsMu.Lock()
					subs = append(subs, ctrlSub)
					subsMu.Unlock()
				}
				_ = m.nc.Flush()
			}
			m.recordStatus(runCtx, ch.TenantID, id, StatusConnected, "")
			slog.InfoContext(runCtx, "telegram personal account connected", "channel_id", id)
			go m.syncDialogsOnReady(runCtx, &ch, runner, cli)
		},
	})
	if stopRequested.Load() {
		return fmt.Errorf("%w: %w", lock.ErrStop, errCtrlStopped)
	}
	if restartRequested.Load() && runCtx.Err() == nil {
		return lock.ErrRestart
	}
	if errors.Is(runErr, ErrNotConnected) {
		return fmt.Errorf("%w: %w", lock.ErrStop, runErr)
	}
	return runErr
}

func (m *Manager) recordStatus(ctx context.Context, tenantID, channelID string, status AccountStatus, lastErr string) {
	_, err := m.db.NewRaw(`UPDATE channels
		SET settings = jsonb_set(jsonb_set(settings, '{status}', to_jsonb(?::text), true), '{last_error}', to_jsonb(?::text), true),
		    updated_at = ?
		WHERE id = ? AND tenant_id = ? AND enabled = TRUE AND COALESCE(settings->>'session_cipher', '') <> ''`,
		string(status), lastErr, time.Now().UTC(), channelID, tenantID).Exec(ctx)
	if err != nil {
		slog.WarnContext(ctx, "update telegram account status", "channel_id", channelID, "error", err)
	}
}

// touchLastSynced 节流刷新渠道 settings.last_synced_at，展示最近同步活跃时间。
func (m *Manager) touchLastSynced(ctx context.Context, tenantID, channelID string, runner *accountRunner) {
	at := time.Now().UTC()
	if !runner.shouldTouchSync(at) {
		return
	}
	_, err := m.db.NewRaw(`UPDATE channels
		SET settings = jsonb_set(settings, '{last_synced_at}', to_jsonb(?::text), true)
		WHERE id = ? AND tenant_id = ?`,
		at.Format(time.RFC3339Nano), channelID, tenantID).Exec(ctx)
	if err != nil {
		slog.WarnContext(ctx, "update telegram account last_synced_at", "channel_id", channelID, "error", err)
	}
}

// ingestMessage 按同步策略将一条 Telegram 单聊或群聊消息写入外部商务聊天，过滤未提及群消息及本平台回声。
// backfill 为 true 时按历史回填写入时间线最前端（分配 seq <= 0、历史媒体按需下载、不触发自动翻译与未读推送）。
// 返回值为 true 表示成功写入了一条新消息（非去重或过滤）。
func (m *Manager) ingestMessage(ctx context.Context, ch *channel.Channel, syncCfg SyncConfig, runner *accountRunner, peer Peer, msg IncomingMessage, backfill bool) (bool, error) {
	if m.receive == nil {
		return false, nil
	}
	if msg.FromOwner && !syncCfg.SyncOutgoing {
		return false, nil
	}
	if peer.IsGroup && syncCfg.GroupMode == GroupSyncMentionsOnly && !msg.FromOwner && !msg.Mentioned {
		return false, nil
	}

	var incomingAtts []conversation.IncomingAttachment
	if syncCfg.SyncMedia && len(msg.Media) > 0 {
		incomingAtts = make([]conversation.IncomingAttachment, 0, len(msg.Media))
		for _, item := range msg.Media {
			if item.SourceRef == "" {
				continue
			}
			autoFetch := item.AutoFetch && !backfill
			incomingAtts = append(incomingAtts, conversation.IncomingAttachment{
				Kind:           item.Kind,
				Filename:       item.Filename,
				ContentType:    item.ContentType,
				Size:           item.Size,
				Width:          item.Width,
				Height:         item.Height,
				DurationMs:     item.DurationMs,
				IsVoice:        item.IsVoice,
				SourceRef:      item.SourceRef,
				ThumbSourceRef: item.ThumbSourceRef,
				AutoFetch:      autoFetch,
			})
		}
	}
	if strings.TrimSpace(msg.Text) == "" && len(incomingAtts) == 0 {
		return false, nil
	}

	extID := formatExternalMessageID(peer.ExternalChatID, msg.MessageID)
	// 若本平台刚通过 Connector.Send 发出该消息，timeline_item_external_refs 已记录相同外部编号，跳过回声避免重复
	if msg.FromOwner && msg.MessageID > 0 {
		alreadySent, err := m.db.NewSelect().Table("timeline_item_external_refs").
			Where("channel_id = ? AND scope_key = ? AND external_msg_id = ?", ch.ID, peer.scopeKey(), strconv.Itoa(msg.MessageID)).
			Exists(ctx)
		if err != nil {
			return false, errors.Wrap(err, "check outgoing telegram echo")
		}
		if alreadySent {
			return false, nil
		}
	}
	from := msg.SenderID
	fromName := msg.SenderName
	if !peer.IsGroup {
		// 1:1 单聊无论收发均锚定对方联系人
		from = peer.ExternalChatID
		if fromName == "" {
			fromName = peer.Title
		}
	} else if from == "" && !msg.FromOwner {
		from = peer.ExternalChatID + ":unknown"
		fromName = peer.Title
	}
	peerMeta := peer.toMetaMap()
	var ownerMuted *bool
	if !backfill && ch.IsPersonal() {
		exists, err := m.db.NewSelect().Table("chats").
			Where("tenant_id = ? AND channel_id = ? AND external_chat_id = ?", ch.TenantID, ch.ID, peer.ExternalChatID).
			Exists(ctx)
		if err != nil {
			return false, errors.Wrap(err, "check existing telegram chat before ingest")
		}
		if !exists {
			override := MuteDefault
			if runner != nil {
				if cli := runner.getClient(); cli != nil {
					if state, err := cli.GetPeerMuteState(ctx, peer); err != nil {
						slog.WarnContext(ctx, "load telegram peer mute state for new chat failed", "channel_id", ch.ID, "peer", peer.ExternalChatID, "error", err)
					} else if state != "" {
						override = state
					}
				}
			}
			peerMeta[peerMetaNotifyMuteKey] = string(override)
			effective := runner.getNotifyDefaults().Resolve(peer.IsGroup, override)
			ownerMuted = &effective
		}
	}

	var refs []channel.ExternalRef
	if msg.MessageID > 0 {
		refs = []channel.ExternalRef{{
			ScopeKey:  peer.scopeKey(),
			MessageID: strconv.Itoa(msg.MessageID),
			Seq:       0,
		}}
	}
	createdAt := msg.CreatedAt
	sys := identity.Subject{Type: identity.System, ID: "tgaccount:" + ch.ID, Tenant: ch.TenantID}
	rec, err := m.receive.Handle(ctx, sys, conversation.ReceiveParams{
		ChannelID:           ch.ID,
		From:                from,
		FromName:            fromName,
		ExternalID:          extID,
		ExternalChatID:      peer.ExternalChatID,
		IsGroup:             peer.IsGroup,
		ChatTitle:           peer.Title,
		FromOwner:           msg.FromOwner,
		CreatedAt:           &createdAt,
		EditedAt:            msg.EditedAt,
		ExternalRefs:        refs,
		Text:                msg.Text,
		IncomingAttachments: incomingAtts,
		Backfill:            backfill,
		PeerMeta:            peerMeta,
		OwnerMuted:          ownerMuted,
	})
	if errors.Is(err, contact.ErrBlocked) {
		slog.InfoContext(ctx, "drop inbound tgaccount message from blocked contact", "channel_id", ch.ID, "from", from)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !rec.Duplicate {
		m.touchLastSynced(ctx, ch.TenantID, ch.ID, runner)
	}
	return !rec.Duplicate, nil
}

// Connector 返回实现 channel.Connector 与 channel.MediaFetcher 的 Telegram 个人号连接器。
func (m *Manager) Connector() channel.Connector { return connector{mgr: m} }

type connector struct {
	mgr *Manager
}

var (
	_ channel.MediaFetcher   = connector{}
	_ channel.MediaIngestor  = connector{}
	_ channel.MessageMutator = connector{}
)

func (connector) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		Transport:          channel.TransportLongConnection,
		MessageTypes:       []string{"text", "image", "video", "audio", "file"},
		SupportsDirect:     true,
		SupportsGroup:      true,
		SupportsReplyTo:    true,
		SupportsEdit:       true,
		SupportsDelete:     true,
		SupportsDeleteMode: true,
		ReadReceipts:       false,
	}
}

// IngestMedia 实现 channel.MediaIngestor：在持有长连接的实例上直接把 MTProto 媒体流式摄取为 ready 文件，
// 避免多实例下经 S3 二次中转，并透传实时进度回调与取消信号。
func (c connector) IngestMedia(ctx context.Context, ch *channel.Channel, ref string, opts channel.MediaIngestOptions) (filesystem.File, error) {
	if strings.TrimSpace(ref) == "" {
		return filesystem.File{}, channel.ErrMediaUnavailable.New()
	}
	if c.mgr.files == nil {
		return filesystem.File{}, errors.New("tgaccount: filesystem service is required to ingest media")
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return filesystem.File{}, err
	}
	if cfg.SessionCipher == "" {
		return filesystem.File{}, ErrNotConnected.New()
	}
	if cli := c.mgr.localClient(ch.ID); cli != nil {
		return c.mgr.ingestWithClient(ctx, ch, cli, ref, opts)
	}
	if c.mgr.nc != nil {
		return c.mgr.rpcIngestMedia(ctx, ch, ref, opts)
	}
	var out filesystem.File
	if err := c.mgr.withOneShotClient(ctx, ch, func(fnCtx context.Context, cli LiveClient) error {
		var ingErr error
		out, ingErr = c.mgr.ingestWithClient(fnCtx, ch, cli, ref, opts)
		return ingErr
	}); err != nil {
		return filesystem.File{}, err
	}
	return out, nil
}

// ingestWithClient 使用已连接的 LiveClient 流式下载远端媒体并通过 filesystem.Ingest 一步校验并落盘为 ready 文件。
func (m *Manager) ingestWithClient(ctx context.Context, ch *channel.Channel, cli LiveClient, ref string, opts channel.MediaIngestOptions) (filesystem.File, error) {
	fetched, err := cli.DownloadMedia(ctx, ref, opts.MaxBytes)
	if err != nil {
		return filesystem.File{}, err
	}
	defer func() { _ = fetched.Body.Close() }()

	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		filename = strings.TrimSpace(fetched.Filename)
	}
	if filename == "" {
		filename = "media"
	}
	contentType := strings.TrimSpace(opts.ContentType)
	if contentType == "" {
		contentType = strings.TrimSpace(fetched.ContentType)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	size := fetched.Size
	if size <= 0 {
		size = filesystem.UnknownSize
	}
	accept := opts.Accept
	if opts.MaxBytes > 0 && (accept.MaxSize <= 0 || int64(accept.MaxSize) > opts.MaxBytes) {
		accept.MaxSize = filesystem.ByteSize(opts.MaxBytes)
	}
	owner := identity.Subject{Type: identity.System, ID: string(ch.Kind) + ":" + ch.ID, Tenant: ch.TenantID}
	return m.files.Ingest(ctx, owner, filesystem.FileInput{
		Filename:    filename,
		ContentType: contentType,
		Size:        size,
		Accept:      &accept,
		OnProgress:  opts.OnProgress,
	}, fetched.Body)
}

// FetchMedia 实现 channel.MediaFetcher：优先通过本地或跨实例 NATS RPC 拉取媒体；无 NATS 时在连接保持到流关闭的前提下临时拉取。
func (c connector) FetchMedia(ctx context.Context, ch *channel.Channel, ref string, maxBytes int64) (*channel.FetchedMedia, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, channel.ErrMediaUnavailable.New()
	}
	cfg, err := settingsOf(ch)
	if err != nil {
		return nil, err
	}
	if cfg.SessionCipher == "" {
		return nil, ErrNotConnected.New()
	}
	if cli := c.mgr.localClient(ch.ID); cli != nil {
		return cli.DownloadMedia(ctx, ref, maxBytes)
	}
	if c.mgr.nc != nil {
		return c.mgr.rpcFetchMedia(ctx, ch, ref, maxBytes)
	}
	return c.fetchMediaOneShot(ctx, ch, ref, maxBytes)
}

func (c connector) fetchMediaOneShot(ctx context.Context, ch *channel.Channel, ref string, maxBytes int64) (*channel.FetchedMedia, error) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	readyCh := make(chan *channel.FetchedMedia, 1)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			close(doneCh)
			cancel()
		})
	}

	go func() {
		err := c.mgr.withOneShotClient(runCtx, ch, func(fnCtx context.Context, cli LiveClient) error {
			fetched, err := cli.DownloadMedia(fnCtx, ref, maxBytes)
			if err != nil {
				return err
			}
			origBody := fetched.Body
			fetched.Body = &cleanupReadCloser{
				ReadCloser: origBody,
				onClose:    finish,
			}
			select {
			case readyCh <- fetched:
			case <-fnCtx.Done():
				_ = origBody.Close()
				return fnCtx.Err()
			}
			select {
			case <-doneCh:
				return nil
			case <-runCtx.Done():
				return runCtx.Err()
			}
		})
		if err != nil {
			errCh <- err
		}
	}()

	select {
	case fetched := <-readyCh:
		return fetched, nil
	case err := <-errCh:
		finish()
		return nil, err
	case <-ctx.Done():
		finish()
		return nil, ctx.Err()
	}
}

// Send 将时间线中的商务回复（文字及可选附件）经成员绑定的 Telegram 个人号发往目标 1:1 单聊或外部群聊。
func (c connector) Send(ctx context.Context, m channel.Outgoing) (channel.SendResult, error) {
	if strings.TrimSpace(m.ExternalTo) == "" {
		return channel.SendResult{}, errors.New("tgaccount: empty external recipient")
	}
	cfg, err := settingsOf(m.Channel)
	if err != nil {
		return channel.SendResult{}, err
	}
	if cfg.SessionCipher == "" {
		return channel.SendResult{}, ErrNotConnected.New()
	}
	peer, err := c.mgr.lookupChatPeer(ctx, m.Channel.TenantID, m.Channel.ID, m.ExternalTo)
	if err != nil {
		return channel.SendResult{}, err
	}

	replyToMsgID, _ := parseExternalMessageID(m.ReplyToExternalID)
	sendOnce := func(p Peer) ([]int, error) {
		switch {
		case c.mgr.localClient(m.Channel.ID) != nil:
			return c.sendWithClient(ctx, c.mgr.localClient(m.Channel.ID), p, m, replyToMsgID)
		case c.mgr.nc != nil:
			return c.sendViaRPC(ctx, m.Channel.ID, p, m, replyToMsgID)
		default:
			var msgIDs []int
			sendErr := c.mgr.withOneShotClient(ctx, m.Channel, func(ctx context.Context, cli LiveClient) error {
				var err error
				msgIDs, err = c.sendWithClient(ctx, cli, p, m, replyToMsgID)
				return err
			})
			return msgIDs, sendErr
		}
	}

	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, m.Channel, peer); ok {
			peer = refreshed
		}
	}
	sentIDs, err := sendOnce(peer)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, m.Channel, peer); ok {
			peer = refreshed
			sentIDs, err = sendOnce(peer)
		}
	}
	if err != nil {
		return channel.SendResult{}, err
	}
	scopeKey := peer.scopeKey()
	refs := make([]channel.ExternalRef, 0, len(sentIDs))
	for i, id := range sentIDs {
		if id > 0 {
			refs = append(refs, channel.ExternalRef{
				ScopeKey:  scopeKey,
				MessageID: strconv.Itoa(id),
				Seq:       i,
			})
		}
	}
	if len(sentIDs) == 0 || sentIDs[0] <= 0 {
		return channel.SendResult{
			ExternalID: fmt.Sprintf("%s:%s", peer.ExternalChatID, m.ItemID),
			Refs:       refs,
			Delivered:  true,
		}, nil
	}
	return channel.SendResult{
		ExternalID: formatExternalMessageID(peer.ExternalChatID, sentIDs[0]),
		Refs:       refs,
		Delivered:  true,
	}, nil
}

// EditMessage 实现 channel.MessageMutator：经 Telegram 个人号原地修改已发出消息的正文或媒体说明。
func (c connector) EditMessage(ctx context.Context, req channel.EditMessageRequest) (time.Time, error) {
	extTo := strings.TrimSpace(req.Target.ExternalTo)
	if extTo == "" {
		return time.Time{}, errors.New("tgaccount: empty external peer for edit")
	}
	msgID, err := strconv.Atoi(strings.TrimSpace(req.ExternalMsgID))
	if err != nil || msgID <= 0 {
		return time.Time{}, errors.New("tgaccount: invalid external message id for edit")
	}
	cfg, err := settingsOf(req.Channel)
	if err != nil {
		return time.Time{}, err
	}
	if cfg.SessionCipher == "" {
		return time.Time{}, ErrNotConnected.New()
	}
	peer, err := c.mgr.lookupChatPeer(ctx, req.Channel.TenantID, req.Channel.ID, extTo)
	if err != nil {
		return time.Time{}, err
	}
	editOnce := func(p Peer) (time.Time, error) {
		switch {
		case c.mgr.localClient(req.Channel.ID) != nil:
			return c.mgr.localClient(req.Channel.ID).EditMessage(ctx, p, msgID, req.Text)
		case c.mgr.nc != nil:
			resp, err := c.mgr.requestAccountRPC(ctx, req.Channel.ID, accountRPCRequest{
				Op:        "edit_message",
				Peer:      p,
				MessageID: msgID,
				Text:      req.Text,
			}, rpcCallTimeout)
			if err != nil {
				return time.Time{}, err
			}
			if resp.EditedAt != nil {
				return *resp.EditedAt, nil
			}
			return time.Now().UTC(), nil
		default:
			var editedAt time.Time
			editErr := c.mgr.withOneShotClient(ctx, req.Channel, func(ctx context.Context, cli LiveClient) error {
				var err error
				editedAt, err = cli.EditMessage(ctx, p, msgID, req.Text)
				return err
			})
			return editedAt, editErr
		}
	}
	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, req.Channel, peer); ok {
			peer = refreshed
		}
	}
	editedAt, err := editOnce(peer)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, req.Channel, peer); ok {
			peer = refreshed
			editedAt, err = editOnce(peer)
		}
	}
	return editedAt, err
}

// DeleteMessages 实现 channel.MessageMutator：经 Telegram 个人号删除一条或多条消息，单聊/普通群支持按 Scope 控制是否双向删除。
func (c connector) DeleteMessages(ctx context.Context, req channel.DeleteMessagesRequest) error {
	extTo := strings.TrimSpace(req.Target.ExternalTo)
	if extTo == "" {
		return errors.New("tgaccount: empty external peer for delete")
	}
	ids := make([]int, 0, len(req.ExternalMsgIDs))
	for _, raw := range req.ExternalMsgIDs {
		id, err := strconv.Atoi(strings.TrimSpace(raw))
		if err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cfg, err := settingsOf(req.Channel)
	if err != nil {
		return err
	}
	if cfg.SessionCipher == "" {
		return ErrNotConnected.New()
	}
	peer, err := c.mgr.lookupChatPeer(ctx, req.Channel.TenantID, req.Channel.ID, extTo)
	if err != nil {
		return err
	}
	revoke := req.Scope != channel.DeleteForSelf
	deleteOnce := func(p Peer) error {
		switch {
		case c.mgr.localClient(req.Channel.ID) != nil:
			return c.mgr.localClient(req.Channel.ID).DeleteMessages(ctx, p, ids, revoke)
		case c.mgr.nc != nil:
			_, err := c.mgr.requestAccountRPC(ctx, req.Channel.ID, accountRPCRequest{
				Op:         "delete_messages",
				Peer:       p,
				MessageIDs: ids,
				Revoke:     revoke,
			}, rpcCallTimeout)
			return err
		default:
			return c.mgr.withOneShotClient(ctx, req.Channel, func(ctx context.Context, cli LiveClient) error {
				return cli.DeleteMessages(ctx, p, ids, revoke)
			})
		}
	}
	if peer.AccessHash == 0 && needsAccessHash(peer.PeerType) {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, req.Channel, peer); ok {
			peer = refreshed
		}
	}
	err = deleteOnce(peer)
	if err != nil && tgerr.Is(err, "PEER_ID_INVALID") {
		if refreshed, ok := c.mgr.refreshPeerAccessHash(ctx, req.Channel, peer); ok {
			peer = refreshed
			err = deleteOnce(peer)
		}
	}
	return err
}

func (c connector) sendWithClient(ctx context.Context, cli LiveClient, target Peer, m channel.Outgoing, replyToMsgID int) ([]int, error) {
	if len(m.Attachments) == 0 {
		msgID, err := cli.SendText(ctx, target, m.Text, replyToMsgID, deterministicRandomID(m.ItemID, 0))
		if err != nil {
			return nil, err
		}
		return []int{msgID}, nil
	}
	if c.mgr.files == nil {
		return nil, errors.New("tgaccount: filesystem service is required to send attachments")
	}
	ids := make([]int, 0, len(m.Attachments))
	for i, att := range m.Attachments {
		fileUUID, err := uuid.Parse(att.FileID)
		if err != nil {
			return nil, errors.Wrap(err, "parse attachment file id")
		}
		rc, _, err := c.mgr.files.Open(ctx, fileUUID)
		if err != nil {
			return nil, errors.Wrap(err, "open attachment file")
		}
		caption := ""
		attReplyID := 0
		if i == 0 {
			caption = m.Text
			attReplyID = replyToMsgID
		}
		msgID, sendErr := cli.SendMedia(ctx, target, att, rc, caption, attReplyID, deterministicRandomID(m.ItemID, i))
		_ = rc.Close()
		if sendErr != nil {
			return nil, sendErr
		}
		ids = append(ids, msgID)
	}
	return ids, nil
}

func (c connector) sendViaRPC(ctx context.Context, channelID string, target Peer, m channel.Outgoing, replyToMsgID int) ([]int, error) {
	if len(m.Attachments) == 0 {
		resp, err := c.mgr.requestAccountRPC(ctx, channelID, accountRPCRequest{
			Op:           "send_text",
			Peer:         target,
			Text:         m.Text,
			ReplyToMsgID: replyToMsgID,
			RandomID:     deterministicRandomID(m.ItemID, 0),
		}, rpcCallTimeout)
		if err != nil {
			return nil, err
		}
		return []int{resp.MessageID}, nil
	}
	if c.mgr.files == nil {
		return nil, errors.New("tgaccount: filesystem service is required to send attachments")
	}
	ids := make([]int, 0, len(m.Attachments))
	for i, att := range m.Attachments {
		attCopy := att
		caption := ""
		attReplyID := 0
		if i == 0 {
			caption = m.Text
			attReplyID = replyToMsgID
		}
		resp, err := c.mgr.requestAccountRPC(ctx, channelID, accountRPCRequest{
			Op:           "send_media",
			Peer:         target,
			Attachment:   &attCopy,
			Caption:      caption,
			ReplyToMsgID: attReplyID,
			RandomID:     deterministicRandomID(m.ItemID, i),
		}, mediaRPCTimeout)
		if err != nil {
			return nil, err
		}
		ids = append(ids, resp.MessageID)
	}
	return ids, nil
}

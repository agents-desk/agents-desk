package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/nats-io/nats.go"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/file"
)

// MediaIngestJob 是异步拉取外部渠道附件（封面缩略图与自动物化主文件）的队列消息。
type MediaIngestJob struct {
	TenantID       string `json:"tenant_id"`
	ConversationID string `json:"conversation_id"`
	ItemID         string `json:"item_id"`
}

// MediaIngestTopic 是异步拉取外部渠道媒体的队列主题，在 Receive 写入远端附件的同一事务中发布。
var MediaIngestTopic = queue.Topic[MediaIngestJob]("conversation.media_ingest")

const (
	// staleFetchTimeout 是按需拉取停留在 fetching 状态的超时阈值，超时后允许抢占重试或由定时任务回收。
	staleFetchTimeout = 5 * time.Minute
	// defaultMediaFetchConcurrency 是单实例按需并发下载外部大媒体的默认并发上限。
	defaultMediaFetchConcurrency = 4
	// mediaFetchJobTimeout 是单个远端大媒体按需下载任务的最长执行时间。
	mediaFetchJobTimeout = 10 * time.Minute
	// mediaProgressThrottle 是向会话实时频道广播下载进度的最小节流间隔。
	mediaProgressThrottle = 300 * time.Millisecond
	// mediaFetchCancelPrefix 是跨实例取消按需拉取任务的 NATS 广播主题前缀。
	mediaFetchCancelPrefix = "conversation.media_fetch.cancel."
)

// MediaIngestor 处理 MediaIngestTopic 任务：异步拉取外部渠道的封面图以及标记为 pending 的主文件（如图片、语音、小文件），
// 不下载标记为 remote 的大视频/大文件，完成后推送会话更新通知前端。
type MediaIngestor struct {
	db       *bun.DB
	registry channel.Registry
	down     Downstream
}

// NewMediaIngestor 返回异步拉取外部渠道媒体的任务处理器。
func NewMediaIngestor(db *bun.DB, registry channel.Registry, down Downstream) *MediaIngestor {
	return &MediaIngestor{db: db, registry: registry, down: down}
}

// Job 拉取 job.ItemID 下所有需要自动物化的封面缩略图和主文件：
//   - 只要 thumb_source_ref 非空且 thumb_file_id 为空，总是先拉取几 KB 封面图落盘；
//   - 只有 fetch_status == pending 的主文件才自动下载；remote 保持原样等待坐席点击按需拉取；
//   - 永久错误（文件超限、不在白名单、源文件失效）记为 unavailable，不触发队列死循环重试；
//   - 临时网络错误返回错误交给队列按退避重试。
func (m *MediaIngestor) Job(ctx context.Context, job MediaIngestJob) error {
	if m.down.Media.Files == nil {
		return nil
	}
	var rows []Attachment
	if err := m.db.NewSelect().Model(&rows).
		Where("tenant_id = ? AND item_id = ?", job.TenantID, job.ItemID).
		OrderExpr("position").Scan(ctx); err != nil {
		return errors.Wrap(err, "load attachments for ingest")
	}
	if len(rows) == 0 {
		return nil
	}

	limits, err := m.down.Media.MemberLimits(ctx)
	if err != nil {
		return errors.Wrap(err, "load attachment limits")
	}
	accept := limits.Accept()

	changed := false
	needsVideoThumb := false
	var retryErr error
	for i := range rows {
		att := &rows[i]
		if att.SourceChannelID == nil || *att.SourceChannelID == "" {
			continue
		}
		ch, conn, err := resolveMediaConnector(ctx, m.db, m.registry, att.TenantID, *att.SourceChannelID)
		if err != nil {
			if isPermanentMediaError(err) {
				if att.FetchStatus == FetchPending {
					if markErr := markAttachmentUnavailable(ctx, m.db, att.ID, mediaErrorCode(err)); markErr != nil {
						return markErr
					}
					changed = true
				}
				continue
			}
			retryErr = errors.Join(retryErr, err)
			continue
		}

		// 1. 拉取缺失的封面缩略图（视频、动图、大文件都先下几 KB 封面供前端展示）
		if att.ThumbSourceRef != "" && att.ThumbFileID == nil {
			tf, err := materializeMedia(ctx, m.down.Media.Files, conn, ch, att.TenantID, att.ThumbSourceRef, channel.MediaIngestOptions{
				Accept:   file.ThumbAccept,
				MaxBytes: int64(file.MaxThumbSize),
			})
			if err != nil {
				if isPermanentMediaError(err) {
					slog.WarnContext(ctx, "ingest attachment thumbnail permanently failed", "attachment_id", att.ID, "channel_id", ch.ID, "error", err)
					if _, uerr := m.db.NewUpdate().Model((*Attachment)(nil)).
						Set("thumb_source_ref = ''").
						Where("id = ?", att.ID).Exec(ctx); uerr != nil {
						return errors.Wrap(uerr, "clear failed thumb source")
					}
				} else {
					retryErr = errors.Join(retryErr, err)
				}
			} else {
				tid := tf.ID
				if _, uerr := m.db.NewUpdate().Model((*Attachment)(nil)).
					Set("thumb_file_id = ?", tid).
					Where("id = ? AND thumb_file_id IS NULL", att.ID).Exec(ctx); uerr != nil {
					return errors.Wrap(uerr, "save attachment thumb")
				}
				att.ThumbFileID = &tid
				changed = true
			}
		}

		// 2. 自动物化标记为 pending 的主文件（图片、语音、小文件）；remote（视频/大文件）保持未下载
		if att.FetchStatus != FetchPending || att.SourceRef == "" || att.FileID != nil {
			continue
		}
		f, err := materializeMedia(ctx, m.down.Media.Files, conn, ch, att.TenantID, att.SourceRef, channel.MediaIngestOptions{
			Filename:    att.Filename,
			ContentType: att.ContentType,
			Accept:      accept,
			MaxBytes:    limits.MaxBytesForKind(string(att.Kind)),
		})
		if err != nil {
			if isPermanentMediaError(err) {
				slog.WarnContext(ctx, "ingest attachment permanently failed",
					"attachment_id", att.ID, "channel_id", ch.ID, "kind", att.Kind,
					"filename", att.Filename, "content_type", att.ContentType, "size", att.Size, "error", err)
				if markErr := markAttachmentUnavailable(ctx, m.db, att.ID, mediaErrorCode(err)); markErr != nil {
					return markErr
				}
				changed = true
			} else {
				retryErr = errors.Join(retryErr, err)
			}
			continue
		}
		if err := completeAttachmentFile(ctx, m.db, att, f); err != nil {
			return err
		}
		if att.Kind == AttachmentVideo && att.FileID != nil && att.ThumbFileID == nil {
			needsVideoThumb = true
		}
		changed = true
	}

	if changed {
		if err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
			if needsVideoThumb {
				if err := VideoThumbTopic.Publish(ctx, tx, VideoThumbJob{
					TenantID: job.TenantID, ConversationID: job.ConversationID, ItemID: job.ItemID,
				}); err != nil {
					return errors.Wrap(err, "publish video thumbnail job after ingest")
				}
			}
			return NotifyUpdated(ctx, tx, m.down, job.TenantID, []string{job.ConversationID})
		}); err != nil {
			return err
		}
	}
	return retryErr
}

// OnDead 在媒体拉取任务进入失败队列前执行一次：将仍处于 pending 的附件标为 unavailable 并推送给成员，并通知管理员告警。
func (m *MediaIngestor) OnDead(ctx context.Context, job MediaIngestJob, cause error) error {
	code := mediaErrorCode(cause)
	if cause == nil {
		code = channel.ErrMediaUnavailable.Code()
	}
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		res, err := tx.NewUpdate().Model((*Attachment)(nil)).
			Set("fetch_status = ?", FetchUnavailable).Set("fetch_error = ?", code).
			Where("tenant_id = ? AND item_id = ? AND fetch_status = ?", job.TenantID, job.ItemID, FetchPending).
			Exec(ctx)
		if err != nil {
			return errors.Wrap(err, "mark pending attachments unavailable on dead job")
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return errors.Wrap(err, "mark pending attachments unavailable on dead job")
		}
		if affected == 0 {
			return nil
		}
		return NotifyUpdated(ctx, tx, m.down, job.TenantID, []string{job.ConversationID})
	})
	if m.down.OnDeadAlert != nil {
		m.down.OnDeadAlert(ctx, string(MediaIngestTopic), cause)
	}
	return err
}

// activeFetch 记录单个正在排队或下载中的按需媒体拉取任务，用于支持取消与优雅退出。
type activeFetch struct {
	cancel   context.CancelFunc
	done     chan struct{}
	canceled atomic.Bool
}

// MediaFetchManager 是应用级托管的外部媒体按需并发下载器：
// 控制全局并发上限、向会话实时频道广播下载进度、支持按附件 ID 跨实例取消，并在进程关闭时把在途任务干净回退为 remote。
type MediaFetchManager struct {
	db       *bun.DB
	registry channel.Registry
	down     Downstream
	nc       *nats.Conn
	sem      chan struct{}

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu        sync.Mutex
	active    map[string]*activeFetch
	cancelSub *nats.Subscription
	wg        sync.WaitGroup
}

// NewMediaFetchManager 返回受并发度 concurrency 约束的按需媒体下载管理器；concurrency <= 0 时使用默认值 4。
func NewMediaFetchManager(db *bun.DB, registry channel.Registry, down Downstream, nc *nats.Conn, concurrency int) *MediaFetchManager {
	if concurrency <= 0 {
		concurrency = defaultMediaFetchConcurrency
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &MediaFetchManager{
		db:         db,
		registry:   registry,
		down:       down,
		nc:         nc,
		sem:        make(chan struct{}, concurrency),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		active:     map[string]*activeFetch{},
	}
}

// StartCancelListener 订阅跨实例取消广播主题；未连接 NATS 时不执行订阅。
func (m *MediaFetchManager) StartCancelListener() error {
	if m.nc == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelSub != nil {
		return nil
	}
	sub, err := m.nc.Subscribe(mediaFetchCancelPrefix+"*", func(msg *nats.Msg) {
		attID := strings.TrimPrefix(msg.Subject, mediaFetchCancelPrefix)
		if attID != "" {
			m.cancelLocal(attID)
		}
	})
	if err != nil {
		return errors.Wrap(err, "subscribe media fetch cancel subject")
	}
	m.cancelSub = sub
	return nil
}

// Wait 等待当前所有在途的后台按需下载任务执行完毕（供测试断言与停机排空）。
func (m *MediaFetchManager) Wait() { m.wg.Wait() }

// Shutdown 停止取消监听、取消全部在途下载任务并等待其将数据库状态回退为 remote 后返回。
func (m *MediaFetchManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	sub := m.cancelSub
	m.cancelSub = nil
	for _, af := range m.active {
		af.canceled.Store(true)
		af.cancel()
	}
	m.mu.Unlock()
	if sub != nil {
		_ = sub.Unsubscribe()
	}
	m.rootCancel()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start 校验成员 sub 有权查看会话 convID，在事务内原子抢占附件拉取状态为 fetching 后交给托管并发池异步下载，
// 立刻返回当前附件状态（已就绪或正在拉取时幂等返回，已知永久不可拉取时返回明确业务错误）。
func (m *MediaFetchManager) Start(ctx context.Context, sub identity.Subject, convID, attachmentID string) (*AttachmentDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	if m.down.Media.Files == nil {
		return nil, errors.New("conversation: filesystem service is required to fetch attachment")
	}

	var att Attachment
	claimed := false
	err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		if _, err := findVisible(ctx, tx, sub, convID, false); err != nil {
			return err
		}
		err := tx.NewSelect().Model(&att).
			Join("JOIN timeline_items AS ti ON ti.id = ta.item_id").
			Where("ta.id = ? AND ta.tenant_id = ? AND ti.conversation_id = ?", attachmentID, sub.Tenant, convID).
			For("UPDATE OF ta").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAttachmentNotFound.New()
		}
		if err != nil {
			return errors.Wrap(err, "load attachment for fetch")
		}
		if att.FetchStatus == FetchReady && att.FileID != nil {
			return nil
		}
		if att.FetchStatus == FetchFetching && database.Now().Sub(att.UpdatedAt) < staleFetchTimeout {
			return nil
		}
		if att.SourceChannelID == nil || *att.SourceChannelID == "" || att.SourceRef == "" {
			return channel.ErrMediaUnavailable.New()
		}
		if att.FetchStatus == FetchUnavailable {
			if permErr := permanentErrorForCode(att.FetchError); permErr != nil {
				return permErr
			}
		}
		if _, err := tx.NewUpdate().Model((*Attachment)(nil)).
			Set("fetch_status = ?", FetchFetching).Set("fetch_error = ''").
			Where("id = ?", att.ID).Exec(ctx); err != nil {
			return errors.Wrap(err, "claim attachment fetch")
		}
		att.FetchStatus = FetchFetching
		att.FetchError = ""
		claimed = true
		return nil
	})
	if err != nil {
		return nil, err
	}

	if claimed {
		m.launch(sub.Tenant, convID, att)
	}

	dtos, err := buildAttachmentDTOs(ctx, m.db, m.down.Media, []Attachment{att})
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// Cancel 取消正在进行的附件按需拉取（含跨实例取消广播），将附件状态回退为 remote 并返回最新状态。
func (m *MediaFetchManager) Cancel(ctx context.Context, sub identity.Subject, convID, attachmentID string) (*AttachmentDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	var att Attachment
	if err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		if _, err := findVisible(ctx, tx, sub, convID, false); err != nil {
			return err
		}
		err := tx.NewSelect().Model(&att).
			Join("JOIN timeline_items AS ti ON ti.id = ta.item_id").
			Where("ta.id = ? AND ta.tenant_id = ? AND ti.conversation_id = ?", attachmentID, sub.Tenant, convID).
			Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAttachmentNotFound.New()
		}
		return errors.Wrap(err, "load attachment for cancel")
	}); err != nil {
		return nil, err
	}

	if att.FetchStatus == FetchReady && att.FileID != nil {
		dtos, err := buildAttachmentDTOs(ctx, m.db, m.down.Media, []Attachment{att})
		if err != nil {
			return nil, err
		}
		return &dtos[0], nil
	}

	// 优先中断本机在途任务并等待其把状态回退为 remote；跨实例时经 NATS 广播取消并同步回退数据库状态。
	if af := m.cancelLocal(att.ID); af != nil {
		waitTimer := time.NewTimer(3 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-af.done:
		case <-waitTimer.C:
		case <-ctx.Done():
		}
	} else {
		if m.nc != nil {
			_ = m.nc.Publish(mediaFetchCancelPrefix+att.ID, nil)
		}
		res, err := m.db.NewUpdate().Model((*Attachment)(nil)).
			Set("fetch_status = ?", FetchRemote).Set("fetch_error = ''").
			Where("id = ? AND fetch_status = ?", att.ID, FetchFetching).Exec(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "cancel attachment fetch")
		}
		if n, _ := res.RowsAffected(); n > 0 {
			m.publishUpdated(sub.Tenant, convID, att.ID, FetchRemote, "")
			m.notifyConversation(ctx, sub.Tenant, convID)
		}
	}

	if err := m.db.NewSelect().Model(&att).Where("ta.id = ?", att.ID).Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "reload canceled attachment")
	}
	dtos, err := buildAttachmentDTOs(ctx, m.db, m.down.Media, []Attachment{att})
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// cancelLocal 标记并取消本机正在执行的 attachmentID 任务，返回该任务句柄（不在本机时返回 nil）。
func (m *MediaFetchManager) cancelLocal(attachmentID string) *activeFetch {
	m.mu.Lock()
	af := m.active[attachmentID]
	m.mu.Unlock()
	if af != nil {
		af.canceled.Store(true)
		af.cancel()
	}
	return af
}

// launch 在托管并发池中启动单个附件的后台拉取协程。
func (m *MediaFetchManager) launch(tenantID, convID string, att Attachment) {
	fetchCtx, cancel := context.WithTimeout(m.rootCtx, mediaFetchJobTimeout)
	af := &activeFetch{
		cancel: cancel,
		done:   make(chan struct{}),
	}

	m.mu.Lock()
	if prev, ok := m.active[att.ID]; ok {
		prev.canceled.Store(true)
		prev.cancel()
	}
	m.active[att.ID] = af
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer close(af.done)
		defer func() {
			m.mu.Lock()
			if m.active[att.ID] == af {
				delete(m.active, att.ID)
			}
			m.mu.Unlock()
		}()
		m.runFetch(fetchCtx, af, tenantID, convID, att)
	}()
}

// runFetch 执行单个附件的排队、拉取、进度广播、落盘与终态回写。
func (m *MediaFetchManager) runFetch(ctx context.Context, af *activeFetch, tenantID, convID string, att Attachment) {
	m.publishProgress(tenantID, convID, att.ID, 0, att.Size)

	// 等待并发槽位；排队期间支持立即取消。
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		m.finishCanceled(tenantID, convID, att.ID)
		return
	}

	ch, conn, err := resolveMediaConnector(ctx, m.db, m.registry, att.TenantID, *att.SourceChannelID)
	if err != nil {
		m.finishError(ctx, af, tenantID, convID, att, err)
		return
	}

	limits, err := m.down.Media.MemberLimits(ctx)
	if err != nil {
		m.finishError(ctx, af, tenantID, convID, att, errors.Wrap(err, "load attachment limits"))
		return
	}

	var lastEmit time.Time
	var lastBytes int64
	onProgress := func(written int64) {
		if written <= lastBytes {
			return
		}
		now := time.Now()
		if !lastEmit.IsZero() && now.Sub(lastEmit) < mediaProgressThrottle && (att.Size <= 0 || written < att.Size) {
			return
		}
		lastEmit = now
		lastBytes = written
		m.publishProgress(tenantID, convID, att.ID, written, att.Size)
	}

	f, err := materializeMedia(ctx, m.down.Media.Files, conn, ch, att.TenantID, att.SourceRef, channel.MediaIngestOptions{
		Filename:    att.Filename,
		ContentType: att.ContentType,
		Accept:      limits.Accept(),
		MaxBytes:    limits.MaxBytesForKind(string(att.Kind)),
		OnProgress:  onProgress,
	})
	if err != nil {
		m.finishError(ctx, af, tenantID, convID, att, err)
		return
	}
	if err := completeAttachmentFile(ctx, m.db, &att, f); err != nil {
		m.finishError(ctx, af, tenantID, convID, att, err)
		return
	}

	// 若尚未存在封面缩略图，发布视频首帧抽帧任务并通知同会话成员刷新。
	bgCtx := context.WithoutCancel(ctx)
	if err := database.RunInTx(bgCtx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		if att.Kind == AttachmentVideo && att.FileID != nil && att.ThumbFileID == nil {
			if err := VideoThumbTopic.Publish(ctx, tx, VideoThumbJob{
				TenantID: tenantID, ConversationID: convID, ItemID: att.ItemID,
			}); err != nil {
				return errors.Wrap(err, "publish video thumbnail job after fetch")
			}
		}
		return NotifyUpdated(ctx, tx, m.down, tenantID, []string{convID})
	}); err != nil {
		slog.WarnContext(bgCtx, "notify after attachment fetch failed", "conversation_id", convID, "attachment_id", att.ID, "error", err)
	}
	m.publishUpdated(tenantID, convID, att.ID, FetchReady, "")
}

// finishCanceled 在主动取消或进程平滑关闭时把附件状态干净回退为 remote 并通知前端。
func (m *MediaFetchManager) finishCanceled(tenantID, convID, attachmentID string) {
	bgCtx := context.Background()
	if _, err := m.db.NewUpdate().Model((*Attachment)(nil)).
		Set("fetch_status = ?", FetchRemote).Set("fetch_error = ''").
		Where("id = ? AND fetch_status = ?", attachmentID, FetchFetching).Exec(bgCtx); err != nil {
		slog.WarnContext(bgCtx, "revert canceled attachment fetch status failed", "attachment_id", attachmentID, "error", err)
	}
	m.publishUpdated(tenantID, convID, attachmentID, FetchRemote, "")
	m.notifyConversation(bgCtx, tenantID, convID)
}

// finishError 在按需拉取失败时区分取消与真实错误：记录结构化日志、回写状态并广播最新状态给前端。
func (m *MediaFetchManager) finishError(ctx context.Context, af *activeFetch, tenantID, convID string, att Attachment, cause error) {
	if af.canceled.Load() || errors.Is(cause, context.Canceled) {
		m.finishCanceled(tenantID, convID, att.ID)
		return
	}
	slog.WarnContext(context.WithoutCancel(ctx), "on-demand attachment fetch failed",
		"conversation_id", convID,
		"attachment_id", att.ID,
		"channel_id", ptrStr(att.SourceChannelID),
		"kind", att.Kind,
		"filename", att.Filename,
		"content_type", att.ContentType,
		"size", att.Size,
		"error", cause,
	)
	status, code := revertFetchStatus(ctx, m.db, att.ID, cause)
	m.publishUpdated(tenantID, convID, att.ID, status, code)
	m.notifyConversation(context.WithoutCancel(ctx), tenantID, convID)
}

// publishProgress 向会话实时频道广播瞬时拉取字节进度。
func (m *MediaFetchManager) publishProgress(tenantID, convID, attachmentID string, loaded, total int64) {
	if m.down.Hub == nil {
		return
	}
	raw, err := json.Marshal(AttachmentProgress{
		Type:         "attachment.progress",
		AttachmentID: attachmentID,
		Loaded:       loaded,
		Total:        total,
	})
	if err != nil {
		return
	}
	_ = m.down.Hub.Publish(context.Background(), Channel(tenantID, convID), raw)
}

// publishUpdated 向会话实时频道广播附件终态或取消回退事件。
func (m *MediaFetchManager) publishUpdated(tenantID, convID, attachmentID string, status FetchStatus, code string) {
	if m.down.Hub == nil {
		return
	}
	raw, err := json.Marshal(AttachmentUpdated{
		Type:         "attachment.updated",
		AttachmentID: attachmentID,
		Status:       status,
		Error:        code,
	})
	if err != nil {
		return
	}
	_ = m.down.Hub.Publish(context.Background(), Channel(tenantID, convID), raw)
}

// notifyConversation 在短事务中触发会话更新广播，通知该会话的其他可见成员刷新列表与时间线。
func (m *MediaFetchManager) notifyConversation(ctx context.Context, tenantID, convID string) {
	if m.down.Hub == nil {
		return
	}
	if err := database.RunInTx(ctx, m.db, nil, func(ctx context.Context, tx database.Tx) error {
		return NotifyUpdated(ctx, tx, m.down, tenantID, []string{convID})
	}); err != nil {
		slog.WarnContext(ctx, "notify conversation after attachment fetch update failed", "conversation_id", convID, "error", err)
	}
}

// FetchAttachmentInput 是按需拉取或取消拉取远端附件的 HTTP 请求。
type FetchAttachmentInput struct {
	ID           string `path:"id" format:"uuid"`
	AttachmentID string `path:"attachment_id" format:"uuid"`
}

// FetchAttachment 是成员点击远端未下载附件（如 Telegram 视频或大文件）时触发托管后台异步拉取的业务动作。
type FetchAttachment struct {
	mgr *MediaFetchManager
}

// NewFetchAttachment 返回按需拉取远端附件的动作；优先复用 down.MediaFetcher，未注入时创建独立管理器。
func NewFetchAttachment(db *bun.DB, registry channel.Registry, down Downstream) *FetchAttachment {
	mgr := down.MediaFetcher
	if mgr == nil {
		mgr = NewMediaFetchManager(db, registry, down, nil, 0)
	}
	return &FetchAttachment{mgr: mgr}
}

// Handle 校验权限并启动异步拉取任务，立即返回当前附件状态（fetching 或已就绪的 ready）。
func (a *FetchAttachment) Handle(ctx context.Context, sub identity.Subject, convID, attachmentID string) (*AttachmentDTO, error) {
	return a.mgr.Start(ctx, sub, convID, attachmentID)
}

// Wait 等待当前动作所关联下载管理器中的所有后台任务完成（供测试使用）。
func (a *FetchAttachment) Wait() { a.mgr.Wait() }

// HTTP 处理 POST /t/{slug}/api/conversations/{id}/attachments/{attachment_id}/fetch。
func (a *FetchAttachment) HTTP(ctx context.Context, in *FetchAttachmentInput) (*AttachmentOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.AttachmentID)
	if err != nil {
		return nil, err
	}
	return &AttachmentOutput{Body: *dto}, nil
}

// CancelAttachmentFetch 是成员主动取消正在拉取中的远端媒体附件的业务动作。
type CancelAttachmentFetch struct {
	mgr *MediaFetchManager
}

// NewCancelAttachmentFetch 返回取消按需拉取远端附件的动作。
func NewCancelAttachmentFetch(db *bun.DB, registry channel.Registry, down Downstream) *CancelAttachmentFetch {
	mgr := down.MediaFetcher
	if mgr == nil {
		mgr = NewMediaFetchManager(db, registry, down, nil, 0)
	}
	return &CancelAttachmentFetch{mgr: mgr}
}

// Handle 取消正在进行的拉取并将附件状态干净回退为 remote。
func (a *CancelAttachmentFetch) Handle(ctx context.Context, sub identity.Subject, convID, attachmentID string) (*AttachmentDTO, error) {
	return a.mgr.Cancel(ctx, sub, convID, attachmentID)
}

// HTTP 处理 POST /t/{slug}/api/conversations/{id}/attachments/{attachment_id}/fetch/cancel。
func (a *CancelAttachmentFetch) HTTP(ctx context.Context, in *FetchAttachmentInput) (*AttachmentOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.AttachmentID)
	if err != nil {
		return nil, err
	}
	return &AttachmentOutput{Body: *dto}, nil
}

// EvictCachedMedia 回收早于 cutoff 且带有外部来源引用的视频缓存文件：删除本地/S3 存储对象，
// 保留封面缩略图与 source_ref 并将状态回退为 remote，后续需要查看时仍可按需重新拉取。
func EvictCachedMedia(ctx context.Context, db *bun.DB, files *filesystem.Service, cutoff time.Time, limit int) (int, error) {
	if files == nil || limit <= 0 {
		return 0, nil
	}
	var rows []Attachment
	err := db.NewSelect().Model(&rows).
		Where("source_ref <> '' AND kind = ? AND file_id IS NOT NULL AND updated_at < ?", AttachmentVideo, cutoff).
		OrderExpr("updated_at ASC").Limit(int64(limit)).Scan(ctx)
	if err != nil {
		return 0, errors.Wrap(err, "select cached video attachments for eviction")
	}
	evicted := 0
	for _, r := range rows {
		if r.FileID == nil {
			continue
		}
		fid := *r.FileID
		if err := database.RunInTx(ctx, db, nil, func(ctx context.Context, tx database.Tx) error {
			res, err := tx.NewUpdate().Model((*Attachment)(nil)).
				Set("file_id = NULL").Set("fetch_status = ?", FetchRemote).
				Where("id = ? AND file_id = ?", r.ID, fid).Exec(ctx)
			if err != nil {
				return errors.Wrap(err, "evict attachment file")
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			stillReferenced, err := tx.NewSelect().Model((*Attachment)(nil)).
				Where("file_id = ? OR thumb_file_id = ?", fid, fid).Exists(ctx)
			if err != nil {
				return errors.Wrap(err, "check shared attachment file reference")
			}
			if stillReferenced {
				return nil
			}
			return files.WithDB(tx).Delete(ctx, fid)
		}); err != nil {
			return evicted, err
		}
		evicted++
	}
	return evicted, nil
}

// RecoverStaleMediaFetches 将停留在 fetching 超过 staleAfter 的卡死附件状态回退为 remote，以便坐席重新按需拉取。
func RecoverStaleMediaFetches(ctx context.Context, db *bun.DB, staleAfter time.Duration, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if staleAfter <= 0 {
		staleAfter = staleFetchTimeout
	}
	cutoff := database.Now().Add(-staleAfter)
	var ids []string
	if err := db.NewSelect().Model((*Attachment)(nil)).Column("id").
		Where("fetch_status = ? AND updated_at < ?", FetchFetching, cutoff).
		OrderExpr("updated_at ASC").Limit(int64(limit)).Scan(ctx, &ids); err != nil {
		return 0, errors.Wrap(err, "select stale fetching attachments")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res, err := db.NewUpdate().Model((*Attachment)(nil)).
		Set("fetch_status = ?", FetchRemote).Set("fetch_error = ''").
		Where("id IN (?) AND fetch_status = ?", bun.In(ids), FetchFetching).Exec(ctx)
	if err != nil {
		return 0, errors.Wrap(err, "recover stale fetching attachments")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "recover stale fetching attachments")
	}
	return int(affected), nil
}

// resolveMediaConnector 加载渠道并确认其连接器实现了 channel.MediaIngestor 或 channel.MediaFetcher。
func resolveMediaConnector(ctx context.Context, db bun.IDB, reg channel.Registry, tenantID, channelID string) (*channel.Channel, channel.Connector, error) {
	ch, err := channel.Find(ctx, db, tenantID, channelID)
	if err != nil {
		return nil, nil, err
	}
	conn, err := reg.Connector(ch.Kind)
	if err != nil {
		return nil, nil, channel.ErrMediaUnavailable.New()
	}
	_, hasIngestor := conn.(channel.MediaIngestor)
	_, hasFetcher := conn.(channel.MediaFetcher)
	if !hasIngestor && !hasFetcher {
		return nil, nil, channel.ErrMediaUnavailable.New()
	}
	return ch, conn, nil
}

// materializeMedia 将远端媒体一步流式摄取为已确认的 ready 文件：
// 优先使用连接器的 channel.MediaIngestor（长连接渠道在持有连接的实例上直接 Ingest，消除跨实例 S3 二次中转），
// 其余渠道经 channel.MediaFetcher 拉取流并交给 files.Ingest 完成流前 8KB 嗅探校验、进度回调与一步落盘。
func materializeMedia(
	ctx context.Context,
	files *filesystem.Service,
	conn channel.Connector,
	ch *channel.Channel,
	tenantID, ref string,
	opts channel.MediaIngestOptions,
) (filesystem.File, error) {
	if ingestor, ok := conn.(channel.MediaIngestor); ok {
		return ingestor.IngestMedia(ctx, ch, ref, opts)
	}
	fetcher, ok := conn.(channel.MediaFetcher)
	if !ok {
		return filesystem.File{}, channel.ErrMediaUnavailable.New()
	}
	fetched, err := fetcher.FetchMedia(ctx, ch, ref, opts.MaxBytes)
	if err != nil {
		return filesystem.File{}, err
	}
	defer func() { _ = fetched.Body.Close() }()

	contentType := firstNonEmptyStr(opts.ContentType, fetched.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := firstNonEmptyStr(opts.Filename, fetched.Filename)
	if filename == "" {
		filename = "media"
	}
	size := fetched.Size
	if size <= 0 {
		size = filesystem.UnknownSize
	}
	accept := opts.Accept
	if opts.MaxBytes > 0 && (accept.MaxSize <= 0 || int64(accept.MaxSize) > opts.MaxBytes) {
		accept.MaxSize = filesystem.ByteSize(opts.MaxBytes)
	}
	owner := identity.Subject{Type: identity.System, ID: string(ch.Kind) + ":" + ch.ID, Tenant: tenantID}
	return files.Ingest(ctx, owner, filesystem.FileInput{
		Filename:    filename,
		ContentType: contentType,
		Size:        size,
		Accept:      &accept,
		OnProgress:  opts.OnProgress,
	}, fetched.Body)
}

// completeAttachmentFile 将已确认的主文件回写到附件记录并同步更新规范 MIME、体积、宽高与状态。
func completeAttachmentFile(ctx context.Context, db *bun.DB, att *Attachment, f filesystem.File) error {
	fid := f.ID
	kind := attachmentKind(f.ContentType)
	filename := firstNonEmptyStr(att.Filename, f.Filename)
	if keyExt := path.Ext(f.Key); keyExt != "" && filesystem.ContentTypeByExt(path.Ext(filename)) == "" {
		if filename == "" {
			filename = "media" + keyExt
		} else {
			filename += keyExt
		}
	}
	width, height := att.Width, att.Height
	if f.Meta.Width > 0 && f.Meta.Height > 0 {
		width, height = f.Meta.Width, f.Meta.Height
	}
	at := database.Now()
	_, err := db.NewUpdate().Model((*Attachment)(nil)).
		Set("file_id = ?", fid).
		Set("kind = ?", kind).
		Set("filename = ?", filename).
		Set("content_type = ?", f.ContentType).
		Set("size = ?", f.Size).
		Set("width = ?", width).
		Set("height = ?", height).
		Set("fetch_status = ?", FetchReady).
		Set("fetch_error = ''").
		Where("id = ?", att.ID).Exec(ctx)
	if err != nil {
		return errors.Wrap(err, "complete attachment file")
	}
	att.FileID = &fid
	att.Kind = kind
	att.Filename = filename
	att.ContentType = f.ContentType
	att.Size = f.Size
	att.Width = width
	att.Height = height
	att.FetchStatus = FetchReady
	att.FetchError = ""
	att.UpdatedAt = at
	return nil
}

// revertFetchStatus 在按需拉取失败后恢复附件状态：永久错误记为 unavailable，临时错误回退为 remote 以便重试。
func revertFetchStatus(ctx context.Context, db *bun.DB, id string, cause error) (FetchStatus, string) {
	status := FetchRemote
	if isPermanentMediaError(cause) {
		status = FetchUnavailable
	}
	code := mediaErrorCode(cause)
	if _, err := db.NewUpdate().Model((*Attachment)(nil)).
		Set("fetch_status = ?", status).Set("fetch_error = ?", code).
		Where("id = ? AND fetch_status = ?", id, FetchFetching).Exec(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "revert attachment fetch status failed", "attachment_id", id, "error", err)
	}
	return status, code
}

// markAttachmentUnavailable 将附件标记为不可拉取并记录原因码。
func markAttachmentUnavailable(ctx context.Context, db *bun.DB, id, code string) error {
	_, err := db.NewUpdate().Model((*Attachment)(nil)).
		Set("fetch_status = ?", FetchUnavailable).Set("fetch_error = ?", code).
		Where("id = ?", id).Exec(ctx)
	return errors.Wrap(err, "mark attachment unavailable")
}

// isPermanentMediaError 判断拉取媒体时的错误是否属于无需重试的永久性错误。
func isPermanentMediaError(err error) bool {
	return errors.Is(err, channel.ErrMediaTooLarge) ||
		errors.Is(err, channel.ErrMediaUnavailable) ||
		errors.Is(err, channel.ErrNotFound) ||
		errors.Is(err, filesystem.ErrNotAccepted) ||
		errors.Is(err, filesystem.ErrTooLarge)
}

// permanentErrorForCode 将已知不可重试的 fetch_error 码还原为对应的业务错误；可重试的错误码返回 nil。
func permanentErrorForCode(code string) error {
	switch code {
	case channel.ErrMediaTooLarge.Code():
		return channel.ErrMediaTooLarge.New()
	case filesystem.ErrNotAccepted.Code():
		return filesystem.ErrNotAccepted.New()
	case channel.ErrMediaUnavailable.Code():
		return channel.ErrMediaUnavailable.New()
	default:
		return nil
	}
}

// mediaErrorCode 提取写入 fetch_error 字段的稳定错误码。
func mediaErrorCode(err error) string {
	switch {
	case errors.Is(err, channel.ErrMediaTooLarge) || errors.Is(err, filesystem.ErrTooLarge):
		return channel.ErrMediaTooLarge.Code()
	case errors.Is(err, filesystem.ErrNotAccepted):
		return filesystem.ErrNotAccepted.Code()
	case errors.Is(err, channel.ErrMediaUnavailable) || errors.Is(err, channel.ErrNotFound):
		return channel.ErrMediaUnavailable.Code()
	default:
		return "fetch_failed"
	}
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func ptrStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

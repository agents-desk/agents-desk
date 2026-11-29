package conversation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/channel"
	"agents-desk/internal/file"
	"agents-desk/internal/push"
)

// VideoThumbJob 是异步为缺少封面的视频附件抽取首帧缩略图与视频元数据的队列消息。
type VideoThumbJob struct {
	TenantID       string `json:"tenant_id"`
	ConversationID string `json:"conversation_id"`
	ItemID         string `json:"item_id"`
}

// VideoThumbTopic 是视频封面与元数据提取的队列主题，在写入或物化缺少封面的视频附件的同一事务中发布。
var VideoThumbTopic = queue.Topic[VideoThumbJob]("conversation.video_thumb")

// videoThumbTimeout 限制单条视频调用 ffprobe/ffmpeg 提取封面的最长时间。
const videoThumbTimeout = 30 * time.Second

// ErrFFmpegMissing 表示当前运行环境的 PATH 中未安装 ffmpeg。
var ErrFFmpegMissing = errors.New("conversation: ffmpeg not found in PATH")

// errVideoDecodeFailed 表示视频文件损坏或不含可解码视频轨等永久性解码失败。
var errVideoDecodeFailed = errors.New("conversation: video decode failed")

// VideoProbeResult 是从视频文件中提取出的首帧 JPEG 缩略图与旋转校正后的显示尺寸、时长。
type VideoProbeResult struct {
	JPEG       []byte
	Width      int
	Height     int
	DurationMs int
}

// VideoExtractor 从本地视频文件路径中提取首帧 JPEG 缩略图与可选的显示宽高、时长。
type VideoExtractor func(ctx context.Context, videoPath string) (VideoProbeResult, error)

// VideoThumbDoctor 返回视频封面提取依赖（ffmpeg）的运行环境自检分组。
func VideoThumbDoctor() doctor.Group {
	return doctor.Group{
		Name: "media",
		Checks: []doctor.Check{
			{
				Name: "ffmpeg",
				Run: func(_ context.Context) error {
					if _, err := exec.LookPath("ffmpeg"); err != nil {
						return doctor.Warn(
							"ffmpeg is not installed in PATH; server-side video thumbnails are skipped",
							"install ffmpeg (e.g. apt install ffmpeg or brew install ffmpeg)",
						)
					}
					return nil
				},
			},
		},
	}
}

// VideoThumbGenerator 处理 VideoThumbTopic 任务：为已就绪但缺少封面的视频附件抽取首帧 JPEG 封面与视频元数据，
// 回填到 timeline_attachments 后推送给会话可见成员与网页聊天插件联系人。
type VideoThumbGenerator struct {
	db      *bun.DB
	down    Downstream
	extract VideoExtractor
}

// NewVideoThumbGenerator 返回视频封面异步生成任务处理器，默认使用本机 ffmpeg/ffprobe 提取封面与元数据。
func NewVideoThumbGenerator(db *bun.DB, down Downstream, extract ...VideoExtractor) *VideoThumbGenerator {
	fn := ExtractVideoWithFFmpeg
	if len(extract) > 0 && extract[0] != nil {
		fn = extract[0]
	}
	return &VideoThumbGenerator{db: db, down: down, extract: fn}
}

// Job 为 job.ItemID 下所有已落盘且缺少 thumb_file_id 的视频附件生成封面并补齐缺失的宽高与时长。
// 已有封面的视频（如 Telegram 自带缩略图或客户端已上传封面）直接跳过；
// 缺少 ffmpeg 或视频本身无法解码时记录告警并结束，不进入死循环重试；存储或数据库临时错误返回由队列重试。
func (g *VideoThumbGenerator) Job(ctx context.Context, job VideoThumbJob) error {
	if g.down.Media.Files == nil {
		return nil
	}
	var rows []Attachment
	if err := g.db.NewSelect().Model(&rows).
		Where("tenant_id = ? AND item_id = ? AND kind = ? AND fetch_status = ? AND file_id IS NOT NULL AND thumb_file_id IS NULL",
			job.TenantID, job.ItemID, AttachmentVideo, FetchReady).
		OrderExpr("position").Scan(ctx); err != nil {
		return errors.Wrap(err, "load video attachments for thumbnail")
	}
	if len(rows) == 0 {
		return nil
	}

	changed := false
	var retryErr error
	for i := range rows {
		att := &rows[i]
		// 同一租户中相同 file_id 已有封面时（如工单广播复用的附件），直接复用避免重复转码。
		reused, err := g.reuseExistingThumb(ctx, att)
		if err != nil {
			retryErr = errors.Join(retryErr, err)
			continue
		}
		if reused {
			changed = true
			continue
		}

		updated, err := g.generateForAttachment(ctx, att)
		if err != nil {
			if errors.Is(err, ErrFFmpegMissing) {
				slog.WarnContext(ctx, "ffmpeg not found in PATH; skipping video thumbnail generation",
					"tenant_id", job.TenantID, "conversation_id", job.ConversationID, "item_id", job.ItemID)
				break
			}
			if errors.Is(err, errVideoDecodeFailed) {
				slog.WarnContext(ctx, "video thumbnail extraction permanently failed",
					"attachment_id", att.ID, "file_id", att.FileID, "error", err)
				continue
			}
			retryErr = errors.Join(retryErr, err)
			continue
		}
		if updated {
			changed = true
		}
	}

	if changed {
		if err := database.RunInTx(ctx, g.db, nil, func(ctx context.Context, tx database.Tx) error {
			if err := NotifyUpdated(ctx, tx, g.down, job.TenantID, []string{job.ConversationID}); err != nil {
				return err
			}
			return notifyContactItemUpdated(ctx, tx, g.down, job.TenantID, job.ConversationID, job.ItemID)
		}); err != nil {
			return err
		}
	}
	return retryErr
}

// reuseExistingThumb 检查同租户中共享同一 file_id 的附件是否已有封面，命中时直接回填到 att。
func (g *VideoThumbGenerator) reuseExistingThumb(ctx context.Context, att *Attachment) (bool, error) {
	if att.FileID == nil {
		return false, nil
	}
	var existing struct {
		ThumbFileID *uuid.UUID `bun:"thumb_file_id"`
		Width       int        `bun:"width"`
		Height      int        `bun:"height"`
		DurationMs  int        `bun:"duration_ms"`
	}
	err := g.db.NewSelect().Model((*Attachment)(nil)).
		Column("thumb_file_id", "width", "height", "duration_ms").
		Where("tenant_id = ? AND file_id = ? AND thumb_file_id IS NOT NULL", att.TenantID, *att.FileID).
		Limit(1).Scan(ctx, &existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "lookup existing video thumbnail")
	}
	if existing.ThumbFileID == nil {
		return false, nil
	}
	width, height := att.Width, att.Height
	if (width == 0 || height == 0) && existing.Width > 0 && existing.Height > 0 {
		width, height = existing.Width, existing.Height
	}
	durationMs := att.DurationMs
	if durationMs == 0 && existing.DurationMs > 0 {
		durationMs = existing.DurationMs
	}
	res, err := g.db.NewUpdate().Model((*Attachment)(nil)).
		Set("thumb_file_id = ?", *existing.ThumbFileID).
		Set("width = ?", width).
		Set("height = ?", height).
		Set("duration_ms = ?", durationMs).
		Where("id = ? AND thumb_file_id IS NULL", att.ID).Exec(ctx)
	if err != nil {
		return false, errors.Wrap(err, "reuse video thumbnail")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, errors.Wrap(err, "reuse video thumbnail rows affected")
	}
	return n > 0, nil
}

// generateForAttachment 读取视频正文写入临时文件，调用提取器获取首帧与元数据，将封面落盘并原子回写附件行。
func (g *VideoThumbGenerator) generateForAttachment(ctx context.Context, att *Attachment) (bool, error) {
	body, rec, err := g.down.Media.Files.Open(ctx, *att.FileID)
	if errors.Is(err, filesystem.ErrNotFound) {
		slog.InfoContext(ctx, "video file missing before thumbnail generation", "attachment_id", att.ID, "file_id", att.FileID)
		return false, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "open video file for thumbnail")
	}

	tmpDir, err := os.MkdirTemp("", "agents-desk-vthumb-*")
	if err != nil {
		_ = body.Close()
		return false, errors.Wrap(err, "create temp dir for video thumbnail")
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	inputPath := filepath.Join(tmpDir, "input"+videoFileExt(firstNonEmptyStr(att.Filename, rec.Filename), firstNonEmptyStr(att.ContentType, rec.ContentType)))
	tmpFile, err := os.Create(inputPath)
	if err != nil {
		_ = body.Close()
		return false, errors.Wrap(err, "create temp video file")
	}
	_, copyErr := io.Copy(tmpFile, body)
	closeBodyErr := body.Close()
	closeTmpErr := tmpFile.Close()
	if copyErr != nil {
		return false, errors.Wrap(copyErr, "copy video file to temp path")
	}
	if closeBodyErr != nil {
		return false, errors.Wrap(closeBodyErr, "close video file stream")
	}
	if closeTmpErr != nil {
		return false, errors.Wrap(closeTmpErr, "close temp video file")
	}

	probe, err := g.extract(ctx, inputPath)
	if err != nil {
		return false, err
	}
	if len(probe.JPEG) == 0 || int64(len(probe.JPEG)) > int64(file.MaxThumbSize) {
		return false, errors.Wrapf(errVideoDecodeFailed, "invalid jpeg thumbnail size: %d", len(probe.JPEG))
	}

	owner := identity.Subject{Type: identity.System, ID: "video_thumb:" + att.ID, Tenant: att.TenantID}
	uploaded, err := g.down.Media.Files.Upload(ctx, owner, filesystem.FileInput{
		Disk:        g.down.Media.Files.PrivateDisk(),
		Filename:    "poster.jpg",
		ContentType: "image/jpeg",
		Size:        int64(len(probe.JPEG)),
	}, bytes.NewReader(probe.JPEG))
	if err != nil {
		return false, errors.Wrap(err, "upload generated video thumbnail")
	}
	confirmed, err := g.down.Media.Files.WithDB(g.db).Confirm(ctx, owner, uploaded.ID, file.ThumbAccept)
	if err != nil {
		_ = g.down.Media.Files.Delete(context.WithoutCancel(ctx), uploaded.ID)
		return false, errors.Wrap(err, "confirm generated video thumbnail")
	}

	width, height := att.Width, att.Height
	if width == 0 || height == 0 {
		if probe.Width > 0 && probe.Height > 0 {
			width, height = probe.Width, probe.Height
		} else if confirmed.Meta.Width > 0 && confirmed.Meta.Height > 0 {
			width, height = confirmed.Meta.Width, confirmed.Meta.Height
		}
	}
	durationMs := att.DurationMs
	if durationMs == 0 && probe.DurationMs > 0 {
		durationMs = probe.DurationMs
	}

	res, err := g.db.NewUpdate().Model((*Attachment)(nil)).
		Set("thumb_file_id = ?", confirmed.ID).
		Set("width = ?", width).
		Set("height = ?", height).
		Set("duration_ms = ?", durationMs).
		Where("id = ? AND thumb_file_id IS NULL", att.ID).Exec(ctx)
	if err != nil {
		_ = g.down.Media.Files.Delete(context.WithoutCancel(ctx), confirmed.ID)
		return false, errors.Wrap(err, "save generated video thumbnail")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, errors.Wrap(err, "check saved video thumbnail rows")
	}
	if n == 0 {
		_ = g.down.Media.Files.Delete(context.WithoutCancel(ctx), confirmed.ID)
		return false, nil
	}
	slog.InfoContext(ctx, "generated video thumbnail",
		"attachment_id", att.ID, "thumb_file_id", confirmed.ID, "width", width, "height", height, "duration_ms", durationMs)
	return true, nil
}

// ExtractVideoWithFFmpeg 使用本机 ffprobe（可选）与 ffmpeg 提取视频显示宽高、时长和最大边 640px 的首帧 JPEG 缩略图。
func ExtractVideoWithFFmpeg(ctx context.Context, videoPath string) (VideoProbeResult, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return VideoProbeResult{}, ErrFFmpegMissing
	}
	runCtx, cancel := context.WithTimeout(ctx, videoThumbTimeout)
	defer cancel()

	var result VideoProbeResult
	if ffprobePath, err := exec.LookPath("ffprobe"); err == nil {
		w, h, dur := probeVideoMetaWithFFprobe(runCtx, ffprobePath, videoPath)
		result.Width, result.Height, result.DurationMs = w, h, dur
	}

	outPath := filepath.Join(filepath.Dir(videoPath), "poster.jpg")
	// 优先在 0.5 秒附近抽帧避开片头黑屏；极短视频或定位失败时回退到第 0 秒首帧。
	seekSec := 0.5
	if result.DurationMs > 0 {
		if result.DurationMs < 400 {
			seekSec = 0
		} else {
			seekSec = math.Min(1.0, float64(result.DurationMs)/4000.0)
		}
	}

	var lastErr error
	if seekSec > 0 {
		if jpegBytes, err := runFFmpegFrame(runCtx, ffmpegPath, videoPath, outPath, seekSec); err == nil && len(jpegBytes) > 0 {
			result.JPEG = jpegBytes
			return result, nil
		} else {
			lastErr = err
		}
	}
	jpegBytes, err := runFFmpegFrame(runCtx, ffmpegPath, videoPath, outPath, 0)
	if err != nil {
		if runCtx.Err() != nil {
			return VideoProbeResult{}, errors.Wrap(runCtx.Err(), "ffmpeg thumbnail timed out")
		}
		return VideoProbeResult{}, errors.Wrapf(errVideoDecodeFailed, "%v (prev: %v)", err, lastErr)
	}
	if len(jpegBytes) == 0 {
		return VideoProbeResult{}, errors.Wrap(errVideoDecodeFailed, "ffmpeg produced empty thumbnail")
	}
	result.JPEG = jpegBytes
	return result, nil
}

// runFFmpegFrame 执行单次 ffmpeg 抽帧命令并读取生成的 JPEG 字节。
func runFFmpegFrame(ctx context.Context, ffmpegPath, inputPath, outPath string, seekSec float64) ([]byte, error) {
	_ = os.Remove(outPath)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "2"}
	if seekSec > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seekSec))
	}
	args = append(args,
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", "scale='min(640,iw)':'min(640,ih)':force_original_aspect_ratio=decrease",
		"-q:v", "4",
		"-y", outPath,
	)
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, errors.Wrapf(err, "ffmpeg stderr: %s", msg)
		}
		return nil, err
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// probeVideoMetaWithFFprobe 使用 ffprobe 读取视频轨显示宽高（含旋转校正）与时长（毫秒）；读取失败返回零值由上层兜底。
func probeVideoMetaWithFFprobe(ctx context.Context, ffprobePath, inputPath string) (width, height, durationMs int) {
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,duration:stream_tags=rotate:stream_side_data=rotation:format=duration",
		"-of", "json",
		inputPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0
	}
	return parseFFprobeJSON(out)
}

// parseFFprobeJSON 解析 ffprobe JSON 输出，返回旋转校正后的显示宽高与毫秒时长。
func parseFFprobeJSON(raw []byte) (width, height, durationMs int) {
	var parsed struct {
		Streams []struct {
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Duration string `json:"duration"`
			Tags     struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
			SideDataList []struct {
				Rotation json.RawMessage `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, 0, 0
	}
	if len(parsed.Streams) > 0 {
		s := parsed.Streams[0]
		width, height = s.Width, s.Height
		rot := parseRotation(s.Tags.Rotate)
		if rot == 0 {
			for _, sd := range s.SideDataList {
				if r := parseRotation(string(sd.Rotation)); r != 0 {
					rot = r
					break
				}
			}
		}
		if rot%180 != 0 && rot%90 == 0 {
			width, height = height, width
		}
		if parsed.Format.Duration == "" {
			parsed.Format.Duration = s.Duration
		}
	}
	if sec, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && sec > 0 && !math.IsNaN(sec) && !math.IsInf(sec, 0) {
		durationMs = int(math.Round(sec * 1000))
	}
	return max(width, 0), max(height, 0), max(durationMs, 0)
}

// parseRotation 将 ffprobe 返回的旋转角度（如 "90"、"-90"、"\"-90\""）解析为整数角度。
func parseRotation(raw string) int {
	s := strings.Trim(strings.TrimSpace(raw), `"`)
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int(math.Round(f))
}

// videoFileExt 返回适合写入临时视频文件的安全扩展名（默认 .mp4）。
func videoFileExt(filename, contentType string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4", ".mov", ".webm", ".m4v", ".mkv":
		return ext
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch strings.ToLower(mediaType) {
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	default:
		return ".mp4"
	}
}

// publishVideoThumbIfNeeded 检查刚插入的附件列表中是否存在已就绪但缺少封面的视频，存在则在事务 tx 中发布封面提取任务。
func publishVideoThumbIfNeeded(ctx context.Context, tx bun.IDB, tenantID, convID, itemID string, rows []*Attachment) error {
	if convID == "" || itemID == "" {
		return nil
	}
	for _, a := range rows {
		if a.Kind == AttachmentVideo && a.FetchStatus == FetchReady && a.FileID != nil && a.ThumbFileID == nil {
			if err := VideoThumbTopic.Publish(ctx, tx, VideoThumbJob{
				TenantID:       tenantID,
				ConversationID: convID,
				ItemID:         itemID,
			}); err != nil {
				return errors.Wrap(err, "publish video thumbnail job")
			}
			return nil
		}
	}
	return nil
}

// notifyContactItemUpdated 在视频封面生成完成后通知网页聊天插件联系人实时刷新对话或工单详情。
func notifyContactItemUpdated(ctx context.Context, tx database.Tx, down Downstream, tenantID, convID, itemID string) error {
	if down.ContactPush == nil {
		return nil
	}
	var c Conversation
	err := tx.NewSelect().Model(&c).Where("tenant_id = ? AND id = ?", tenantID, convID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "load conversation for contact push")
	}

	if c.Kind == Service && c.ChannelID != nil && *c.ChannelID != "" && c.ContactID != nil && *c.ContactID != "" {
		ch, err := channel.Find(ctx, tx, c.TenantID, *c.ChannelID)
		if err != nil {
			if errors.Is(err, channel.ErrNotFound) {
				return nil
			}
			return err
		}
		isRT := false
		for _, k := range realtimeHubKinds(down) {
			if ch.Kind == k {
				isRT = true
				break
			}
		}
		if !isRT {
			return nil
		}
		chID, contactID, ev := *c.ChannelID, *c.ContactID, push.Event{Type: push.Conversation, ID: c.ID, Seq: c.LastSeq}
		pushFn := down.ContactPush
		tx.AfterCommit(func(ctx context.Context) error {
			return errors.Wrap(pushFn(ctx, chID, contactID, ev), "push video thumbnail to contact")
		})
		return nil
	}

	if c.Kind == Ticket {
		var it Item
		err := tx.NewSelect().Model(&it).Where("tenant_id = ? AND id = ?", tenantID, itemID).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "load ticket item for contact push")
		}
		targets, err := ticketContactPushTargets(ctx, tx, down, &c, []*Item{&it})
		if err != nil || len(targets) == 0 {
			return err
		}
		ev := push.Event{Type: push.Ticket, ID: c.ID, Seq: c.LastSeq}
		pushFn := down.ContactPush
		tx.AfterCommit(func(ctx context.Context) error {
			var errs []error
			for _, target := range targets {
				if err := pushFn(ctx, target.ChannelID, target.ContactID, ev); err != nil {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		})
	}
	return nil
}

package conversation_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue/queuetest"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/push"
)

// makeJPEG 生成指定宽高的合法 JPEG 图片字节流。
func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 30, G: 110, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeMinimalMP4 生成带 ftyp/isom 头的最小合法 MP4 字节流。
func makeMinimalMP4() []byte {
	b := make([]byte, 28)
	binary.BigEndian.PutUint32(b[0:4], 20)
	copy(b[4:8], "ftyp")
	copy(b[8:12], "isom")
	copy(b[16:20], "mp41")
	return b
}

// rtConnector 模拟具备实时推送能力的网页聊天渠道连接器（如 widget）。
type rtConnector struct{}

func (*rtConnector) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		MessageTypes: []string{"text", "image", "video", "file"},
		Transport:    channel.TransportRealtimeHub,
	}
}

func (*rtConnector) Send(_ context.Context, m channel.Outgoing) (channel.SendResult, error) {
	return channel.SendResult{ExternalID: "rt-" + m.ItemID, Delivered: true}, nil
}

// TestVideoThumbGeneration 验证视频附件缺少封面时在事务中入队、worker 提取封面并回填宽高/时长、
// 推送到成员端与网页插件联系人、幂等不重复转码，以及已有封面时不触发任务。
func TestVideoThumbGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	f.down.Hub = hub
	f.down.Roles = env.Roles
	f.down.Media = conversation.Media{Files: env.Files}

	f.down.Registry = channel.Registry{channel.Widget: &rtConnector{}}

	type contactPush struct {
		ch      string
		contact string
		ev      push.Event
	}
	var contactPushes []contactPush
	f.down.ContactPush = func(_ context.Context, chID, contactID string, ev push.Event) error {
		contactPushes = append(contactPushes, contactPush{ch: chID, contact: contactID, ev: ev})
		return nil
	}

	widgetCh, err := channel.NewCreate(env.DB).Handle(ctx, f.system, channel.CreateParams{
		Kind: channel.Widget,
		Name: "官网客服",
	})
	if err != nil {
		t.Fatal(err)
	}

	uploadPrivate := func(owner identity.Subject, filename, ct string, data []byte) filesystem.File {
		t.Helper()
		rec, err := env.Files.Upload(ctx, owner, filesystem.FileInput{
			Disk: env.Files.PrivateDisk(), Filename: filename, ContentType: ct, Size: int64(len(data)),
		}, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	// 1. 客户通过网页渠道发来不带封面的视频：应在事务中自动发布 VideoThumbTopic。
	mp4Bytes := makeMinimalMP4()
	vid1 := uploadPrivate(f.system, "clip.mp4", "video/mp4", mp4Bytes)
	rec, err := conversation.NewReceive(env.DB, f.down.Registry, f.down).Handle(ctx, f.system, conversation.ReceiveParams{
		ChannelID:   widgetCh.ID,
		From:        "visitor-v1",
		FromName:    "小王",
		Attachments: []conversation.AttachmentInput{{FileID: vid1.ID.String()}},
		ExternalID:  "msg-v1",
	})
	if err != nil {
		t.Fatalf("receive video failed: %v", err)
	}
	jobs := queuetest.Pending(t, env.DB, conversation.VideoThumbTopic)
	if len(jobs) != 1 || jobs[0].ItemID != rec.Item.ID || jobs[0].ConversationID != rec.ConversationID {
		t.Fatalf("expected 1 VideoThumbJob for %s, got %+v", rec.Item.ID, jobs)
	}

	// 2. 坐席回复带已有封面的视频（如客户端或 Telegram 已提供）：不应新增 VideoThumbJob。
	vid2 := uploadPrivate(f.agent, "already.mp4", "video/mp4", mp4Bytes)
	thumb2 := uploadPrivate(f.agent, "poster.jpg", "image/jpeg", makeJPEG(t, 160, 90))
	if _, err := conversation.NewReply(env.DB, f.down).Handle(ctx, f.agent, rec.ConversationID, conversation.ReplyBody{
		Attachments: []conversation.AttachmentInput{
			{FileID: vid2.ID.String(), ThumbFileID: thumb2.ID.String(), Width: 1280, Height: 720, DurationMs: 5000},
		},
	}); err != nil {
		t.Fatalf("reply with existing thumb failed: %v", err)
	}
	if after := queuetest.Pending(t, env.DB, conversation.VideoThumbTopic); len(after) != 1 {
		t.Fatalf("video with existing thumb should not publish VideoThumbJob, got %d jobs", len(after))
	}

	// 3. 缺少 ffmpeg 时：worker 记录告警并平稳返回 nil，不触发死循环重试。
	missingGen := conversation.NewVideoThumbGenerator(env.DB, f.down, func(_ context.Context, _ string) (conversation.VideoProbeResult, error) {
		return conversation.VideoProbeResult{}, conversation.ErrFFmpegMissing
	})
	if err := missingGen.Job(ctx, jobs[0]); err != nil {
		t.Fatalf("missing ffmpeg should return nil, got %v", err)
	}

	// 4. 正常执行 worker：验证提取器收到完整临时 MP4、回填封面与旋转后宽高/时长、并推送给成员和客户。
	var ownerID string
	if err := env.DB.NewSelect().Table("members").Column("id").Limit(1).Scan(ctx, &ownerID); err != nil {
		t.Fatalf("load owner id: %v", err)
	}
	memberSub := hub.Subscribe(push.Channel(f.system.Tenant, ownerID))
	defer memberSub.Close()
	contactPushes = nil
	calls := 0
	posterBytes := makeJPEG(t, 360, 640)
	gen := conversation.NewVideoThumbGenerator(env.DB, f.down, func(_ context.Context, videoPath string) (conversation.VideoProbeResult, error) {
		calls++
		if !strings.HasSuffix(videoPath, ".mp4") {
			t.Errorf("expected .mp4 temp file, got %s", videoPath)
		}
		raw, err := os.ReadFile(videoPath)
		if err != nil {
			t.Fatalf("read temp video failed: %v", err)
		}
		if !bytes.Equal(raw, mp4Bytes) {
			t.Errorf("temp video bytes mismatch: got %d bytes", len(raw))
		}
		return conversation.VideoProbeResult{
			JPEG:       posterBytes,
			Width:      720,
			Height:     1280,
			DurationMs: 9350,
		}, nil
	})
	if err := gen.Job(ctx, jobs[0]); err != nil {
		t.Fatalf("video thumb job failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected extractor called once, got %d", calls)
	}

	// 成员端与 Widget 客户都应收到实时刷新推送。
	var memberEv push.Event
	if err := json.Unmarshal(broadcasttest.Receive(t, memberSub).Data, &memberEv); err != nil {
		t.Fatalf("unmarshal member push: %v", err)
	}
	if memberEv.Type != push.Conversation || memberEv.ID != rec.ConversationID {
		t.Fatalf("unexpected member push event: %+v", memberEv)
	}
	if len(contactPushes) != 1 || contactPushes[0].ch != widgetCh.ID || contactPushes[0].ev.ID != rec.ConversationID {
		t.Fatalf("expected 1 contact push for widget channel, got %+v", contactPushes)
	}

	// 验证时间线返回了 ThumbURL 以及补齐后的宽高与时长。
	tl, err := conversation.NewTimeline(env.DB, f.down.Media).Handle(ctx, f.agent, rec.ConversationID, 0, 20)
	if err != nil {
		t.Fatalf("load timeline failed: %v", err)
	}
	var got *conversation.AttachmentDTO
	for _, it := range tl {
		if it.ID == rec.Item.ID && len(it.Attachments) == 1 {
			a := it.Attachments[0]
			got = &a
			break
		}
	}
	if got == nil {
		t.Fatalf("video attachment not found in timeline")
	}
	if !strings.Contains(got.ThumbURL, "variant=thumb") || got.Width != 720 || got.Height != 1280 || got.DurationMs != 9350 {
		t.Fatalf("unexpected updated video attachment DTO: %+v", got)
	}

	// 5. 幂等校验：再次执行同一任务不应重复调用提取器。
	if err := gen.Job(ctx, jobs[0]); err != nil {
		t.Fatalf("idempotent rerun failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("idempotent rerun should not invoke extractor again, calls=%d", calls)
	}

	// 6. 复用校验：工单广播等共享同一 file_id 的克隆附件应直接复用已有封面，不重复转码。
	srcAtts, err := conversation.LoadItemAttachments(ctx, env.DB, f.system.Tenant, rec.Item.ID)
	if err != nil || len(srcAtts) != 1 {
		t.Fatalf("load source attachment failed: %v len=%d", err, len(srcAtts))
	}
	clonedSrc := *srcAtts[0]
	clonedSrc.ThumbFileID = nil // 模拟封面尚未生成时就已被广播克隆出的记录
	clonedItem, err := conversation.NewSendSystemMessage(env.DB, f.down).HandleTranslated(
		ctx, f.system, rec.ConversationID, "广播视频", "", "", nil, &clonedSrc,
	)
	if err != nil {
		t.Fatalf("clone system message with video failed: %v", err)
	}
	if err := gen.Job(ctx, conversation.VideoThumbJob{
		TenantID:       f.system.Tenant,
		ConversationID: rec.ConversationID,
		ItemID:         clonedItem.ID,
	}); err != nil {
		t.Fatalf("reuse video thumb job failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("cloned video sharing file_id should reuse existing thumb without calling extractor, calls=%d", calls)
	}
	reusedAtts, err := conversation.LoadItemAttachments(ctx, env.DB, f.system.Tenant, clonedItem.ID)
	if err != nil || len(reusedAtts) != 1 || reusedAtts[0].ThumbFileID == nil || *reusedAtts[0].ThumbFileID != *srcAtts[0].ThumbFileID {
		t.Fatalf("expected cloned attachment to reuse thumb_file_id %v, got %+v", srcAtts[0].ThumbFileID, reusedAtts)
	}
}

// TestExtractVideoWithFFmpeg 在本机安装了 ffmpeg 时，生成真实短 MP4 并端到端验证抽帧与元数据解析。
func TestExtractVideoWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed in PATH")
	}
	dir := t.TempDir()
	sample := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command(ffmpegPath,
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=320x180:d=1",
		"-pix_fmt", "yuv420p", "-y", sample,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate sample mp4: %v (%s)", err, string(out))
	}
	res, err := conversation.ExtractVideoWithFFmpeg(context.Background(), sample)
	if err != nil {
		t.Fatalf("ExtractVideoWithFFmpeg failed: %v", err)
	}
	if len(res.JPEG) == 0 {
		t.Fatal("expected non-empty JPEG bytes")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(res.JPEG))
	if err != nil {
		t.Fatalf("invalid JPEG output: %v", err)
	}
	if cfg.Width != 320 || cfg.Height != 180 {
		t.Fatalf("expected 320x180 JPEG, got %dx%d", cfg.Width, cfg.Height)
	}
}

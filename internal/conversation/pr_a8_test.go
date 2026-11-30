package conversation_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestAMRVoiceUploadAndMaterialize 验证 audio/amr 语音格式可经文件系统 Confirm 与客户来信入库物化为 .amr 附件。
func TestAMRVoiceUploadAndMaterialize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "amr-alpha")

	amrBytes := append([]byte("#!AMR\n"), bytes.Repeat([]byte{0x3c, 0x01, 0x02}, 16)...)
	fetcher := &mockMediaFetcher{
		media: map[string][]byte{"amr-1": amrBytes},
		mime:  map[string]string{"amr-1": "audio/amr"},
		name:  map[string]string{"amr-1": "voice-msg"},
	}
	reg := channel.Registry{channel.Test: fetcher}
	down := conversation.Downstream{
		Roles: env.Roles,
		Media: conversation.Media{Files: env.Files},
		Sinks: f.down.Sinks,
	}

	rec, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, f.system, conversation.ReceiveParams{
		ChannelID:  f.ch.ID,
		From:       "cust-amr",
		FromName:   "AMR Visitor",
		ExternalID: "ext-amr-1",
		IncomingAttachments: []conversation.IncomingAttachment{
			{Kind: "audio", Filename: "voice-msg", ContentType: "audio/amr", Size: int64(len(amrBytes)), SourceRef: "amr-1", AutoFetch: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ingestor := conversation.NewMediaIngestor(env.DB, reg, down)
	if err := ingestor.Job(ctx, conversation.MediaIngestJob{
		TenantID:       f.system.Tenant,
		ConversationID: rec.ConversationID,
		ItemID:         rec.Item.ID,
	}); err != nil {
		t.Fatalf("AMR 媒体拉取失败：%v", err)
	}

	var att conversation.Attachment
	if err := env.DB.NewSelect().Model(&att).Where("item_id = ?", rec.Item.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if att.FetchStatus != conversation.FetchReady || att.FileID == nil || att.ContentType != "audio/amr" {
		t.Fatalf("AMR 附件状态异常：%+v", att)
	}
	storedFile, err := env.Files.Get(ctx, *att.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if storedFile.Filename != "voice-msg.amr" {
		t.Fatalf("AMR 文件扩展名应补齐为 .amr，实际 %q", storedFile.Filename)
	}
}

// TestDeliverJobReclaimsFailedDelivery 验证队列死信重试再次调用 Deliver.Job 时可从 failed 恢复投递并清除 translation_failed。
func TestDeliverJobReclaimsFailedDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)

	alpha, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "DeadRetry", Slug: "dead-retry", OwnerEmail: "owner@dead-retry.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.ID}
	subOwner := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	ch, err := channel.NewCreate(env.DB).Handle(ctx, sys, channel.CreateParams{Kind: channel.Test, Name: "测试渠道"})
	if err != nil {
		t.Fatal(err)
	}
	conn := &captureConnector{}
	reg := channel.Registry{channel.Test: conn}
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })

	failDown := conversation.Downstream{
		Hub:   hub,
		Roles: env.Roles,
		AutoTranslate: func(_ context.Context, _ conversation.AutoTranslateJob) (string, string, bool, error) {
			return "", "", false, errors.New("llm unavailable")
		},
	}
	rec, err := conversation.NewReceive(env.DB, reg, failDown).Handle(ctx, sys, conversation.ReceiveParams{
		ChannelID: ch.ID, From: "cust-dead", FromName: "Visitor", Text: "Help please",
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conversation.NewReply(env.DB, failDown).Handle(ctx, subOwner, rec.ConversationID, conversation.ReplyBody{
		Text:          "请稍等，马上为您处理",
		AutoTranslate: &conversation.AutoTranslateRequest{Language: "en"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := conversation.Appended{TenantID: alpha.ID, ConversationID: rec.ConversationID, ItemID: reply.ID, Seq: reply.Seq}
	failDeliver := conversation.NewDeliver(env.DB, reg, failDown)
	if err := failDeliver.Job(ctx, job); !errors.Is(err, conversation.ErrAutoTranslateFailed) {
		t.Fatalf("期望 ErrAutoTranslateFailed，实际 %v", err)
	}
	if err := failDeliver.OnDead(ctx, job, conversation.ErrAutoTranslateFailed); err != nil {
		t.Fatal(err)
	}

	okDown := failDown
	okDown.AutoTranslate = func(_ context.Context, _ conversation.AutoTranslateJob) (string, string, bool, error) {
		return "One moment, handling it now.", "en", true, nil
	}
	if err := conversation.NewDeliver(env.DB, reg, okDown).Job(ctx, job); err != nil {
		t.Fatalf("从 failed 状态重跑 Deliver.Job 应成功，实际 %v", err)
	}
	if len(conn.sent) != 1 || conn.sent[0].Text != "One moment, handling it now." {
		t.Fatalf("重跑 Deliver.Job 应完成翻译并投递译文：%v", conn.sent)
	}
	var d conversation.Delivery
	if err := env.DB.NewSelect().Model(&d).Where("item_id = ?", reply.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if d.Status != conversation.Delivered || d.Error != "" {
		t.Fatalf("重跑后 delivery 状态应为 delivered 且清空 error：%+v", d)
	}
	var item conversation.Item
	if err := env.DB.NewSelect().Model(&item).Where("id = ?", reply.ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if item.Derived["translation_failed"] != nil {
		t.Fatalf("重跑成功后应清除 translation_failed：%+v", item.Derived)
	}
}

// TestMediaIngestorOnDeadAndRecoverStaleFetches 验证媒体任务死信收敛、陈旧 fetching 抢占及定时恢复行为。
func TestMediaIngestorOnDeadAndRecoverStaleFetches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "media-recover")

	videoPayload := makeMP4Box()
	fetcher := &mockMediaFetcher{
		media: map[string][]byte{"vid-1": videoPayload, "vid-2": videoPayload},
		mime:  map[string]string{"vid-1": "video/mp4", "vid-2": "video/mp4"},
		name:  map[string]string{"vid-1": "clip1.mp4", "vid-2": "clip2.mp4"},
	}
	reg := channel.Registry{channel.Test: fetcher}
	down := conversation.Downstream{
		Roles: env.Roles,
		Media: conversation.Media{Files: env.Files},
		Sinks: f.down.Sinks,
	}

	rec, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, f.system, conversation.ReceiveParams{
		ChannelID:  f.ch.ID,
		From:       "cust-media",
		FromName:   "Media Visitor",
		ExternalID: "ext-media-1",
		IncomingAttachments: []conversation.IncomingAttachment{
			{Kind: "image", Filename: "pic.png", ContentType: "image/png", Size: 64, SourceRef: "missing-img", AutoFetch: true},
			{Kind: "video", Filename: "clip1.mp4", ContentType: "video/mp4", Size: int64(len(videoPayload)), SourceRef: "vid-1", AutoFetch: false},
			{Kind: "video", Filename: "clip2.mp4", ContentType: "video/mp4", Size: int64(len(videoPayload)), SourceRef: "vid-2", AutoFetch: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var atts []conversation.Attachment
	if err := env.DB.NewSelect().Model(&atts).Where("item_id = ?", rec.Item.ID).OrderExpr("position ASC").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if len(atts) != 3 {
		t.Fatalf("期望 3 条附件，实际 %d", len(atts))
	}

	// 1. OnDead 仅将 pending 图片收敛为 unavailable，保留 remote 视频
	ingestor := conversation.NewMediaIngestor(env.DB, reg, down)
	if err := ingestor.OnDead(ctx, conversation.MediaIngestJob{
		TenantID:       f.system.Tenant,
		ConversationID: rec.ConversationID,
		ItemID:         rec.Item.ID,
	}, errors.New("upstream unreachable")); err != nil {
		t.Fatal(err)
	}
	if err := env.DB.NewSelect().Model(&atts).Where("item_id = ?", rec.Item.ID).OrderExpr("position ASC").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if atts[0].FetchStatus != conversation.FetchUnavailable || atts[1].FetchStatus != conversation.FetchRemote || atts[2].FetchStatus != conversation.FetchRemote {
		t.Fatalf("OnDead 后状态异常：%+v", atts)
	}

	// 2. 陈旧 fetching（>5m）可被定时回收器恢复为 remote，活跃 fetching 不受影响
	staleAt := time.Now().UTC().Add(-6 * time.Minute)
	freshAt := time.Now().UTC().Add(-1 * time.Minute)
	if _, err := env.DB.NewRaw(`UPDATE timeline_attachments SET fetch_status = ?, updated_at = ? WHERE id = ?`,
		conversation.FetchFetching, staleAt, atts[1].ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.NewRaw(`UPDATE timeline_attachments SET fetch_status = ?, updated_at = ? WHERE id = ?`,
		conversation.FetchFetching, freshAt, atts[2].ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	recovered, err := conversation.RecoverStaleMediaFetches(ctx, env.DB, 5*time.Minute, 100)
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("应仅恢复 1 条超时 fetching 记录，实际 %d", recovered)
	}

	if err := env.DB.NewSelect().Model(&atts).Where("item_id = ?", rec.Item.ID).OrderExpr("position ASC").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if atts[1].FetchStatus != conversation.FetchRemote || atts[2].FetchStatus != conversation.FetchFetching {
		t.Fatalf("RecoverStaleMediaFetches 后状态异常：att1=%s att2=%s", atts[1].FetchStatus, atts[2].FetchStatus)
	}

	// 3. 超时停留在 fetching 的记录也可在点击 FetchAttachment 时直接抢占重拉（异步返回 fetching，完成后变为 ready）
	if _, err := env.DB.NewRaw(`UPDATE timeline_attachments SET fetch_status = ?, updated_at = ? WHERE id = ?`,
		conversation.FetchFetching, staleAt, atts[2].ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	fetchAct := conversation.NewFetchAttachment(env.DB, reg, down)
	gotDTO, err := fetchAct.Handle(ctx, f.agent, rec.ConversationID, atts[2].ID)
	if err != nil {
		t.Fatalf("抢占超时 fetching 记录重拉失败：%v", err)
	}
	if gotDTO.Status != conversation.FetchFetching {
		t.Fatalf("发起异步重拉后应立即返回 fetching：%+v", gotDTO)
	}
	fetchAct.Wait()
	items, err := conversation.NewTimeline(env.DB, down.Media).Handle(ctx, f.agent, rec.ConversationID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := items[0].Attachments[2]; got.Status != conversation.FetchReady || got.URL == "" {
		t.Fatalf("重拉完成后应为 ready：%+v", got)
	}
}

// TestMediaFetchCancelAndPermanentFailure 验证托管并发下载器的主动取消、平滑停机回退与永久格式错误拦截。
func TestMediaFetchCancelAndPermanentFailure(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	f := setup(t, env, "media-cancel-test")

	started := make(chan struct{}, 2)
	blockCh := make(chan struct{})
	reg := channel.Registry{
		channel.Test: &blockingMediaFetcher{
			started: started,
			blockCh: blockCh,
			badRef:  "bad-mkv",
			badData: append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x82, 0x88}, []byte("matroska-payload-padding")...),
		},
	}

	down := f.down
	down.Media = conversation.Media{Files: env.Files, ServerMaxUpload: 50 * filesystem.MiB}
	mgr := conversation.NewMediaFetchManager(env.DB, reg, down, nil, 2)
	down.MediaFetcher = mgr

	rec, err := conversation.NewReceive(env.DB, reg, down).Handle(ctx, f.system, conversation.ReceiveParams{
		ChannelID: f.ch.ID, From: "u-cancel", FromName: "Alice", ExternalID: "tg:cancel-1", Text: "videos",
		IncomingAttachments: []conversation.IncomingAttachment{
			{Kind: conversation.AttachmentVideo, Filename: "slow.mp4", ContentType: "video/mp4", Size: 64 << 20, SourceRef: "slow-1", AutoFetch: false},
			{Kind: conversation.AttachmentVideo, Filename: "clip.mkv", ContentType: "application/octet-stream", Size: 64, SourceRef: "bad-mkv", AutoFetch: false},
			{Kind: conversation.AttachmentVideo, Filename: "gone.mp4", ContentType: "video/mp4", Size: 64, SourceRef: "gone-ref", AutoFetch: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var atts []conversation.Attachment
	if err := env.DB.NewSelect().Model(&atts).Where("item_id = ?", rec.Item.ID).OrderExpr("position ASC").Scan(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. 发起拉取并主动取消：立即释放下载并将状态干净回退为 remote。
	startDTO, err := conversation.NewFetchAttachment(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[0].ID)
	if err != nil || startDTO.Status != conversation.FetchFetching {
		t.Fatalf("start fetch: dto=%+v err=%v", startDTO, err)
	}
	<-started
	cancelDTO, err := conversation.NewCancelAttachmentFetch(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[0].ID)
	if err != nil || cancelDTO.Status != conversation.FetchRemote || cancelDTO.Error != "" {
		t.Fatalf("cancel fetch should revert to remote: dto=%+v err=%v", cancelDTO, err)
	}

	// 2. 再次发起拉取并在 Shutdown 时验证自动回退为 remote（不残留 fetching）。
	if _, err := conversation.NewFetchAttachment(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[0].ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown media fetcher: %v", err)
	}
	var afterShut conversation.Attachment
	if err := env.DB.NewSelect().Model(&afterShut).Where("id = ?", atts[0].ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if afterShut.FetchStatus != conversation.FetchRemote {
		t.Fatalf("after shutdown expected remote, got %s", afterShut.FetchStatus)
	}

	// 3. MKV 视频在全类型放开策略下经流前嗅探一步落盘为 ready 且自动识别为 video/x-matroska。
	mgr2 := conversation.NewMediaFetchManager(env.DB, reg, down, nil, 2)
	down.MediaFetcher = mgr2
	if _, err := conversation.NewFetchAttachment(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[1].ID); err != nil {
		t.Fatal(err)
	}
	mgr2.Wait()
	var afterMKV conversation.Attachment
	if err := env.DB.NewSelect().Model(&afterMKV).Where("id = ?", atts[1].ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if afterMKV.FetchStatus != conversation.FetchReady || afterMKV.ContentType != "video/x-matroska" {
		t.Fatalf("mkv expected ready/video/x-matroska, got %s/%s", afterMKV.FetchStatus, afterMKV.ContentType)
	}

	// 4. 远端源文件失效标记为 unavailable(channel.media_unavailable)，再次点击直接返回错误拒绝空转。
	if _, err := conversation.NewFetchAttachment(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[2].ID); err != nil {
		t.Fatal(err)
	}
	mgr2.Wait()
	var afterGone conversation.Attachment
	if err := env.DB.NewSelect().Model(&afterGone).Where("id = ?", atts[2].ID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if afterGone.FetchStatus != conversation.FetchUnavailable || afterGone.FetchError != channel.ErrMediaUnavailable.Code() {
		t.Fatalf("gone video expected unavailable/channel.media_unavailable, got %s/%s", afterGone.FetchStatus, afterGone.FetchError)
	}
	if _, err := conversation.NewFetchAttachment(env.DB, reg, down).Handle(ctx, f.agent, rec.ConversationID, atts[2].ID); !errors.Is(err, channel.ErrMediaUnavailable) {
		t.Fatalf("retry permanently unavailable attachment should fail with ErrMediaUnavailable, got %v", err)
	}
}

type blockingMediaFetcher struct {
	started chan struct{}
	blockCh chan struct{}
	badRef  string
	badData []byte
}

func (*blockingMediaFetcher) Capabilities() channel.Capabilities {
	return channel.Capabilities{MessageTypes: []string{"video"}}
}

func (*blockingMediaFetcher) Send(_ context.Context, _ channel.Outgoing) (channel.SendResult, error) {
	return channel.SendResult{}, nil
}

func (m *blockingMediaFetcher) FetchMedia(ctx context.Context, _ *channel.Channel, ref string, _ int64) (*channel.FetchedMedia, error) {
	if ref == "gone-ref" {
		return nil, channel.ErrMediaUnavailable.New()
	}
	if ref == m.badRef {
		return &channel.FetchedMedia{
			Body:        io.NopCloser(bytes.NewReader(m.badData)),
			Filename:    "clip.mkv",
			ContentType: "application/octet-stream",
			Size:        int64(len(m.badData)),
		}, nil
	}
	select {
	case m.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.blockCh:
		return nil, channel.ErrMediaUnavailable.New()
	}
}

type mockMediaFetcher struct {
	media map[string][]byte
	mime  map[string]string
	name  map[string]string
}

func (*mockMediaFetcher) Capabilities() channel.Capabilities {
	return channel.Capabilities{MessageTypes: []string{"text", "image", "audio", "video", "file"}}
}

func (*mockMediaFetcher) Send(_ context.Context, _ channel.Outgoing) (channel.SendResult, error) {
	return channel.SendResult{}, nil
}

func (m *mockMediaFetcher) FetchMedia(_ context.Context, _ *channel.Channel, ref string, _ int64) (*channel.FetchedMedia, error) {
	data, ok := m.media[ref]
	if !ok {
		return nil, channel.ErrMediaUnavailable.New()
	}
	return &channel.FetchedMedia{
		Body:        io.NopCloser(bytes.NewReader(data)),
		Filename:    m.name[ref],
		ContentType: m.mime[ref],
		Size:        int64(len(data)),
	}, nil
}

func makeMP4Box() []byte {
	var buf bytes.Buffer
	// ftyp box
	buf.Write([]byte{0x00, 0x00, 0x00, 0x18})
	buf.WriteString("ftypmp42")
	buf.Write([]byte{0x00, 0x00, 0x00, 0x00})
	buf.WriteString("mp42isom")
	// mdat box
	buf.Write([]byte{0x00, 0x00, 0x00, 0x10})
	buf.WriteString("mdat01234567")
	return buf.Bytes()
}

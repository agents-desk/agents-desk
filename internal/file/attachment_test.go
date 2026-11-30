package file_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"mime/multipart"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/file"
)

func TestAttachmentPolicyLimits(t *testing.T) {
	t.Parallel()

	p := file.DefaultAttachmentPolicy
	member := p.MemberLimits(50 * filesystem.MiB)
	if member.MaxAttachments != 10 ||
		member.MaxImageBytes != int64(10*filesystem.MiB) ||
		member.MaxAudioBytes != int64(15*filesystem.MiB) ||
		member.MaxFileBytes != int64(20*filesystem.MiB) ||
		member.MaxVideoBytes != int64(50*filesystem.MiB) {
		t.Fatalf("默认成员限制不符：%+v", member)
	}

	visitor := p.VisitorLimits(50 * filesystem.MiB)
	if visitor.MaxImageBytes != int64(10*filesystem.MiB) ||
		visitor.MaxAudioBytes != int64(15*filesystem.MiB) ||
		visitor.MaxFileBytes != int64(20*filesystem.MiB) ||
		visitor.MaxVideoBytes != int64(20*filesystem.MiB) {
		t.Fatalf("默认访客限制应将视频封顶在 20 MiB：%+v", visitor)
	}

	// 服务器硬顶小于配置值时统一按硬顶截断
	clamped := p.MemberLimits(12 * filesystem.MiB)
	if clamped.MaxImageBytes != int64(10*filesystem.MiB) ||
		clamped.MaxAudioBytes != int64(12*filesystem.MiB) ||
		clamped.MaxFileBytes != int64(12*filesystem.MiB) ||
		clamped.MaxVideoBytes != int64(12*filesystem.MiB) {
		t.Fatalf("服务器硬顶截断不符：%+v", clamped)
	}

	// 访客封顶低于图片上限时，所有类型均受访客封顶约束
	tightVisitor := file.AttachmentPolicy{
		MaxAttachments: 5,
		ImageMaxMB:     10,
		AudioMaxMB:     15,
		FileMaxMB:      20,
		VideoMaxMB:     50,
		VisitorMaxMB:   5,
	}.VisitorLimits(50 * filesystem.MiB)
	if tightVisitor.MaxImageBytes != int64(5*filesystem.MiB) ||
		tightVisitor.MaxVideoBytes != int64(5*filesystem.MiB) {
		t.Fatalf("访客紧缩封顶不符：%+v", tightVisitor)
	}

	if got := file.ServerMaxUploadMB(50 * filesystem.MiB); got != 50 {
		t.Fatalf("ServerMaxUploadMB(50MiB) 应为 50，实际 %d", got)
	}
	if got := file.ServerMaxUploadMB(0); got != 0 {
		t.Fatalf("ServerMaxUploadMB(0) 应为 0，实际 %d", got)
	}
}

func TestClassifyAttachmentKind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ct   string
		want string
	}{
		{"a.png", "image/png", "image"},
		{"icon.svg", "image/svg+xml", "file"},
		{"clip.mov", "application/octet-stream", "video"},
		{"voice.ogg", "audio/ogg; codecs=opus", "audio"},
		{"doc.pdf", "application/pdf", "file"},
		{"app.js", "text/javascript", "file"},
		{"page.html", "text/html", "file"},
	}
	for _, tc := range cases {
		if got := file.ClassifyAttachmentKind(tc.name, tc.ct); got != tc.want {
			t.Fatalf("ClassifyAttachmentKind(%q, %q) = %q, want %q", tc.name, tc.ct, got, tc.want)
		}
	}
}

func TestRegisterAttachmentUploadDynamicLimits(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)

	var currentMaxFileBytes atomic.Int64
	currentMaxFileBytes.Store(1024) // 初始只允许 1 KiB 文本文件

	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Validate: func(_ context.Context, _ string) (identity.Subject, error) {
			return apptest.Admin, nil
		},
		Accounts: identity.Accounts{
			apptest.Admin.Type: func(_ context.Context, sub identity.Subject) (identity.Subject, error) {
				return sub, nil
			},
		},
	})
	file.RegisterAttachmentUpload(api, api.RequireToken(), env.Files, 20*filesystem.MiB, file.AttachmentUploadOptions{
		ResolveLimits: func(context.Context) (file.AttachmentLimits, error) {
			return file.AttachmentLimits{
				MaxAttachments: 10,
				MaxImageBytes:  int64(10 * filesystem.MiB),
				MaxAudioBytes:  int64(10 * filesystem.MiB),
				MaxFileBytes:   currentMaxFileBytes.Load(),
				MaxVideoBytes:  int64(20 * filesystem.MiB),
			}, nil
		},
	})

	uploadText := func(size int) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "note.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(bytes.Repeat([]byte("a"), size))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/files", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer test")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 2 KiB 超出当前 1 KiB 文件上限，应立即返回 422
	if rec := uploadText(2048); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超限文件应返回 422，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 动态放宽至 4 KiB 后，无需重启路由即可上传成功
	currentMaxFileBytes.Store(4096)
	rec := uploadText(2048)
	if rec.Code != http.StatusCreated {
		t.Fatalf("调大上限后应上传成功，实际 %d %s", rec.Code, rec.Body.String())
	}
	var saved filesystem.File
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Size != 2048 {
		t.Fatalf("保存的文件大小应为 2048，实际 %d", saved.Size)
	}

	// 本地磁盘调用直传登记接口 /files/prepare 应返回 422 filesystem.direct_upload_unsupported，供前端透明降级
	prepReq := httptest.NewRequest(http.MethodPost, "/files/prepare", bytes.NewBufferString(`{"filename":"note.txt","content_type":"text/plain","size":1024}`))
	prepReq.Header.Set("Content-Type", "application/json")
	prepReq.Header.Set("Authorization", "Bearer test")
	prepRec := httptest.NewRecorder()
	r.ServeHTTP(prepRec, prepReq)
	if prepRec.Code != http.StatusUnprocessableEntity || !bytes.Contains(prepRec.Body.Bytes(), []byte("filesystem.direct_upload_unsupported")) {
		t.Fatalf("本地磁盘直传登记应返回 direct_upload_unsupported，实际 %d %s", prepRec.Code, prepRec.Body.String())
	}

	// QuickTime 容器封装（ftypqt  ）保存为 .mp4 扩展名时应正常上传并规范识别为 video/quicktime
	qtMP4 := []byte{
		0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0x00, 0x00, 0x00, 0x00,
		'q', 't', ' ', ' ', 0x00, 0x00, 0x00, 0x08, 'w', 'i', 'd', 'e',
	}
	var qtBody bytes.Buffer
	qtMW := multipart.NewWriter(&qtBody)
	qtPart, err := qtMW.CreateFormFile("file", "20261130132912.mp4")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = qtPart.Write(qtMP4)
	_ = qtMW.Close()
	qtReq := httptest.NewRequest(http.MethodPost, "/files", &qtBody)
	qtReq.Header.Set("Content-Type", qtMW.FormDataContentType())
	qtReq.Header.Set("Authorization", "Bearer test")
	qtRec := httptest.NewRecorder()
	r.ServeHTTP(qtRec, qtReq)
	if qtRec.Code != http.StatusCreated {
		t.Fatalf("QuickTime 封装的 .mp4 应上传成功，实际 %d %s", qtRec.Code, qtRec.Body.String())
	}
	var qtSaved filesystem.File
	if err := json.Unmarshal(qtRec.Body.Bytes(), &qtSaved); err != nil {
		t.Fatal(err)
	}
	if qtSaved.ContentType != "video/quicktime" {
		t.Fatalf("QuickTime 封装的 .mp4 应规范识别为 video/quicktime，实际 %q", qtSaved.ContentType)
	}
}

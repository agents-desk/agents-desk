package widget

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/file"
	"agents-desk/internal/platformsettings"
)

func TestWidgetDynamicAttachmentPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)
	f := setup(t, env, "att-policy")
	attGroup := platformsettings.NewAttachmentsGroup(env.DB)
	serverMax := 20 * filesystem.MiB

	r := chi.NewRouter()
	down := conversation.Downstream{
		Media: conversation.Media{
			Files:           env.Files,
			Crypt:           env.Crypt,
			Attachments:     attGroup,
			ServerMaxUpload: serverMax,
		},
	}
	reg := channel.DefaultRegistry()
	reg[channel.Widget] = NewConnector(nil)
	r.Route("/w/{channel}/api", func(cr chi.Router) {
		cr.Use(Middleware(env.DB))
		api := rest.New(cr, rest.Options{
			Validate: f.tokens.Validate,
			Accounts: identity.Accounts{contact.Type: Resolve(env.DB)},
			Tenant:   TenantFromRequest,
		})
		RegisterVisitorRoutes(api, api.RequireToken(), env.DB, env.Crypt, f.tokens, conversation.NewReceive(env.DB, reg, down), down, serverMax)
	})

	readConfig := func() ConfigDTO {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/w/"+f.widget.ID+"/api/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("读取公开配置失败：%d %s", rec.Code, rec.Body.String())
		}
		var cfg ConfigDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	sess, _ := f.session(t, SessionBody{})
	uploadText := func(name string, size int) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(bytes.Repeat([]byte("x"), size))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/w/"+f.widget.ID+"/api/files", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+sess.Token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 管理后台收紧访客上限为 1 MiB、单条最多 2 个附件
	save := platformsettings.NewSaveAttachments(env.DB, attGroup, serverMax)
	if _, err := save.Handle(ctx, apptest.Admin, file.AttachmentPolicy{
		MaxAttachments: 2,
		ImageMaxMB:     5,
		AudioMaxMB:     5,
		FileMaxMB:      5,
		VideoMaxMB:     10,
		VisitorMaxMB:   1,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := readConfig()
	if cfg.Attachments.MaxAttachments != 2 ||
		cfg.Attachments.MaxImageBytes != int64(filesystem.MiB) ||
		cfg.Attachments.MaxFileBytes != int64(filesystem.MiB) ||
		cfg.Attachments.MaxVideoBytes != int64(filesystem.MiB) {
		t.Fatalf("访客公开配置未按 visitor_max_mb 生效：%+v", cfg.Attachments)
	}

	// 上传 1.5 MiB 文本文件立即在上传接口被拒绝
	if rec := uploadText("big.txt", 3*512*1024); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超访客上限 1 MiB 的上传应返回 422，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 上传 3 个小文件，发送超过 max_attachments=2 时被确认阶段拒绝
	ids := make([]conversation.AttachmentInput, 3)
	for i := range ids {
		rec := uploadText("small.txt", 64)
		if rec.Code != http.StatusCreated {
			t.Fatalf("小文件上传应成功，实际 %d %s", rec.Code, rec.Body.String())
		}
		var saved filesystem.File
		if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
			t.Fatal(err)
		}
		ids[i] = conversation.AttachmentInput{FileID: saved.ID.String()}
	}
	sendPayload, _ := json.Marshal(MessageBody{Text: "hi", Attachments: ids})
	sendReq := httptest.NewRequest(http.MethodPost, "/w/"+f.widget.ID+"/api/messages", bytes.NewReader(sendPayload))
	sendReq.Header.Set("Content-Type", "application/json")
	sendReq.Header.Set("Authorization", "Bearer "+sess.Token)
	sendRec := httptest.NewRecorder()
	r.ServeHTTP(sendRec, sendReq)
	if sendRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超出动态 max_attachments=2 应返回 422，实际 %d %s", sendRec.Code, sendRec.Body.String())
	}

	// 2. 管理后台放宽访客上限至 3 MiB、单条最多 3 个附件后立即生效
	if _, err := save.Handle(ctx, apptest.Admin, file.AttachmentPolicy{
		MaxAttachments: 3,
		ImageMaxMB:     5,
		AudioMaxMB:     5,
		FileMaxMB:      5,
		VideoMaxMB:     10,
		VisitorMaxMB:   3,
	}); err != nil {
		t.Fatal(err)
	}

	cfg = readConfig()
	if cfg.Attachments.MaxAttachments != 3 || cfg.Attachments.MaxFileBytes != int64(3*filesystem.MiB) {
		t.Fatalf("放宽后访客配置未更新：%+v", cfg.Attachments)
	}
	if rec := uploadText("big.txt", 3*512*1024); rec.Code != http.StatusCreated {
		t.Fatalf("放宽访客上限后 1.5 MiB 应上传成功，实际 %d %s", rec.Code, rec.Body.String())
	}
	sendReq2 := httptest.NewRequest(http.MethodPost, "/w/"+f.widget.ID+"/api/messages", bytes.NewReader(sendPayload))
	sendReq2.Header.Set("Content-Type", "application/json")
	sendReq2.Header.Set("Authorization", "Bearer "+sess.Token)
	sendRec2 := httptest.NewRecorder()
	r.ServeHTTP(sendRec2, sendReq2)
	if sendRec2.Code != http.StatusCreated {
		t.Fatalf("放宽 max_attachments=3 后发送应成功，实际 %d %s", sendRec2.Code, sendRec2.Body.String())
	}
}

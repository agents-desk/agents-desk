package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestTelegramBotEditDeleteAndEditedWebhook 验证 Telegram Bot 渠道的出站原地编辑、删除与入站 edited_message Webhook 同步。
func TestTelegramBotEditDeleteAndEditedWebhook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "TG Bot Mut", Slug: "tg-bot-mut", OwnerEmail: "owner@tgbotmut.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	var editCalls, deleteCalls []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		switch {
		case r.URL.Path == "/botbot-tok/getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"HelpBot","username":"help_bot"}}`))
		case r.URL.Path == "/botbot-tok/setWebhook":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case r.URL.Path == "/botbot-tok/sendMessage":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":701}}`))
		case r.URL.Path == "/botbot-tok/editMessageText":
			editCalls = append(editCalls, payload)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":701,"edit_date":1730000100}}`))
		case r.URL.Path == "/botbot-tok/deleteMessage":
			deleteCalls = append(deleteCalls, payload)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := NewClient(srv.Client(), srv.URL)
	created, err := NewCreate(env.DB, env.Crypt, client, "https://desk.example.com").Handle(ctx, subOwner, CreateBody{
		Name:     "HelpBot",
		BotToken: "bot-tok",
	})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := NewGetInstallation(env.DB, env.Crypt, "https://desk.example.com").Handle(ctx, subOwner, created.ID)
	if err != nil {
		t.Fatal(err)
	}

	conn := NewConnector(env.Crypt, env.Files, client)
	reg := channel.Registry{channel.Telegram: conn}
	down := conversation.Downstream{Roles: env.Roles, Registry: reg}
	recv := conversation.NewReceive(env.DB, reg, down)
	webhook := NewWebhook(env.DB, env.Crypt, recv, down)

	r := chi.NewRouter()
	r.Post("/webhooks/telegram/{channel}", webhook.ServeHTTP)

	postUpdate := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/telegram/"+created.ID, bytes.NewBufferString(body))
		req.Header.Set(SecretHeader, inst.WebhookSecret)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body.String())
		}
	}

	// 1. 收到客户原始消息 501，再收到 edited_message 501，验证本地时间线同步更新
	postUpdate(`{"update_id":1,"message":{"message_id":501,"chat":{"id":42001,"type":"private"},"from":{"id":42001,"first_name":"Liam"},"text":"旧问题"}}`)
	postUpdate(`{"update_id":2,"edited_message":{"message_id":501,"edit_date":1730000050,"chat":{"id":42001,"type":"private"},"from":{"id":42001,"first_name":"Liam"},"text":"改后的新问题"}}`)

	convs, err := conversation.NewList(env.DB).Handle(ctx, subOwner, &conversation.ListInput{})
	if err != nil || len(convs.Items) != 1 {
		t.Fatalf("应有 1 个会话：%+v err=%v", convs, err)
	}
	convID := convs.Items[0].ID
	tl, err := conversation.NewTimeline(env.DB).WithRegistry(reg).Handle(ctx, subOwner, convID, 0, 20)
	if err != nil || len(tl) != 1 || tl[0].Content.Text != "改后的新问题" || tl[0].Revision != 1 {
		t.Fatalf("edited_message 未同步更新：%v %+v", err, tl)
	}

	// 2. 坐席回复并投递，随后原地编辑和删除，验证 Bot API 收到 editMessageText 与 deleteMessage
	reply, err := conversation.NewReply(env.DB, down).Handle(ctx, subOwner, convID, conversation.ReplyBody{Text: "回复初稿"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conversation.NewDeliver(env.DB, reg, down).Job(ctx, conversation.Appended{
		TenantID: tn.ID, ConversationID: convID, ItemID: reply.ID, Seq: reply.Seq,
	}); err != nil {
		t.Fatal(err)
	}
	edited, err := conversation.NewEditMessage(env.DB, reg, down).Handle(ctx, subOwner, convID, reply.ID, conversation.EditMessageBody{Text: "回复定稿"})
	if err != nil || edited.Content.Text != "回复定稿" || len(editCalls) != 1 {
		t.Fatalf("Bot 原地编辑失败：edited=%+v calls=%+v err=%v", edited, editCalls, err)
	}
	if err := conversation.NewDeleteMessages(env.DB, reg, down).Handle(ctx, subOwner, convID, conversation.DeleteMessagesBody{
		ItemIDs: []string{reply.ID},
	}); err != nil || len(deleteCalls) != 1 {
		t.Fatalf("Bot 删除失败：calls=%+v err=%v", deleteCalls, err)
	}
}

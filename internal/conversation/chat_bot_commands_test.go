package conversation_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

type stubBotCommandsLoader struct {
	cmds  []conversation.ExternalBotCommand
	err   error
	calls int
}

func (s *stubBotCommandsLoader) ListGroupBotCommands(_ context.Context, _ *channel.Channel, _ *conversation.ChatMeta) ([]conversation.ExternalBotCommand, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.cmds, nil
}

func TestListChatBotCommands(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Alpha", Slug: "alpha-botcmd", OwnerEmail: "owner@alpha-botcmd.test", OwnerName: "Alice", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Beta", Slug: "beta-botcmd", OwnerEmail: "owner@beta-botcmd.test", OwnerName: "Bob", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	subAlpha := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(nil)}
	subNoPerm := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: nil}
	subBeta := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID, Permissions: auth.WithBase(nil)}
	sysAlpha := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.ID}

	ownerID := alpha.OwnerID
	ch := &channel.Channel{
		ID:            database.NewID(),
		TenantID:      alpha.ID,
		Kind:          channel.TelegramAccount,
		Audience:      channel.AudiencePartner,
		Name:          "Alice TG",
		Settings:      map[string]any{"status": "connected"},
		OwnerMemberID: &ownerID,
		Enabled:       true,
	}
	if _, err := env.DB.NewInsert().Model(ch).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	loader := &stubBotCommandsLoader{
		cmds: []conversation.ExternalBotCommand{
			{Command: "help", Description: "显示帮助", BotID: "tg:user:501", BotName: "Helper Bot", BotUsername: "helper_bot"},
			{Command: "order", Description: "查询订单", BotID: "tg:user:502", BotName: "Order Bot", BotUsername: "order_bot"},
		},
	}
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = channel.TestConnector{}
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, BotCommandsLoader: loader}
	receive := conversation.NewReceive(env.DB, reg, down)

	now := time.Now().UTC()
	groupRec, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      ch.ID,
		From:           "tg:user:901",
		FromName:       "Partner A",
		ExternalChatID: "tg:channel:4001",
		ExternalID:     "tg:channel:4001:1",
		IsGroup:        true,
		ChatTitle:      "Partner Ops",
		Text:           "hello group",
		CreatedAt:      &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	directRec, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      ch.ID,
		From:           "tg:user:902",
		FromName:       "Partner B",
		ExternalChatID: "tg:user:902",
		ExternalID:     "tg:user:902:1",
		IsGroup:        false,
		Text:           "hello direct",
		CreatedAt:      &now,
	})
	if err != nil {
		t.Fatal(err)
	}

	act := conversation.NewListChatBotCommands(env.DB, down)

	// 1. 外部群聊正常返回机器人命令列表
	items, err := act.Handle(ctx, subAlpha, groupRec.ConversationID)
	if err != nil {
		t.Fatalf("读取外部群机器人命令失败：%v", err)
	}
	if len(items) != 2 || items[0].Command != "help" || items[1].BotUsername != "order_bot" {
		t.Fatalf("返回结果异常：%+v", items)
	}
	if loader.calls != 1 {
		t.Fatalf("预期调用 loader 1 次，实际 %d", loader.calls)
	}

	// 2. 外部单聊返回空列表，不触发 loader
	directItems, err := act.Handle(ctx, subAlpha, directRec.ConversationID)
	if err != nil || len(directItems) != 0 || loader.calls != 1 {
		t.Fatalf("单聊应返回空列表且不调用 loader：items=%+v calls=%d err=%v", directItems, loader.calls, err)
	}

	// 3. 权限不足返回 ErrForbidden
	if _, err := act.Handle(ctx, subNoPerm, groupRec.ConversationID); !errors.Is(err, conversation.ErrForbidden) {
		t.Fatalf("无权限成员应返回 ErrForbidden，实际 %v", err)
	}

	// 4. 其他工作区成员访问不到
	if _, err := act.Handle(ctx, subBeta, groupRec.ConversationID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区成员应返回 ErrNotFound，实际 %v", err)
	}

	// 5. HTTP 入口校验：GET /t/{slug}/api/chats/{id}/bot-commands
	router := chi.NewRouter()
	router.Route("/t/{slug}/api", func(r chi.Router) {
		r.Use(tenant.Middleware(env.DB))
		api := rest.New(r, rest.Options{
			BasePath: "/t/{slug}/api",
			Title:    "Test",
			Version:  "1.0.0",
			Accounts: identity.Accounts{member.Type: nil},
		})
		require := func(perms ...auth.Permission) func(*huma.Operation) {
			names := make([]string, len(perms))
			for i, p := range perms {
				names[i] = string(p)
			}
			return rest.RequireToken(api, func(_ context.Context, tok string) (identity.Subject, error) {
				if tok == "alpha-tok" {
					return subAlpha, nil
				}
				return identity.Subject{}, identity.ErrUnauthenticated.New()
			}, names...)
		}
		conversation.RegisterRoutes(api, require, env.DB, reg, down)
	})

	req := httptest.NewRequest(http.MethodGet, "/t/"+alpha.Slug+"/api/chats/"+groupRec.ConversationID+"/bot-commands", nil)
	req.Header.Set("Authorization", "Bearer alpha-tok")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP 状态码应为 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var got []conversation.ExternalBotCommand
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 2 {
		t.Fatalf("HTTP 响应解析异常：len=%d err=%v body=%s", len(got), err, rec.Body.String())
	}

	unauthReq := httptest.NewRequest(http.MethodGet, "/t/"+alpha.Slug+"/api/chats/"+groupRec.ConversationID+"/bot-commands", nil)
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("未携带令牌应返回 401，实际 %d", unauthRec.Code)
	}
}

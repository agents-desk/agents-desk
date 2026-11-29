package conversation_test

import (
	"errors"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

func TestChatBackfillTimelineBeforeAndAutoTranslate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Alpha", Slug: "alpha-hist", OwnerEmail: "owner@alpha-hist.test", OwnerName: "Alice", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Beta", Slug: "beta-hist", OwnerEmail: "owner@beta-hist.test", OwnerName: "Bob", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	subAlpha := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(nil)}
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

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = channel.TestConnector{}
	down := conversation.Downstream{Hub: hub, Roles: env.Roles}
	receive := conversation.NewReceive(env.DB, reg, down)

	now := time.Now().UTC()
	// 1. 收到一条实时消息（正序号 seq=1）
	live, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      ch.ID,
		From:           "tg:user:7001",
		FromName:       "Partner X",
		ExternalChatID: "tg:user:7001",
		ExternalID:     "tg:user:7001:100",
		Text:           "Live latest message",
		CreatedAt:      &now,
	})
	if err != nil || live.Item.Seq != 1 {
		t.Fatalf("实时消息写入异常：%+v err=%v", live, err)
	}

	// 2. 按时间倒序回填两条更早的历史消息（先回填 99，再回填 98）-> 应落为非正递增序号且不推进 last_seq
	t99 := now.Add(-10 * time.Minute)
	t98 := now.Add(-20 * time.Minute)
	if _, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      ch.ID,
		From:           "tg:user:7001",
		FromName:       "Partner X",
		ExternalChatID: "tg:user:7001",
		ExternalID:     "tg:user:7001:99",
		Text:           "History 99",
		CreatedAt:      &t99,
		Backfill:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      ch.ID,
		From:           "tg:user:7001",
		FromName:       "Partner X",
		ExternalChatID: "tg:user:7001",
		ExternalID:     "tg:user:7001:98",
		Text:           "History 98",
		CreatedAt:      &t98,
		Backfill:       true,
	}); err != nil {
		t.Fatal(err)
	}

	tl := conversation.NewTimeline(env.DB)
	allItems, err := tl.Handle(ctx, subAlpha, live.ConversationID, 0, 50)
	if err != nil || len(allItems) != 3 {
		t.Fatalf("时间线应包含 3 条消息：len=%d err=%v", len(allItems), err)
	}
	if allItems[0].Content.Text != "History 98" || allItems[1].Content.Text != "History 99" || allItems[2].Content.Text != "Live latest message" {
		t.Fatalf("回填后顺序异常：%q -> %q -> %q", allItems[0].Content.Text, allItems[1].Content.Text, allItems[2].Content.Text)
	}
	if !(allItems[0].Seq < allItems[1].Seq && allItems[1].Seq <= 0 && allItems[2].Seq == 1) {
		t.Fatalf("回填消息应为非正递增序号，实时消息为正序号：%d, %d, %d", allItems[0].Seq, allItems[1].Seq, allItems[2].Seq)
	}

	// 3. 测试 HandleBefore 按序号向上分页（包括负序号）及非法 before 校验
	older, err := tl.HandleBefore(ctx, subAlpha, live.ConversationID, allItems[2].Seq, 1)
	if err != nil || len(older) != 1 || older[0].Content.Text != "History 99" {
		t.Fatalf("HandleBefore(1, limit=1) 应返回 History 99：%+v err=%v", older, err)
	}
	oldest, err := tl.HandleBefore(ctx, subAlpha, live.ConversationID, older[0].Seq, 10)
	if err != nil || len(oldest) != 1 || oldest[0].Content.Text != "History 98" {
		t.Fatalf("HandleBefore(%d, limit=10) 应返回 History 98：%+v err=%v", older[0].Seq, oldest, err)
	}
	if _, err := tl.HTTP(ctx, &conversation.TimelineInput{ID: live.ConversationID, Before: "not-a-number"}); !errors.Is(err, conversation.ErrInvalidBefore) {
		t.Fatalf("非法 before 参数应返回 ErrInvalidBefore，实际 %v", err)
	}

	// 4. 测试单会话自动翻译开关：默认关闭 -> 开启 -> 跨工作区隔离
	toggle := conversation.NewSetChatAutoTranslate(env.DB, down)
	enabledDTO, err := toggle.Handle(ctx, subAlpha, live.ConversationID, true)
	if err != nil || !enabledDTO.AutoTranslate {
		t.Fatalf("开启会话自动翻译失败：%+v err=%v", enabledDTO, err)
	}
	disabledDTO, err := toggle.Handle(ctx, subAlpha, live.ConversationID, false)
	if err != nil || disabledDTO.AutoTranslate {
		t.Fatalf("关闭会话自动翻译失败：%+v err=%v", disabledDTO, err)
	}
	if _, err := toggle.Handle(ctx, subBeta, live.ConversationID, true); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区成员不应修改其他工作区聊天自动翻译开关：%v", err)
	}
}

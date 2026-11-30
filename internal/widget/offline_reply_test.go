package widget

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/ratelimit"

	"agents-desk/internal/apptest"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/emails"
	"agents-desk/internal/platformsettings"
)

func TestOfflineReplyNotifier(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	f := setup(t, env, "alpha")

	// 配置平台发信服务与常规设置
	general := platformsettings.NewGeneralGroup(env.DB)
	if err := general.Save(ctx, platformsettings.General{
		SiteName:        "Acme Support",
		DefaultLanguage: platformsettings.LangZhCN,
	}); err != nil {
		t.Fatal(err)
	}
	mailGroup := platformsettings.NewMailGroup(env.DB, env.Crypt)
	if err := mailGroup.Save(ctx, platformsettings.Mail{
		FromName:  "Acme",
		FromEmail: "support@acme.com",
		APIKey:    "re_test_key",
	}); err != nil {
		t.Fatal(err)
	}
	mailer := platformsettings.NewDynamicMailer(mailGroup)
	tpls, err := emails.NewTemplates()
	if err != nil {
		t.Fatal(err)
	}

	// 建立带邮箱的访客会话并由坐席发出一条回复
	_, contactSub := f.session(t, SessionBody{Name: "Alice", Email: "alice@example.com"})
	reg := channel.DefaultRegistry()
	reg[channel.Widget] = NewConnector(nil)
	down := conversation.Downstream{}
	sent, err := NewSendMessage(env.DB, conversation.NewReceive(env.DB, reg, down)).Handle(f.in(t, f.widget.ID), contactSub, MessageBody{
		Text: "Need help with my order",
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conversation.NewReply(env.DB, down).Handle(ctx, f.agent, sent.ConversationID, conversation.ReplyBody{
		Text: "We have checked your order and issued a refund.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 第一次触发应入队 1 封 mail.send 邮件，第二次在冷却窗口内被限流跳过
	notify := NewOfflineReplyNotifier(OfflineReplyDeps{
		Mailer:    mailer,
		Templates: tpls,
		General:   general,
		Limiter:   ratelimit.NewMemory(ratelimit.Config{Rate: 1, Interval: 15 * time.Minute, Burst: 1}),
		PublicURL: "https://desk.acme.com",
	})
	for range 2 {
		if err := database.RunInTx(ctx, env.DB, nil, func(ctx context.Context, tx database.Tx) error {
			return notify(ctx, tx, f.system.Tenant, sent.ConversationID, reply.ID)
		}); err != nil {
			t.Fatal(err)
		}
	}

	var payloads [][]byte
	if err := env.DB.NewRaw(`SELECT payload FROM queue_outbox WHERE topic = ?`, string(emails.SendTopic)).Scan(ctx, &payloads); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 1 {
		t.Fatalf("冷却期内应只入队 1 封离线提醒邮件，got %d", len(payloads))
	}
	body := string(payloads[0])
	if !strings.Contains(body, "alice@example.com") || !strings.Contains(body, "https://desk.acme.com/widget/?channel="+f.widget.ID) {
		t.Fatalf("邮件载荷缺少收件人或返回链接：%s", body)
	}
}

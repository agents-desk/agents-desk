package emails_test

import (
	"context"
	"strings"
	"testing"

	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/mail"

	"agents-desk/internal/emails"
)

type captureMailer struct {
	sent []mail.Message
}

func (m *captureMailer) Send(_ context.Context, msg mail.Message) error {
	m.sent = append(m.sent, msg)
	return nil
}

func TestNewResetCodeSender(t *testing.T) {
	t.Parallel()
	tpls, err := emails.NewTemplates()
	if err != nil {
		t.Fatal(err)
	}
	mailer := &captureMailer{}
	send := emails.NewResetCodeSender(tpls, mailer, func(context.Context) (string, string, error) {
		return "Acme Desk", "zh-CN", nil
	})

	// 非邮箱标识跳过发送
	if err := send(context.Background(), login.Code{To: login.Identifier{Kind: "phone", Value: "+123456"}, Code: "123456"}); err != nil {
		t.Fatal(err)
	}
	if len(mailer.sent) != 0 {
		t.Fatalf("非邮箱不应发信，got %d", len(mailer.sent))
	}

	// 邮箱标识正常渲染并发送验证码
	if err := send(context.Background(), login.Code{To: login.Email("alice@example.com"), Code: "654321"}); err != nil {
		t.Fatal(err)
	}
	if len(mailer.sent) != 1 {
		t.Fatalf("应发送 1 封邮件，got %d", len(mailer.sent))
	}
	msg := mailer.sent[0]
	if len(msg.To) != 1 || msg.To[0].Email != "alice@example.com" {
		t.Fatalf("收件人不对：%+v", msg.To)
	}
	if !strings.Contains(msg.Text, "654321") || !strings.Contains(msg.HTML, "Acme Desk") {
		t.Fatalf("邮件内容未包含验证码或站点名：text=%q html=%q", msg.Text, msg.HTML)
	}
}

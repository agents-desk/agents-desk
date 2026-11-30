package emails

import (
	"context"

	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/mail"
)

// ResetSiteInfo 返回渲染密码重置邮件所需的站点名称和默认语言。
type ResetSiteInfo func(ctx context.Context) (siteName, defaultLang string, err error)

// NewResetCodeSender 生成用于 login.Realm 的密码重置验证码邮件发送回调。
func NewResetCodeSender(templates *mail.Templates, mailer mail.Mailer, site ResetSiteInfo) func(context.Context, login.Code) error {
	return func(ctx context.Context, c login.Code) error {
		if c.To.Kind != login.KindEmail {
			return nil
		}
		siteName, defaultLang, err := site(ctx)
		if err != nil {
			return err
		}
		renderCtx := EnsureLocale(ctx, defaultLang)
		msg, err := templates.Render(renderCtx, "code_reset", map[string]any{
			"SiteName":       siteName,
			"Code":           c.Code,
			"ExpiresMinutes": 15,
		})
		if err != nil {
			return err
		}
		msg.To = []mail.Address{{Email: c.To.Value}}
		return mailer.Send(ctx, msg)
	}
}

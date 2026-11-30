package widget

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/mail"
	"github.com/go-tenon/tenon/v2/ratelimit"
	"github.com/go-tenon/tenon/v2/settings"

	"agents-desk/internal/channel"
	"agents-desk/internal/emails"
	"agents-desk/internal/lang"
	"agents-desk/internal/platformsettings"
)

// OfflineReplyDeps 是离线访客回复邮件提醒所需的依赖。
type OfflineReplyDeps struct {
	Mailer    *platformsettings.DynamicMailer           // 动态邮件发送器，用于检查平台是否已配置发信服务
	Templates *mail.Templates                           // 嵌入的双语邮件模板
	General   *settings.Group[platformsettings.General] // 平台常规设置，提供站点名称
	Limiter   ratelimit.Limiter                         // 按会话粒度的冷却限流器，为空时不限流
	PublicURL string                                    // 应用对外访问地址，用于拼接返回聊天页链接
}

// NewOfflineReplyNotifier 返回离线访客回复邮件提醒回调：客服向网页聊天插件或商务链接客户成功发出回复后，
// 检查联系人邮箱与冷却限流条件，并在同一事务中异步发布邮件发送任务。
func NewOfflineReplyNotifier(deps OfflineReplyDeps) func(ctx context.Context, tx database.Tx, tenantID, conversationID, itemID string) error {
	return func(ctx context.Context, tx database.Tx, tenantID, conversationID, itemID string) error {
		configured, err := deps.Mailer.Configured(ctx)
		if err != nil || !configured {
			return err
		}
		var row struct {
			ChannelKind  channel.Kind `bun:"channel_kind"`
			ChannelID    string       `bun:"channel_id"`
			ChannelName  string       `bun:"channel_name"`
			ContactID    string       `bun:"contact_id"`
			ContactEmail string       `bun:"contact_email"`
			ContactName  string       `bun:"contact_name"`
			ContactLang  string       `bun:"contact_lang"`
			Preview      string       `bun:"preview"`
		}
		err = tx.NewRaw(`SELECT ch.kind AS channel_kind, ch.id AS channel_id, ch.name AS channel_name,
				ct.id AS contact_id, ct.email AS contact_email, ct.name AS contact_name, ct.language AS contact_lang,
				ti.content->>'text' AS preview
			FROM timeline_items ti
			JOIN conversations c ON c.id = ti.conversation_id AND c.tenant_id = ti.tenant_id
			JOIN channels ch ON ch.id = ti.channel_id AND ch.tenant_id = ti.tenant_id
			JOIN contacts ct ON ct.id = c.contact_id AND ct.tenant_id = c.tenant_id
			WHERE ti.id = ? AND ti.tenant_id = ? AND ti.conversation_id = ?`,
			itemID, tenantID, conversationID).Scan(ctx, &row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.ChannelKind != channel.Widget && row.ChannelKind != channel.BusinessLink {
			return nil
		}
		emailAddr := strings.TrimSpace(row.ContactEmail)
		if emailAddr == "" {
			return nil
		}
		if deps.Limiter != nil {
			if err := deps.Limiter.Allow(ctx, "offline_reply:"+conversationID); err != nil {
				if errors.Is(err, ratelimit.ErrExceeded) {
					return nil
				}
				return err
			}
		}
		gen, err := deps.General.Get(ctx)
		if err != nil {
			return err
		}
		targetLocale := lang.MatchUI(row.ContactLang)
		renderCtx := emails.WithLocale(ctx, targetLocale)
		returnURL := ""
		if base := strings.TrimRight(strings.TrimSpace(deps.PublicURL), "/"); base != "" {
			returnURL = base + "/widget/?channel=" + row.ChannelID
		}
		preview := strings.TrimSpace(row.Preview)
		if r := []rune(preview); len(r) > 200 {
			preview = string(r[:200]) + "…"
		}
		msg, err := deps.Templates.Render(renderCtx, "offline_reply", map[string]any{
			"SiteName":    gen.SiteName,
			"ChannelName": row.ChannelName,
			"ContactName": row.ContactName,
			"Preview":     preview,
			"ReturnURL":   returnURL,
		})
		if err != nil {
			return err
		}
		msg.To = []mail.Address{{Name: row.ContactName, Email: emailAddr}}
		return emails.SendTopic.Publish(ctx, tx, msg)
	}
}

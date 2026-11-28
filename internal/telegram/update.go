package telegram

import (
	"context"
	"log/slog"
	"maps"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
)

// UpdateBody 是修改 Telegram 机器人渠道的请求体；BotToken 留空表示保持原有 Token 不变。
type UpdateBody struct {
	Name           string           `json:"name" minLength:"1" maxLength:"60"`
	Audience       channel.Audience `json:"audience,omitempty" doc:"服务对象类型：customer（外部客户）、partner（商务）或 internal（内部员工）"`
	TeamID         *string          `json:"team_id,omitempty" format:"uuid" doc:"新会话进入的团队收件箱；不填时进入未指派"`
	BotToken       string           `json:"bot_token,omitempty" maxLength:"256" format:"password" doc:"新的 Bot Token；留空则保持原 Token 不变"`
	GatewayManaged bool             `json:"gateway_managed" doc:"开启后由外部业务网关转发 Webhook，系统不自动调用 setWebhook"`
	EnableGroups   *bool            `json:"enable_groups,omitempty" doc:"是否接收群内 @ 机器人与命令消息"`
	Enabled        bool             `json:"enabled" doc:"停用后不再接收或发送消息"`
}

// UpdateInput 是修改 Telegram 渠道的 HTTP 请求。
type UpdateInput struct {
	ID   string `path:"id" format:"uuid"`
	Body UpdateBody
}

// Update 修改当前工作区中的一个 Telegram 机器人渠道，并在直连模式下同步 Telegram Webhook 状态。
type Update struct {
	db        *bun.DB
	crypt     *crypt.Crypt
	client    *Client
	publicURL string
}

// NewUpdate 返回修改 Telegram 渠道的动作。
func NewUpdate(db *bun.DB, c *crypt.Crypt, client *Client, publicURL string) *Update {
	if client == nil {
		client = NewClient(nil)
	}
	return &Update{db: db, crypt: c, client: client, publicURL: publicURL}
}

// Handle 修改 sub 所在工作区中的 Telegram 渠道 id 并记录操作日志。
// 若提供了新 BotToken 会先经 getMe 校验；直连模式下先同步调用 setWebhook 或 deleteWebhook 成功后再提交数据库更新，确保状态一致。
func (a *Update) Handle(ctx context.Context, sub identity.Subject, id string, b UpdateBody) (*TelegramDTO, error) {
	newToken := strings.TrimSpace(b.BotToken)
	var newBot BotInfo
	if newToken != "" {
		var err error
		if newBot, err = a.client.GetMe(ctx, newToken); err != nil {
			return nil, err
		}
	}

	cur, err := find(ctx, a.db, sub.Tenant, id, false)
	if err != nil {
		return nil, err
	}
	if !sameTeam(cur.TeamID, b.TeamID) {
		if err := checkTeam(ctx, a.db, sub.Tenant, b.TeamID); err != nil {
			return nil, err
		}
	}
	curSettings, err := settingsOf(cur)
	if err != nil {
		return nil, err
	}
	enabledChanged := cur.Enabled != b.Enabled
	modeChanged := curSettings.GatewayManaged != b.GatewayManaged
	if !b.GatewayManaged && (enabledChanged || modeChanged || newToken != "") {
		syncToken := newToken
		if syncToken == "" {
			syncToken, err = a.crypt.Decrypt(curSettings.BotToken)
			if err != nil {
				return nil, errors.Wrap(err, "decrypt telegram bot token")
			}
		}
		if b.Enabled {
			syncSecret, err := a.crypt.Decrypt(curSettings.WebhookSecret)
			if err != nil {
				return nil, errors.Wrap(err, "decrypt telegram webhook secret")
			}
			if err := a.client.SetWebhook(ctx, syncToken, webhookURL(a.publicURL, id), syncSecret); err != nil {
				slog.WarnContext(ctx, "telegram setWebhook failed on update", "channel_id", id, "error", err)
				return nil, err
			}
		} else if err := a.client.DeleteWebhook(ctx, syncToken); err != nil {
			slog.WarnContext(ctx, "telegram deleteWebhook failed on disable", "channel_id", id, "error", err)
			return nil, err
		}
	}

	err = database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		ch, err := find(ctx, tx, sub.Tenant, id, true)
		if err != nil {
			return err
		}
		if !sameTeam(ch.TeamID, b.TeamID) {
			if err := checkTeam(ctx, tx, sub.Tenant, b.TeamID); err != nil {
				return err
			}
		}
		s, err := settingsOf(ch)
		if err != nil {
			return err
		}
		targetAudience := normalizeBotAudience(b.Audience, ch.EffectiveAudience())
		var changed []string
		if ch.Name != b.Name {
			changed = append(changed, "name")
		}
		if ch.EffectiveAudience() != targetAudience {
			changed = append(changed, "audience")
		}
		if !sameTeam(ch.TeamID, b.TeamID) {
			changed = append(changed, "team_id")
		}
		if ch.Enabled != b.Enabled {
			changed = append(changed, "enabled")
		}
		if s.GatewayManaged != b.GatewayManaged || (b.EnableGroups != nil && s.GroupsEnabled() != *b.EnableGroups) || newToken != "" {
			changed = append(changed, "settings")
		}
		if len(changed) == 0 {
			return nil
		}
		if newToken != "" {
			s.BotID = newBot.ID
			s.BotToken = a.crypt.Encrypt(newToken)
			s.BotUsername = newBot.Username
		}
		s.GatewayManaged = b.GatewayManaged
		if b.EnableGroups != nil {
			eg := *b.EnableGroups
			s.EnableGroups = &eg
		}
		settings, err := s.toMap()
		if err != nil {
			return err
		}
		maps.Copy(ch.Settings, settings)
		ch.Name, ch.Audience, ch.TeamID, ch.Enabled = b.Name, targetAudience, b.TeamID, b.Enabled
		if _, err := tx.NewUpdate().Model(ch).Column("name", "audience", "team_id", "enabled", "settings", "updated_at").WherePK().Exec(ctx); err != nil {
			return errors.Wrap(err, "update telegram channel")
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: "channel.updated", TargetType: "channel", TargetID: id, Properties: map[string]any{"changed": changed},
		})
	})
	if err != nil {
		return nil, err
	}
	return NewGet(a.db).Handle(ctx, sub, id)
}

// HTTP 处理 PUT /t/{slug}/api/telegrams/{id}。
func (a *Update) HTTP(ctx context.Context, in *UpdateInput) (*TelegramOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := a.Handle(ctx, sub, in.ID, in.Body)
	if err != nil {
		return nil, err
	}
	return &TelegramOutput{Body: *dto}, nil
}

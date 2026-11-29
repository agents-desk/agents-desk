package conversation

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

// ExternalBotCommand 表示外部群聊（如 Telegram 个人号群聊）中一个可用的机器人斜杠命令。
type ExternalBotCommand struct {
	Command     string `json:"command" doc:"不含前导斜杠的命令名，例如 start、help"`
	Description string `json:"description" doc:"命令功能说明"`
	BotID       string `json:"bot_id" doc:"所属机器人的外部标识"`
	BotName     string `json:"bot_name" doc:"所属机器人的显示名称"`
	BotUsername string `json:"bot_username,omitempty" doc:"所属机器人的 @username（不含 @），多机器人群补全时拼接为 /cmd@username"`
}

// ExternalBotCommandsLoader 由支持读取群内机器人命令列表的渠道连接器（如 Telegram 个人号）实现。
type ExternalBotCommandsLoader interface {
	ListGroupBotCommands(ctx context.Context, ch *channel.Channel, chat *ChatMeta) ([]ExternalBotCommand, error)
}

// ListChatBotCommandsInput 是读取外部群聊机器人命令列表的 HTTP 请求。
type ListChatBotCommandsInput struct {
	ID string `path:"id" format:"uuid"`
}

// ListChatBotCommandsOutput 是外部群聊机器人命令列表的 HTTP 响应。
type ListChatBotCommandsOutput struct {
	Body []ExternalBotCommand
}

// ListChatBotCommands 读取外部群聊中当前可用的机器人斜杠命令列表，供前端输入框 / 命令补全菜单使用。
type ListChatBotCommands struct {
	db   *bun.DB
	down Downstream
}

// NewListChatBotCommands 返回读取外部群聊机器人命令列表的动作。
func NewListChatBotCommands(db *bun.DB, down Downstream) *ListChatBotCommands {
	return &ListChatBotCommands{db: db, down: down}
}

// Handle 校验成员 sub 可见聊天 id，并向底层渠道连接器拉取该外部群聊中可用的机器人命令列表。
// 非外部群聊、未启用渠道或未装配命令加载器时返回空列表。
func (a *ListChatBotCommands) Handle(ctx context.Context, sub identity.Subject, id string) ([]ExternalBotCommand, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	_, cm, err := findVisibleChat(ctx, a.db, sub, id, false)
	if err != nil {
		return nil, err
	}
	if cm.Scope != ChatExternal || cm.Mode != ChatGroup || cm.ChannelID == nil || *cm.ChannelID == "" {
		return []ExternalBotCommand{}, nil
	}
	if a.down.BotCommandsLoader == nil {
		return []ExternalBotCommand{}, nil
	}
	ch, err := channel.Find(ctx, a.db, sub.Tenant, *cm.ChannelID)
	if err != nil {
		return nil, err
	}
	if !ch.Enabled {
		return []ExternalBotCommand{}, nil
	}
	cmds, err := a.down.BotCommandsLoader.ListGroupBotCommands(ctx, ch, cm)
	if err != nil {
		return nil, err
	}
	if cmds == nil {
		return []ExternalBotCommand{}, nil
	}
	return cmds, nil
}

// HTTP 处理 GET /t/{slug}/api/chats/{id}/bot-commands。
func (a *ListChatBotCommands) HTTP(ctx context.Context, in *ListChatBotCommandsInput) (*ListChatBotCommandsOutput, error) {
	sub, _ := identity.FromContext(ctx)
	items, err := a.Handle(ctx, sub, in.ID)
	if err != nil {
		return nil, err
	}
	return &ListChatBotCommandsOutput{Body: items}, nil
}

package telegram

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/filesystem"

	"agents-desk/internal/channel"
)

const (
	// maxCaptionRunes 是 Telegram 媒体消息 caption 的最大 UTF-16 单元数。
	maxCaptionRunes = 1024
	// maxMessageRunes 是 Telegram 单条文本消息的最大 UTF-16 单元数。
	maxMessageRunes = 4096
)

// Connector 是 Telegram 机器人私聊渠道的连接器：把坐席或系统的回复经 Telegram Bot API 发给对方，
// 并实现 channel.MediaFetcher 供会话层异步或按需流式拉取 Telegram 媒体。
type Connector struct {
	crypt  *crypt.Crypt
	files  *filesystem.Service
	client *Client
}

var (
	_ channel.MediaFetcher   = Connector{}
	_ channel.MessageMutator = Connector{}
)

// NewConnector 返回 Telegram 渠道的连接器；crypt 解密 Bot Token，files 读取消息附带的媒体流，client 调用 Bot API。
func NewConnector(c *crypt.Crypt, files *filesystem.Service, client *Client) Connector {
	if client == nil {
		client = NewClient(nil)
	}
	return Connector{crypt: c, files: files, client: client}
}

// Capabilities 返回 Telegram 机器人的能力：Webhook 传输，支持 1:1 私聊、群内 @ 机器人、引用回复、@ 发言人、原地编辑与删除消息。
func (Connector) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		Transport:       channel.TransportWebhook,
		MessageTypes:    []string{"text", "image", "video", "audio", "file"},
		SupportsDirect:  true,
		SupportsGroup:   true,
		SupportsMention: true,
		SupportsReplyTo: true,
		SupportsEdit:    true,
		SupportsDelete:  true,
		ReadReceipts:    false,
	}
}

// FetchMedia 实现 channel.MediaFetcher：按 Telegram file_id 解密渠道 Bot Token 后流式拉取媒体正文。
func (c Connector) FetchMedia(ctx context.Context, ch *channel.Channel, ref string, maxBytes int64) (*channel.FetchedMedia, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, channel.ErrMediaUnavailable.New()
	}
	s, err := settingsOf(ch)
	if err != nil {
		return nil, err
	}
	botToken, err := c.crypt.Decrypt(s.BotToken)
	if err != nil {
		return nil, errors.Wrap(err, "decrypt telegram bot token")
	}
	return c.client.OpenFile(ctx, botToken, ref, maxBytes)
}

// Send 把时间线中的回复 m 发给 Telegram 用户或群聊（m.ExternalTo 为 chat_id），支持引用回复与群内 @ 提及，
// 返回主外部编号与全部拆片/附件消息引用并报告已送达。
func (c Connector) Send(ctx context.Context, m channel.Outgoing) (channel.SendResult, error) {
	chatID := strings.TrimSpace(m.Target.ExternalTo)
	if chatID == "" {
		chatID = strings.TrimSpace(m.ExternalTo)
	}
	if chatID == "" {
		return channel.SendResult{}, errors.New("telegram: empty recipient chat id")
	}
	s, err := settingsOf(m.Channel)
	if err != nil {
		return channel.SendResult{}, err
	}
	botToken, err := c.crypt.Decrypt(s.BotToken)
	if err != nil {
		return channel.SendResult{}, errors.Wrap(err, "decrypt telegram bot token")
	}
	outText, parseMode := formatTelegramText(m.Text, m.Mentions)
	visText := visibleTelegramText(m.Text, m.Mentions)
	sendOpt := SendOptions{
		ReplyToMessageID: parseTelegramReplyID(m.ReplyToExternalID),
		ParseMode:        parseMode,
	}
	var sentIDs []int64
	if len(m.Attachments) == 0 {
		ids, err := c.sendTextParts(ctx, botToken, chatID, m.Text, m.Mentions, outText, visText, sendOpt)
		if err != nil {
			return channel.SendResult{}, err
		}
		sentIDs = append(sentIDs, ids...)
	} else {
		if c.files == nil {
			return channel.SendResult{}, errors.New("telegram: filesystem service is required to send attachments")
		}
		// 可见文字超过 Telegram caption 上限时先分片单独发送文字消息，再逐个发送附件
		caption := outText
		captionParseMode := parseMode
		if visText != "" && utf16Len(visText) > maxCaptionRunes {
			ids, err := c.sendTextParts(ctx, botToken, chatID, m.Text, m.Mentions, outText, visText, sendOpt)
			if err != nil {
				return channel.SendResult{}, err
			}
			sentIDs = append(sentIDs, ids...)
			caption = ""
			captionParseMode = ""
			sendOpt.ReplyToMessageID = 0
		}
		for i, att := range m.Attachments {
			fileUUID, err := uuid.Parse(att.FileID)
			if err != nil {
				return channel.SendResult{}, errors.Wrap(err, "parse attachment file id")
			}
			rc, _, err := c.files.Open(ctx, fileUUID)
			if err != nil {
				return channel.SendResult{}, errors.Wrap(err, "open attachment file")
			}
			attCaption := ""
			attOpt := SendOptions{}
			if i == 0 {
				attCaption = caption
				attOpt = SendOptions{ReplyToMessageID: sendOpt.ReplyToMessageID, ParseMode: captionParseMode}
			}
			durSec := att.DurationMs / 1000
			var msgID int64
			switch att.Kind {
			case "image":
				msgID, err = c.client.SendPhoto(ctx, botToken, chatID, att.Filename, rc, attCaption, attOpt)
			case "video":
				msgID, err = c.client.SendVideo(ctx, botToken, chatID, att.Filename, rc, attCaption, durSec, att.Width, att.Height, attOpt)
			case "audio":
				if att.IsVoice && strings.HasPrefix(strings.ToLower(att.ContentType), "audio/ogg") {
					msgID, err = c.client.SendVoice(ctx, botToken, chatID, att.Filename, rc, attCaption, durSec, attOpt)
				} else {
					msgID, err = c.client.SendAudio(ctx, botToken, chatID, att.Filename, rc, attCaption, durSec, attOpt)
				}
			default:
				msgID, err = c.client.SendDocument(ctx, botToken, chatID, att.Filename, rc, attCaption, attOpt)
			}
			_ = rc.Close()
			if err != nil {
				return channel.SendResult{}, err
			}
			sentIDs = append(sentIDs, msgID)
		}
	}
	refs := make([]channel.ExternalRef, 0, len(sentIDs))
	for i, id := range sentIDs {
		if id > 0 {
			refs = append(refs, channel.ExternalRef{
				ScopeKey:  chatID,
				MessageID: strconv.FormatInt(id, 10),
				Seq:       i,
			})
		}
	}
	primaryID := int64(0)
	if len(sentIDs) > 0 {
		primaryID = sentIDs[0]
	}
	return channel.SendResult{
		ExternalID: fmt.Sprintf("%s:%d", chatID, primaryID),
		Refs:       refs,
		Delivered:  true,
	}, nil
}

// EditMessage 实现 channel.MessageMutator：经 Telegram Bot API 原地修改文本或媒体说明文字。
func (c Connector) EditMessage(ctx context.Context, req channel.EditMessageRequest) (time.Time, error) {
	chatID := strings.TrimSpace(req.ScopeKey)
	if chatID == "" {
		chatID = strings.TrimSpace(req.Target.ExternalTo)
	}
	msgID, err := strconv.ParseInt(strings.TrimSpace(req.ExternalMsgID), 10, 64)
	if err != nil || msgID <= 0 || chatID == "" {
		return time.Time{}, errors.New("telegram: invalid edit target message id")
	}
	s, err := settingsOf(req.Channel)
	if err != nil {
		return time.Time{}, err
	}
	botToken, err := c.crypt.Decrypt(s.BotToken)
	if err != nil {
		return time.Time{}, errors.Wrap(err, "decrypt telegram bot token")
	}
	outText, parseMode := formatTelegramText(req.Text, req.Mentions)
	if req.HasMedia {
		return c.client.EditMessageCaption(ctx, botToken, chatID, msgID, outText, parseMode)
	}
	return c.client.EditMessageText(ctx, botToken, chatID, msgID, outText, parseMode)
}

// DeleteMessages 实现 channel.MessageMutator：经 Telegram Bot API 批量删除消息。
func (c Connector) DeleteMessages(ctx context.Context, req channel.DeleteMessagesRequest) error {
	chatID := strings.TrimSpace(req.ScopeKey)
	if chatID == "" {
		chatID = strings.TrimSpace(req.Target.ExternalTo)
	}
	if chatID == "" {
		return errors.New("telegram: empty chat id for delete")
	}
	ids := make([]int64, 0, len(req.ExternalMsgIDs))
	for _, raw := range req.ExternalMsgIDs {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	s, err := settingsOf(req.Channel)
	if err != nil {
		return err
	}
	botToken, err := c.crypt.Decrypt(s.BotToken)
	if err != nil {
		return errors.Wrap(err, "decrypt telegram bot token")
	}
	return c.client.DeleteMessages(ctx, botToken, chatID, ids)
}

// parseTelegramReplyID 从 "<chat_id>:<msg_id>" 或纯数字 "<msg_id>" 中解析 Telegram message_id。
func parseTelegramReplyID(extID string) int64 {
	extID = strings.TrimSpace(extID)
	if extID == "" {
		return 0
	}
	if _, rawID, ok := strings.Cut(extID, ":"); ok {
		extID = rawID
	}
	id, err := strconv.ParseInt(extID, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// formatTelegramText 在携带外部 @ 提及列表时生成 Telegram HTML 文本（tg://user?id=... 触发真实群提醒），否则保持纯文本。
func formatTelegramText(text string, mentions []channel.ExternalMention) (string, string) {
	if len(mentions) == 0 {
		return text, ""
	}
	var parts []string
	for _, m := range mentions {
		extID := strings.TrimSpace(m.ExternalID)
		if extID == "" {
			continue
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = extID
		}
		if _, err := strconv.ParseInt(extID, 10, 64); err == nil {
			parts = append(parts, fmt.Sprintf(`<a href="tg://user?id=%s">@%s</a>`, html.EscapeString(extID), html.EscapeString(name)))
		} else {
			parts = append(parts, "@"+html.EscapeString(name))
		}
	}
	if len(parts) == 0 {
		return text, ""
	}
	prefix := strings.Join(parts, " ")
	escaped := html.EscapeString(text)
	if escaped == "" {
		return prefix, "HTML"
	}
	return prefix + " " + escaped, "HTML"
}

// utf16Len 计算字符串在 Telegram 消息长度规则下占用的 UTF-16 code unit 数量。
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// visibleTelegramText 计算附带 @ 提及前缀后实际计入 Telegram 长度校验的可见纯文本。
func visibleTelegramText(text string, mentions []channel.ExternalMention) string {
	var parts []string
	for _, m := range mentions {
		extID := strings.TrimSpace(m.ExternalID)
		if extID == "" {
			continue
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = extID
		}
		parts = append(parts, "@"+name)
	}
	if len(parts) == 0 {
		return text
	}
	prefix := strings.Join(parts, " ")
	if text == "" {
		return prefix
	}
	return prefix + " " + text
}

// sendTextParts 将文本按 maxMessageRunes (4096) UTF-16 单元拆分成多条消息发出，仅首段保留引用回复与 HTML @ 提及标签，并返回全部消息编号。
func (c Connector) sendTextParts(ctx context.Context, botToken, chatID, rawText string, mentions []channel.ExternalMention, formattedText, visibleText string, opt SendOptions) ([]int64, error) {
	if utf16Len(visibleText) <= maxMessageRunes {
		id, err := c.client.SendMessage(ctx, botToken, chatID, formattedText, opt)
		if err != nil {
			return nil, err
		}
		return []int64{id}, nil
	}
	mentionPrefix := ""
	if formattedText != "" && opt.ParseMode == "HTML" {
		mentionPrefix, _ = formatTelegramText("", mentions)
	}
	prefixUnits := utf16Len(visibleTelegramText("", mentions))
	firstCap := maxMessageRunes
	if mentionPrefix != "" && prefixUnits+1 < maxMessageRunes {
		firstCap = maxMessageRunes - prefixUnits - 1
	}
	chunks := splitTelegramText(rawText, firstCap, maxMessageRunes)
	ids := make([]int64, 0, len(chunks))
	for i, chunk := range chunks {
		if i == 0 {
			out := chunk
			firstOpt := opt
			if mentionPrefix != "" {
				if out == "" {
					out = mentionPrefix
				} else {
					out = mentionPrefix + " " + html.EscapeString(out)
				}
			}
			id, err := c.client.SendMessage(ctx, botToken, chatID, out, firstOpt)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
			continue
		}
		id, err := c.client.SendMessage(ctx, botToken, chatID, chunk)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// splitTelegramText 按 maxUnits 拆片，首片使用 firstMax，尽量在换行或空白字符处断开，避免截断 UTF-8 或代理对。
func splitTelegramText(text string, firstMax, nextMax int) []string {
	if text == "" {
		return []string{""}
	}
	var out []string
	limit := firstMax
	for len(text) > 0 {
		if utf16Len(text) <= limit {
			out = append(out, text)
			break
		}
		units := 0
		cutByte := 0
		lastSpaceByte := -1
		for idx, r := range text {
			ru := utf16.RuneLen(r)
			if units+ru > limit {
				break
			}
			units += ru
			cutByte = idx + len(string(r))
			if unicode.IsSpace(r) {
				lastSpaceByte = cutByte
			}
		}
		if lastSpaceByte > 0 {
			cutByte = lastSpaceByte
		} else if cutByte == 0 {
			// 单个字符超过 limit 时至少推进一个 rune
			_, cutByte = utf8.DecodeRuneInString(text)
		}
		part := strings.TrimRightFunc(text[:cutByte], unicode.IsSpace)
		if part == "" {
			part = text[:cutByte]
		}
		out = append(out, part)
		text = strings.TrimLeftFunc(text[cutByte:], unicode.IsSpace)
		limit = nextMax
	}
	return out
}

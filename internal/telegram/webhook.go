package telegram

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/extgroup"
	"agents-desk/internal/file"
)

// Webhook 处理 POST /webhooks/telegram/{channel}：接收 Telegram 官方直连或外部业务网关转发的 Update，
// 校验 X-Telegram-Bot-Api-Secret-Token，按需通过外部身份头关联客户，并将文字与媒体元数据毫秒级写入会话内核
// （不阻塞于外部文件下载，媒体由后台队列自动拉取封面/图片/语音，视频与大文件保持远端态等待按需拉取）。
type Webhook struct {
	db      *bun.DB
	crypt   *crypt.Crypt
	receive *conversation.Receive
	down    conversation.Downstream
}

// NewWebhook 返回 Telegram Webhook 处理器。
func NewWebhook(db *bun.DB, c *crypt.Crypt, receive *conversation.Receive, down conversation.Downstream) *Webhook {
	return &Webhook{db: db, crypt: c, receive: receive, down: down}
}

type updatePayload struct {
	UpdateID      int64              `json:"update_id"`
	Message       *incomingMsg       `json:"message"`
	EditedMessage *incomingMsg       `json:"edited_message"`
	MyChatMember  *chatMemberUpdated `json:"my_chat_member"`
}

type chatMemberUpdated struct {
	Chat          telegramChat `json:"chat"`
	NewChatMember struct {
		Status string `json:"status"`
	} `json:"new_chat_member"`
}

type msgEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

type repliedMsg struct {
	MessageID int64         `json:"message_id"`
	From      *telegramUser `json:"from"`
}

type incomingMsg struct {
	MessageID       int64          `json:"message_id"`
	EditDate        int64          `json:"edit_date"`
	From            *telegramUser  `json:"from"`
	Chat            telegramChat   `json:"chat"`
	Text            string         `json:"text"`
	Caption         string         `json:"caption"`
	Entities        []msgEntity    `json:"entities"`
	CaptionEntities []msgEntity    `json:"caption_entities"`
	ReplyToMessage  *repliedMsg    `json:"reply_to_message"`
	Photo           []photoSize    `json:"photo"`
	Video           *videoFile     `json:"video"`
	VideoNote       *videoNoteFile `json:"video_note"`
	Animation       *videoFile     `json:"animation"`
	Voice           *voiceFile     `json:"voice"`
	Audio           *audioFile     `json:"audio"`
	Sticker         *stickerFile   `json:"sticker"`
	Document        *docFile       `json:"document"`
}

type telegramUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type telegramChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

type photoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type videoFile struct {
	FileID    string     `json:"file_id"`
	Width     int        `json:"width"`
	Height    int        `json:"height"`
	Duration  int        `json:"duration"`
	Thumbnail *photoSize `json:"thumbnail"`
	FileName  string     `json:"file_name"`
	MimeType  string     `json:"mime_type"`
	FileSize  int64      `json:"file_size"`
}

type videoNoteFile struct {
	FileID    string     `json:"file_id"`
	Length    int        `json:"length"`
	Duration  int        `json:"duration"`
	Thumbnail *photoSize `json:"thumbnail"`
	FileSize  int64      `json:"file_size"`
}

type voiceFile struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type audioFile struct {
	FileID    string     `json:"file_id"`
	Duration  int        `json:"duration"`
	Performer string     `json:"performer"`
	Title     string     `json:"title"`
	FileName  string     `json:"file_name"`
	MimeType  string     `json:"mime_type"`
	FileSize  int64      `json:"file_size"`
	Thumbnail *photoSize `json:"thumbnail"`
}

type stickerFile struct {
	FileID     string     `json:"file_id"`
	Width      int        `json:"width"`
	Height     int        `json:"height"`
	IsAnimated bool       `json:"is_animated"`
	IsVideo    bool       `json:"is_video"`
	Thumbnail  *photoSize `json:"thumbnail"`
	Emoji      string     `json:"emoji"`
	FileSize   int64      `json:"file_size"`
}

type docFile struct {
	FileID    string     `json:"file_id"`
	FileName  string     `json:"file_name"`
	MimeType  string     `json:"mime_type"`
	FileSize  int64      `json:"file_size"`
	Thumbnail *photoSize `json:"thumbnail"`
}

// ServeHTTP 实现 http.Handler，供 chi 挂载到 POST /webhooks/telegram/{channel}。
func (h *Webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "channel")
	if _, err := uuid.Parse(id); err != nil {
		http.NotFound(w, r)
		return
	}
	ch, err := findPublic(ctx, h.db, id)
	if errors.Is(err, channel.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "load telegram channel for webhook", "channel_id", id, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s, err := settingsOf(ch)
	if err != nil {
		slog.ErrorContext(ctx, "decode telegram settings", "channel_id", id, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	secret, err := h.crypt.Decrypt(s.WebhookSecret)
	if err != nil {
		slog.ErrorContext(ctx, "decrypt telegram webhook secret", "channel_id", id, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	provided := r.Header.Get(SecretHeader)
	if provided == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(provided)) != 1 {
		slog.WarnContext(ctx, "telegram webhook secret mismatch", "channel_id", id)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var upd updatePayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&upd); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	// 处理机器人进群/被移出群事件，同步外部群注册表生命周期
	if upd.MyChatMember != nil && upd.MyChatMember.Chat.ID != 0 &&
		(upd.MyChatMember.Chat.Type == "group" || upd.MyChatMember.Chat.Type == "supergroup") {
		chatID := strconv.FormatInt(upd.MyChatMember.Chat.ID, 10)
		switch upd.MyChatMember.NewChatMember.Status {
		case "member", "administrator":
			if _, err := extgroup.SyncJoined(ctx, h.db, ch.TenantID, ch.ID, chatID, upd.MyChatMember.Chat.Title); err != nil {
				slog.ErrorContext(ctx, "sync telegram bot joined group", "channel_id", id, "chat_id", chatID, "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			slog.InfoContext(ctx, "telegram bot joined group", "channel_id", id, "chat_id", chatID, "title", upd.MyChatMember.Chat.Title)
		case "left", "kicked":
			if err := extgroup.SyncRemoved(ctx, h.db, ch.TenantID, ch.ID, chatID); err != nil {
				slog.ErrorContext(ctx, "sync telegram bot removed from group", "channel_id", id, "chat_id", chatID, "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			slog.InfoContext(ctx, "telegram bot removed from group", "channel_id", id, "chat_id", chatID)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	if upd.EditedMessage != nil && upd.EditedMessage.Chat.ID != 0 && upd.EditedMessage.MessageID > 0 {
		emsg := upd.EditedMessage
		chatID := strconv.FormatInt(emsg.Chat.ID, 10)
		text := firstNonEmpty(emsg.Text, emsg.Caption)
		if emsg.Chat.Type == "group" || emsg.Chat.Type == "supergroup" {
			text = stripBotMention(text, s.BotUsername)
		}
		editedAt := time.Now().UTC()
		if emsg.EditDate > 0 {
			editedAt = time.Unix(emsg.EditDate, 0).UTC()
		}
		if _, err := conversation.NewSyncExternalEdit(h.db, h.down).Handle(ctx, conversation.SyncExternalEditParams{
			TenantID:      ch.TenantID,
			ChannelID:     ch.ID,
			ScopeKey:      chatID,
			ExternalMsgID: strconv.FormatInt(emsg.MessageID, 10),
			Text:          text,
			EditedAt:      editedAt,
		}); err != nil {
			slog.ErrorContext(ctx, "sync telegram edited message failed", "channel_id", id, "message_id", emsg.MessageID, "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	if upd.Message == nil || upd.Message.Chat.ID == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	msg := upd.Message
	if msg.From != nil && msg.From.IsBot {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	isGroup := msg.Chat.Type == "group" || msg.Chat.Type == "supergroup"
	if !isGroup && msg.Chat.Type != "private" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	rawText := firstNonEmpty(msg.Text, msg.Caption)
	if isGroup {
		if !s.GroupsEnabled() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !isGroupMessageForBot(msg, s.BotID, s.BotUsername) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rawText = stripBotMention(rawText, s.BotUsername)
	}

	sys := identity.Subject{Type: identity.System, ID: "telegram:" + ch.ID, Tenant: ch.TenantID}
	var fromID, fromName string
	if isGroup {
		if msg.From != nil && msg.From.ID != 0 {
			fromID = strconv.FormatInt(msg.From.ID, 10)
		} else {
			fromID = chatID + ":unknown"
		}
		fromName = displayNameOf(msg.From, fromID)
	} else {
		fromID = chatID
		fromName = displayNameOf(msg.From, chatID)
		extUserID := strings.TrimSpace(r.Header.Get(ExternalIDHeader))
		if !s.GatewayManaged {
			// 直连官方 Telegram Webhook 时忽略所有外部身份头，防止伪造头跨联系人绑定或合并
			if extUserID != "" {
				slog.WarnContext(ctx, "ignore external identity header on direct telegram webhook", "channel_id", id)
			}
		} else {
			extEmail := strings.TrimSpace(r.Header.Get(ExternalEmailHeader))
			extName := strings.TrimSpace(r.Header.Get(ExternalNameHeader))
			if len(extUserID) > 200 {
				extUserID = extUserID[:200]
			}
			// 可信外部网关附带了产品用户编号时，先关联或合并联系人，打通网页端与 Telegram 同一客户档案（仅外部客户渠道）。
			if extUserID != "" && ch.EffectiveAudience() == channel.AudienceCustomer {
				profileName := firstNonEmpty(extName, fromName)
				err = database.RunInTx(ctx, h.db, nil, func(ctx context.Context, tx database.Tx) error {
					_, convIDs, err := contact.LinkUser(ctx, tx, ch.TenantID, ch.ID, chatID, extUserID, contact.Profile{
						Name:  profileName,
						Email: extEmail,
					}, conversation.BeforeContactMerge(h.down, sys))
					if err != nil {
						return err
					}
					return conversation.NotifyUpdated(ctx, tx, h.down, ch.TenantID, convIDs)
				})
				if err != nil {
					slog.ErrorContext(ctx, "link telegram contact to external user", "channel_id", id, "external_user_id", extUserID, "error", err)
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
			}
			fromName = firstNonEmpty(extName, fromName)
		}
	}

	limits, err := h.down.Media.MemberLimits(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "load attachment limits for telegram webhook failed", "channel_id", id, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	text := strings.TrimSpace(rawText)
	incoming, fallbackText := extractIncomingAttachments(msg, limits)
	if text == "" && len(incoming) == 0 {
		text = fallbackText
	}
	if text == "" && len(incoming) == 0 {
		slog.InfoContext(ctx, "ignore unsupported empty telegram message", "channel_id", id, "message_id", msg.MessageID)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var replyToExtID string
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.MessageID > 0 {
		replyToExtID = fmt.Sprintf("%d:%d", msg.Chat.ID, msg.ReplyToMessage.MessageID)
	}
	extMsgID := fmt.Sprintf("%d:%d", msg.Chat.ID, msg.MessageID)
	params := conversation.ReceiveParams{
		ChannelID:           ch.ID,
		From:                fromID,
		FromName:            fromName,
		ExternalID:          extMsgID,
		ExternalRefs:        []channel.ExternalRef{{ScopeKey: chatID, MessageID: strconv.FormatInt(msg.MessageID, 10), Seq: 0}},
		ReplyToExternalID:   replyToExtID,
		Text:                text,
		IncomingAttachments: incoming,
	}
	if isGroup {
		params.IsGroup = true
		params.ExternalChatID = chatID
		params.ChatTitle = msg.Chat.Title
	}
	_, err = h.receive.Handle(ctx, sys, params)
	if errors.Is(err, contact.ErrBlocked) {
		slog.InfoContext(ctx, "drop inbound telegram message from blocked contact", "channel_id", id, "from", fromID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "receive telegram message failed", "channel_id", id, "message_id", msg.MessageID, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// isGroupMessageForBot 判断群消息是否显式触发了当前机器人：@机器人、以 /command 发起命令，或直接回复机器人的消息。
func isGroupMessageForBot(msg *incomingMsg, botID int64, botUsername string) bool {
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil {
		rf := msg.ReplyToMessage.From
		if (botID > 0 && rf.ID == botID) || (botUsername != "" && strings.EqualFold(rf.Username, botUsername)) {
			return true
		}
	}
	text := firstNonEmpty(msg.Text, msg.Caption)
	if text == "" {
		return false
	}
	if botUsername != "" && strings.Contains(strings.ToLower(text), "@"+strings.ToLower(botUsername)) {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "/") {
		cmdToken := strings.Fields(trimmed)[0]
		if _, target, hasAt := strings.Cut(cmdToken, "@"); hasAt {
			return botUsername != "" && strings.EqualFold(target, botUsername)
		}
		return true
	}
	entities := msg.Entities
	if len(entities) == 0 {
		entities = msg.CaptionEntities
	}
	for _, ent := range entities {
		if ent.Type == "bot_command" && ent.Offset == 0 {
			return true
		}
	}
	return false
}

// stripBotMention 去除群内触发机器人的 @bot_username 前缀或独立标记，保留用户实际提问正文。
func stripBotMention(text, botUsername string) string {
	if botUsername == "" || strings.TrimSpace(text) == "" {
		return text
	}
	target := "@" + strings.ToLower(botUsername)
	lower := strings.ToLower(text)
	var b strings.Builder
	i := 0
	for i < len(text) {
		idx := strings.Index(lower[i:], target)
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		pos := i + idx
		end := pos + len(target)
		// 仅匹配完整用户名边界，避免误删 @bot_other 的前缀
		if end < len(text) && (text[end] == '_' || (text[end] >= 'a' && text[end] <= 'z') || (text[end] >= 'A' && text[end] <= 'Z') || (text[end] >= '0' && text[end] <= '9')) {
			b.WriteString(text[i:end])
			i = end
			continue
		}
		b.WriteString(text[i:pos])
		i = end
	}
	return strings.TrimSpace(b.String())
}

// extractIncomingAttachments 将 Telegram 消息体中的各类媒体转换为会话层的 IncomingAttachment 元数据。
// 图片、语音与小文件设置 AutoFetch=true 由后台异步落盘；视频和大文件设置 AutoFetch=false 仅异步拉取封面，
// 主文件等待成员点击按需拉取；超过 Telegram 20 MiB 下载上限的直接标明 channel.media_too_large。
func extractIncomingAttachments(msg *incomingMsg, limits file.AttachmentLimits) ([]conversation.IncomingAttachment, string) {
	thumbID := func(p *photoSize) string {
		if p == nil {
			return ""
		}
		return p.FileID
	}
	tooLarge := func(size int64) string {
		if size > int64(MaxDownloadSize) {
			return channel.ErrMediaTooLarge.Code()
		}
		return ""
	}

	switch {
	case len(msg.Photo) > 0:
		best := msg.Photo[len(msg.Photo)-1]
		return []conversation.IncomingAttachment{{
			Kind:        conversation.AttachmentImage,
			Size:        best.FileSize,
			Width:       best.Width,
			Height:      best.Height,
			SourceRef:   best.FileID,
			AutoFetch:   best.FileSize <= limits.MaxImageBytes,
			Unavailable: tooLarge(best.FileSize),
		}}, ""

	case msg.Video != nil:
		v := msg.Video
		mime := firstNonEmpty(v.MimeType, "video/mp4")
		return []conversation.IncomingAttachment{{
			Kind:           conversation.AttachmentVideo,
			Filename:       firstNonEmpty(v.FileName, "video.mp4"),
			ContentType:    mime,
			Size:           v.FileSize,
			Width:          v.Width,
			Height:         v.Height,
			DurationMs:     v.Duration * 1000,
			SourceRef:      v.FileID,
			ThumbSourceRef: thumbID(v.Thumbnail),
			AutoFetch:      false,
			Unavailable:    tooLarge(v.FileSize),
		}}, ""

	case msg.VideoNote != nil:
		vn := msg.VideoNote
		return []conversation.IncomingAttachment{{
			Kind:           conversation.AttachmentVideo,
			Filename:       "video_note.mp4",
			ContentType:    "video/mp4",
			Size:           vn.FileSize,
			Width:          vn.Length,
			Height:         vn.Length,
			DurationMs:     vn.Duration * 1000,
			SourceRef:      vn.FileID,
			ThumbSourceRef: thumbID(vn.Thumbnail),
			AutoFetch:      false,
			Unavailable:    tooLarge(vn.FileSize),
		}}, ""

	case msg.Animation != nil:
		a := msg.Animation
		mime := firstNonEmpty(a.MimeType, "video/mp4")
		kind := conversation.AttachmentVideo
		if strings.HasPrefix(strings.ToLower(mime), "image/") {
			kind = conversation.AttachmentImage
		}
		return []conversation.IncomingAttachment{{
			Kind:           kind,
			Filename:       firstNonEmpty(a.FileName, "animation.mp4"),
			ContentType:    mime,
			Size:           a.FileSize,
			Width:          a.Width,
			Height:         a.Height,
			DurationMs:     a.Duration * 1000,
			SourceRef:      a.FileID,
			ThumbSourceRef: thumbID(a.Thumbnail),
			AutoFetch:      a.FileSize <= int64(autoFetchAnimationThreshold),
			Unavailable:    tooLarge(a.FileSize),
		}}, ""

	case msg.Voice != nil:
		v := msg.Voice
		return []conversation.IncomingAttachment{{
			Kind:        conversation.AttachmentAudio,
			Filename:    "voice.ogg",
			ContentType: firstNonEmpty(v.MimeType, "audio/ogg"),
			Size:        v.FileSize,
			DurationMs:  v.Duration * 1000,
			IsVoice:     true,
			SourceRef:   v.FileID,
			AutoFetch:   v.FileSize <= limits.MaxAudioBytes,
			Unavailable: tooLarge(v.FileSize),
		}}, ""

	case msg.Audio != nil:
		a := msg.Audio
		name := a.FileName
		if name == "" && a.Title != "" {
			name = a.Title + ".mp3"
		}
		return []conversation.IncomingAttachment{{
			Kind:           conversation.AttachmentAudio,
			Filename:       firstNonEmpty(name, "audio.mp3"),
			ContentType:    firstNonEmpty(a.MimeType, "audio/mpeg"),
			Size:           a.FileSize,
			DurationMs:     a.Duration * 1000,
			SourceRef:      a.FileID,
			ThumbSourceRef: thumbID(a.Thumbnail),
			AutoFetch:      a.FileSize <= int64(autoFetchFileThreshold),
			Unavailable:    tooLarge(a.FileSize),
		}}, ""

	case msg.Sticker != nil:
		st := msg.Sticker
		if st.IsVideo {
			return []conversation.IncomingAttachment{{
				Kind:           conversation.AttachmentVideo,
				Filename:       "sticker.webm",
				ContentType:    "video/webm",
				Size:           st.FileSize,
				Width:          st.Width,
				Height:         st.Height,
				SourceRef:      st.FileID,
				ThumbSourceRef: thumbID(st.Thumbnail),
				AutoFetch:      st.FileSize <= int64(autoFetchAnimationThreshold),
				Unavailable:    tooLarge(st.FileSize),
			}}, ""
		}
		// TGS 矢量贴纸在浏览器无法原生展示，优先拉取静态缩略图；无缩略图时回退其 emoji
		if st.IsAnimated {
			if st.Thumbnail != nil && st.Thumbnail.FileID != "" {
				return []conversation.IncomingAttachment{{
					Kind:        conversation.AttachmentImage,
					Filename:    "sticker.webp",
					ContentType: "image/webp",
					Size:        st.Thumbnail.FileSize,
					Width:       st.Thumbnail.Width,
					Height:      st.Thumbnail.Height,
					SourceRef:   st.Thumbnail.FileID,
					AutoFetch:   true,
				}}, ""
			}
			return nil, strings.TrimSpace(st.Emoji)
		}
		return []conversation.IncomingAttachment{{
			Kind:        conversation.AttachmentImage,
			Filename:    "sticker.webp",
			ContentType: "image/webp",
			Size:        st.FileSize,
			Width:       st.Width,
			Height:      st.Height,
			SourceRef:   st.FileID,
			AutoFetch:   st.FileSize <= limits.MaxImageBytes,
			Unavailable: tooLarge(st.FileSize),
		}}, ""

	case msg.Document != nil:
		d := msg.Document
		kind := kindForDocumentMIME(d.MimeType)
		auto := kind != conversation.AttachmentVideo && d.FileSize <= int64(autoFetchFileThreshold)
		return []conversation.IncomingAttachment{{
			Kind:           kind,
			Filename:       firstNonEmpty(d.FileName, "file"),
			ContentType:    d.MimeType,
			Size:           d.FileSize,
			SourceRef:      d.FileID,
			ThumbSourceRef: thumbID(d.Thumbnail),
			AutoFetch:      auto,
			Unavailable:    tooLarge(d.FileSize),
		}}, ""
	}
	return nil, ""
}

func kindForDocumentMIME(ct string) conversation.AttachmentKind {
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch {
	case strings.HasPrefix(ct, "image/"):
		return conversation.AttachmentImage
	case strings.HasPrefix(ct, "video/"):
		return conversation.AttachmentVideo
	case strings.HasPrefix(ct, "audio/"):
		return conversation.AttachmentAudio
	default:
		return conversation.AttachmentFile
	}
}

func displayNameOf(u *telegramUser, chatID string) string {
	if u == nil {
		return "Telegram " + chatID
	}
	full := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if full != "" {
		return full
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return "Telegram " + chatID
}

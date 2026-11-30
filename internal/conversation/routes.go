package conversation

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/httpx/rest"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

// RegisterRoutes 在工作区的 API（/t/{slug}/api）中注册会话的读取、回复、内部备注与远端附件按需拉取。
// require 返回要求成员登录凭据和给定权限的访问策略；registry 用来按渠道种类查找连接器；down 是时间线有新内容时通知的下游。
func RegisterRoutes(api *rest.API, require func(...auth.Permission) func(*huma.Operation), db *bun.DB, registry channel.Registry, down Downstream) {
	route := func(access func(*huma.Operation), id, method, path, summary string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary}
		access(&op)
		return op
	}
	read, reply := require(auth.ConversationsRead), require(auth.ConversationsReply)
	manageSettings := require(auth.TenantSettingsManage)
	replyOp := route(reply, "conversation-reply", http.MethodPost, "/conversations/{id}/replies", "回复会话")
	replyOp.DefaultStatus = http.StatusCreated
	noteOp := route(reply, "conversation-note", http.MethodPost, "/conversations/{id}/notes", "写内部备注")
	noteOp.DefaultStatus = http.StatusCreated
	retryOp := route(reply, "conversation-retry", http.MethodPost, "/conversations/{id}/items/{item_id}/retry", "重发发送失败的消息")
	readOp := route(read, "conversation-read", http.MethodPost, "/conversations/{id}/read", "标记已读")
	readOp.DefaultStatus = http.StatusNoContent
	muteOp := route(read, "conversation-mute", http.MethodPut, "/conversations/{id}/mute", "设置会话静音免打扰")
	viewCreateOp := route(read, "view-create", http.MethodPost, "/views", "新建收件箱视图")
	viewCreateOp.DefaultStatus = http.StatusCreated
	viewDeleteOp := route(read, "view-delete", http.MethodDelete, "/views/{id}", "删除收件箱视图")
	viewDeleteOp.DefaultStatus = http.StatusNoContent
	viewReorderOp := route(read, "view-reorder", http.MethodPut, "/views/reorder", "调整收件箱视图顺序")
	viewReorderOp.DefaultStatus = http.StatusNoContent
	// 会话的操作：权限在业务动作中检查（指派要看是不是领取、是不是自己负责的会话），路由只要求能处理会话
	act := func(id, method, path, summary string) huma.Operation { return route(reply, id, method, path, summary) }

	assignSettings := NewAssignmentSettingsActions(db)
	rest.Register(api, route(read, "assignment-settings-get", http.MethodGet, "/settings/assignment", "读取工作区默认指派设置"), assignSettings.GetHTTP)
	rest.Register(api, route(manageSettings, "assignment-settings-update", http.MethodPut, "/settings/assignment", "修改工作区默认指派设置"), assignSettings.UpdateHTTP)
	rest.Register(api, route(read, "conversation-inbox", http.MethodGet, "/inbox", "收件箱的列表和数量"), NewGetInbox(db).HTTP)
	rest.Register(api, route(read, "view-list", http.MethodGet, "/views", "收件箱视图列表"), NewListViews(db).HTTP)
	rest.Register(api, route(read, "view-get", http.MethodGet, "/views/{id}", "读取收件箱视图"), NewGetView(db).HTTP)
	rest.Register(api, viewCreateOp, NewCreateView(db, down).HTTP)
	rest.Register(api, route(read, "view-update", http.MethodPut, "/views/{id}", "修改收件箱视图"), NewUpdateView(db, down).HTTP)
	rest.Register(api, viewDeleteOp, NewDeleteView(db, down).HTTP)
	rest.Register(api, viewReorderOp, NewReorderViews(db, down).HTTP)
	rest.Register(api, route(read, "conversation-list", http.MethodGet, "/conversations", "会话列表"), NewList(db).HTTP)
	rest.Register(api, route(read, "contact-conversations", http.MethodGet, "/contacts/{id}/conversations", "列出联系人的全部会话"), NewListContactConversations(db).HTTP)
	rest.Register(api, route(read, "conversation-search", http.MethodGet, "/conversations/search", "全文搜索会话"), NewSearch(db).HTTP)
	rest.Register(api, route(read, "conversation-get", http.MethodGet, "/conversations/{id}", "读取会话"), NewGet(db).HTTP)
	rest.Register(api, route(read, "conversation-items", http.MethodGet, "/conversations/{id}/items", "读取时间线"), NewTimeline(db, down.Media).WithRegistry(registry).HTTP)
	rest.Register(api, route(read, "conversation-attachment-fetch", http.MethodPost, "/conversations/{id}/attachments/{attachment_id}/fetch", "按需拉取外部渠道的远端媒体附件"), NewFetchAttachment(db, registry, down).HTTP)
	rest.Register(api, route(read, "conversation-attachment-fetch-cancel", http.MethodPost, "/conversations/{id}/attachments/{attachment_id}/fetch/cancel", "取消正在拉取的远端媒体附件"), NewCancelAttachmentFetch(db, registry, down).HTTP)
	rest.Register(api, route(read, "conversation-rounds", http.MethodGet, "/conversations/{id}/rounds", "读取服务轮次记录"), NewListRounds(db).HTTP)
	editOp := route(read, "conversation-item-edit", http.MethodPatch, "/conversations/{id}/items/{item_id}", "编辑消息")
	rest.Register(api, replyOp, NewReply(db, down).HTTP)
	rest.Register(api, editOp, NewEditMessage(db, registry, down).HTTP)
	deleteOp := route(read, "conversation-items-delete", http.MethodPost, "/conversations/{id}/items/delete", "删除消息")
	deleteOp.DefaultStatus = http.StatusNoContent
	rest.Register(api, deleteOp, NewDeleteMessages(db, registry, down).HTTP)
	rest.Register(api, noteOp, NewAddNote(db, down).HTTP)
	rest.Register(api, retryOp, NewRetry(db, down).HTTP)
	rest.Register(api, readOp, NewMarkRead(db, down.Hub).HTTP)
	rest.Register(api, muteOp, NewSetMute(db, down).HTTP)
	rest.Register(api, act("conversation-assign", http.MethodPut, "/conversations/{id}/assignment", "指派"), NewAssign(db, down).HTTP)
	rest.Register(api, act("conversation-handling-mode", http.MethodPut, "/conversations/{id}/handling-mode", "切换会话接待控制模式"), NewSetHandlingMode(db, down).HTTP)
	rest.Register(api, act("conversation-close", http.MethodPost, "/conversations/{id}/close", "关闭"), NewClose(db, down).HTTP)
	rest.Register(api, act("conversation-reopen", http.MethodPost, "/conversations/{id}/reopen", "重新打开"), NewReopen(db, down).HTTP)
	rest.Register(api, act("conversation-snooze", http.MethodPost, "/conversations/{id}/snooze", "稍后处理"), NewSnooze(db, down).HTTP)
	rest.Register(api, act("conversation-mark-spam", http.MethodPost, "/conversations/{id}/spam", "标记为垃圾会话"), NewMarkSpam(db, down).HTTP)
	rest.Register(api, act("conversation-unmark-spam", http.MethodPost, "/conversations/{id}/unspam", "取消垃圾会话标记"), NewUnmarkSpam(db, down).HTTP)
	rest.Register(api, act("conversation-priority", http.MethodPut, "/conversations/{id}/priority", "修改优先级"), NewSetPriority(db, down).HTTP)
	rest.Register(api, act("conversation-language", http.MethodPut, "/conversations/{id}/language", "设置对方的语言"), NewSetLanguage(db, down).HTTP)
	rest.Register(api, act("conversation-tag-add", http.MethodPost, "/conversations/{id}/tags", "给会话添加标签"), NewAddTag(db, down).HTTP)
	rest.Register(api, act("conversation-tag-remove", http.MethodDelete, "/conversations/{id}/tags/{tag_id}", "移除会话标签"), NewRemoveTag(db, down).HTTP)
	rest.Register(api, act("conversation-attributes-patch", http.MethodPatch, "/conversations/{id}/attributes", "修改会话属性"), NewPatchAttributes(db, down).HTTP)
	rest.Register(api, act("conversation-contact-tag-add", http.MethodPost, "/conversations/{id}/contact/tags", "给联系人添加标签"), NewAddContactTag(db, down).HTTP)
	rest.Register(api, act("conversation-contact-tag-remove", http.MethodDelete, "/conversations/{id}/contact/tags/{tag_id}", "移除联系人标签"), NewRemoveContactTag(db, down).HTTP)
	rest.Register(api, act("conversation-contact-attributes-patch", http.MethodPatch, "/conversations/{id}/contact/attributes", "修改联系人属性"), NewPatchContactAttributes(db, down).HTTP)
	rest.Register(api, act("conversation-bulk-assign", http.MethodPost, "/conversations/bulk/assign", "批量指派"), NewBulkAssign(db, down).HTTP)
	rest.Register(api, act("conversation-bulk-close", http.MethodPost, "/conversations/bulk/close", "批量关闭"), NewBulkClose(db, down).HTTP)
	rest.Register(api, act("conversation-apply-actions", http.MethodPost, "/conversations/{id}/actions", "批量执行会话操作"), NewApplyActions(db, down).HTTP)

	// 工单接口：工单是 conversations.kind = ticket，复用时间线、指派、标签、属性和已读等会话接口。
	ticketCreateOp := route(reply, "ticket-create", http.MethodPost, "/tickets", "新建工单")
	ticketCreateOp.DefaultStatus = http.StatusCreated
	ticketNoteOp := route(reply, "ticket-note", http.MethodPost, "/tickets/{id}/notes", "写工单内部讨论")
	ticketNoteOp.DefaultStatus = http.StatusCreated
	ticketUpdatePubOp := route(reply, "ticket-publish-update", http.MethodPost, "/tickets/{id}/updates", "发布工单公开进度")
	ticketUpdatePubOp.DefaultStatus = http.StatusCreated
	rest.Register(api, route(read, "ticket-list", http.MethodGet, "/tickets", "工单列表"), NewListTickets(db).HTTP)
	rest.Register(api, route(read, "ticket-summary", http.MethodGet, "/tickets/summary", "工单侧栏分组计数与未读汇总"), NewGetTicketSummary(db).HTTP)
	rest.Register(api, route(read, "ticket-get-by-number", http.MethodGet, "/tickets/number/{number}", "按编号读取工单"), NewGetTicketByNumber(db).HTTP)
	rest.Register(api, route(read, "ticket-get", http.MethodGet, "/tickets/{id}", "读取工单"), NewGetTicket(db).HTTP)
	rest.Register(api, ticketCreateOp, NewCreateTicket(db, down).HTTP)
	rest.Register(api, act("ticket-update", http.MethodPatch, "/tickets/{id}", "修改工单信息"), NewUpdateTicket(db, down).HTTP)
	rest.Register(api, act("ticket-status", http.MethodPut, "/tickets/{id}/status", "修改工单状态"), NewSetTicketStatus(db, down).HTTP)
	rest.Register(api, ticketNoteOp, NewAddTicketNote(db, down).HTTP)
	rest.Register(api, ticketUpdatePubOp, NewPublishTicketUpdate(db, down).HTTP)
	rest.Register(api, act("ticket-contact-add", http.MethodPost, "/tickets/{id}/contacts", "关联受影响客户到工单"), NewLinkTicketContact(db, down).HTTP)
	rest.Register(api, act("ticket-contact-remove", http.MethodDelete, "/tickets/{id}/contacts/{contact_id}", "取消工单与客户的关联"), NewUnlinkTicketContact(db, down).HTTP)

	// 内部聊天接口：conversations.kind = chat，复用时间线、附件、已读和在线输入频道，严格按参与者隔离。
	chatGroupOp := route(read, "chat-create-group", http.MethodPost, "/chats/group", "新建内部群聊")
	chatGroupOp.DefaultStatus = http.StatusCreated
	chatMsgOp := route(read, "chat-message-send", http.MethodPost, "/chats/{id}/messages", "发送内部聊天消息")
	chatMsgOp.DefaultStatus = http.StatusCreated
	chatRemovePartOp := route(read, "chat-participant-remove", http.MethodDelete, "/chats/{id}/participants/{participant_type}/{participant_id}", "移出群聊成员")
	chatRemovePartOp.DefaultStatus = http.StatusNoContent
	chatLeaveOp := route(read, "chat-leave", http.MethodPost, "/chats/{id}/leave", "退出群聊")
	chatLeaveOp.DefaultStatus = http.StatusNoContent
	chatDisbandOp := route(read, "chat-disband", http.MethodPost, "/chats/{id}/disband", "解散内部群聊")
	chatDisbandOp.DefaultStatus = http.StatusNoContent
	rest.Register(api, route(read, "chat-list", http.MethodGet, "/chats", "内部聊天列表"), NewListChats(db, down.Media.Files).HTTP)
	rest.Register(api, route(read, "chat-unread", http.MethodGet, "/chats/unread", "内部聊天未读统计"), NewGetChatUnread(db).HTTP)
	rest.Register(api, route(read, "chat-get", http.MethodGet, "/chats/{id}", "读取内部聊天详情"), NewGetChat(db, down.Media.Files).HTTP)
	rest.Register(api, route(read, "chat-create-direct", http.MethodPost, "/chats/direct", "发起或打开单聊"), NewCreateDirectChat(db, down).HTTP)
	rest.Register(api, chatGroupOp, NewCreateGroupChat(db, down).HTTP)
	rest.Register(api, route(read, "chat-update", http.MethodPatch, "/chats/{id}", "修改群聊名称"), NewUpdateChat(db, down).HTTP)
	rest.Register(api, route(read, "chat-participants-add", http.MethodPost, "/chats/{id}/participants", "添加群聊成员"), NewAddChatParticipants(db, down).HTTP)
	rest.Register(api, chatRemovePartOp, NewRemoveChatParticipant(db, down).HTTP)
	rest.Register(api, chatLeaveOp, NewLeaveChat(db, down).HTTP)
	rest.Register(api, route(read, "chat-transfer-owner", http.MethodPost, "/chats/{id}/transfer-owner", "转让内部群聊群主"), NewTransferChatOwner(db, down).HTTP)
	rest.Register(api, chatDisbandOp, NewDisbandChat(db, down).HTTP)
	rest.Register(api, chatMsgOp, NewSendChatMessage(db, down).HTTP)
	rest.Register(api, route(read, "chat-history-load", http.MethodPost, "/chats/{id}/history", "按需拉取外部商务聊天的更早历史消息"), NewLoadChatHistory(db, down).HTTP)
	rest.Register(api, route(read, "chat-bot-commands", http.MethodGet, "/chats/{id}/bot-commands", "读取外部群聊中可用的机器人命令列表"), NewListChatBotCommands(db, down).HTTP)
	rest.Register(api, route(read, "chat-auto-translate", http.MethodPut, "/chats/{id}/auto-translate", "切换外部商务聊天的自动翻译开关"), NewSetChatAutoTranslate(db, down).HTTP)
}

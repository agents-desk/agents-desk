package translation

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/lock"
	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/lang"
	"agents-desk/internal/llm"
	"agents-desk/internal/member"
)

// Topic 是翻译收到的消息的下游，在入口加入会话的 Downstream：时间线每有一项新内容，worker 收到一个任务。
var Topic = queue.Topic[conversation.Appended]("conversation.translate")

// FillTopic 是补译：成员看到还缺自己语言译文的消息、工单元数据或联系人备注时（见 FillMissing），补上这种语言的译文。
var FillTopic = queue.Topic[FillJob]("translation.fill")

// FillJob 是一条补译任务：把工作区 TenantID 中的消息（ItemID）、工单标题与描述（TicketID）或联系人备注（ContactID）补译成 Language。
type FillJob struct {
	TenantID  string `json:"tenant_id"`
	ItemID    string `json:"item_id,omitempty"`
	TicketID  string `json:"ticket_id,omitempty"`
	ContactID string `json:"contact_id,omitempty"`
	Language  string `json:"language"` // 要补的目标语言（BCP 47）
}

// Incoming 识别和翻译时间线消息、工单标题/描述以及联系人长期备注，存为对应的派生内容。
// 收到新消息时（Job）识别语言并预译成「当前会话参与者语言 ∪ 工作区主要语言」，补译（Fill）补上阅读者语言；
// 两者走同一条加锁路径：只翻译还缺的语言，还没识别过语言的顺带识别。
type Incoming struct {
	db         *bun.DB
	locker     *lock.Locker
	translator *Translator
	down       conversation.Downstream
}

// NewIncoming 返回翻译任务处理器；locker 保证同一对象同一时刻只翻译一次，down 用来把派生内容的变化推送给能看到它的成员。
func NewIncoming(db *bun.DB, locker *lock.Locker, translator *Translator, down conversation.Downstream) *Incoming {
	return &Incoming{db: db, locker: locker, translator: translator, down: down}
}

// Job 处理 Topic 的任务：
//   - 当新项是工单创建、标题/描述修改或关联受影响客户事件时，异步识别并翻译工单标题与描述；
//   - 当新项是可译消息或内部备注时，按「会话当前参与成员语言 ∪ @提及成员语言 ∪ 工作区主要语言」一次批量预译。
func (a *Incoming) Job(ctx context.Context, p conversation.Appended) error {
	if a.translator != nil {
		enabled, err := a.translator.EnabledFor(ctx, p.TenantID)
		if err != nil || !enabled {
			return err
		}
	}
	it, active, err := loadLatestItemForTranslation(ctx, a.db, p.TenantID, p.ItemID)
	if err != nil || !active {
		return err
	}
	if it.Kind == conversation.Event {
		switch it.Content.Event {
		case "ticket.created", "ticket.contact_linked":
			return a.EnsureTicketMetaForAudience(ctx, p.TenantID, it.ConversationID)
		case "ticket.updated":
			if changes, ok := it.Content.Data["changes"].(map[string]any); ok {
				if _, hasTitle := changes["title"]; hasTitle {
					return a.EnsureTicketMetaForAudience(ctx, p.TenantID, it.ConversationID)
				}
				if _, hasDesc := changes["description"]; hasDesc {
					return a.EnsureTicketMetaForAudience(ctx, p.TenantID, it.ConversationID)
				}
			}
		}
		return nil
	}
	if !it.Translatable() {
		return nil
	}
	// Telegram 个人号外部聊天按会话级 auto_translate 决定是否入站预译，默认关闭以节省调用；
	// 其他个人商务渠道遵循渠道级通用策略中的 AutoTranslate 设置。
	var tgChat struct {
		AutoTranslate bool `bun:"auto_translate"`
	}
	err = a.db.NewRaw(`SELECT chm.auto_translate
		FROM chats chm
		JOIN channels ch ON ch.id = chm.channel_id AND ch.tenant_id = chm.tenant_id
		WHERE chm.conversation_id = ? AND chm.tenant_id = ? AND chm.scope = 'external' AND ch.kind = ?`,
		it.ConversationID, p.TenantID, channel.TelegramAccount).Scan(ctx, &tgChat)
	if err == nil {
		if !tgChat.AutoTranslate {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return errors.Wrap(err, "load telegram chat auto_translate")
	} else if a.translator != nil {
		bp, isBiz, err := a.translator.businessPolicyFor(ctx, p.TenantID, it.ConversationID)
		if err != nil {
			return err
		}
		if isBiz && bp.AutoTranslate != nil && !*bp.AutoTranslate {
			return nil
		}
	}
	targets, err := a.itemPretranslateLanguages(ctx, p.TenantID, it)
	if err != nil {
		return err
	}
	return a.Ensure(ctx, p.TenantID, p.ItemID, targets)
}

// Fill 处理 FillTopic 的任务：按任务中指定的对象类型补译成目标语言。
func (a *Incoming) Fill(ctx context.Context, p FillJob) error {
	if a.translator != nil {
		enabled, err := a.translator.EnabledFor(ctx, p.TenantID)
		if err != nil || !enabled {
			return err
		}
	}
	switch {
	case p.TicketID != "":
		return a.EnsureTicketMeta(ctx, p.TenantID, p.TicketID, []string{p.Language})
	case p.ContactID != "":
		return a.EnsureContactNotes(ctx, p.TenantID, p.ContactID, []string{p.Language})
	case p.ItemID != "":
		return a.Ensure(ctx, p.TenantID, p.ItemID, []string{p.Language})
	default:
		return nil
	}
}

// itemPretranslateLanguages 汇总时间线项 it 落库后应立即预译的目标语言集合：
// 当前会话的直接参与成员（含负责人、工单发起人、参与者、@提及成员，排除发送者自己）语言 ∪ 工作区主要语言。
func (a *Incoming) itemPretranslateLanguages(ctx context.Context, tenant string, it *conversation.Item) ([]string, error) {
	primary, err := member.PrimaryLanguages(ctx, a.db, tenant)
	if err != nil {
		return nil, err
	}
	audience, err := conversationMemberLanguages(ctx, a.db, tenant, it.ConversationID, it.ActorType, it.ActorID, it.Content.Mentions)
	if err != nil {
		return nil, err
	}
	return mergeUniqueLanguages(primary, audience), nil
}

// conversationMemberLanguages 查询会话 conversationID 中直接参与成员（参与者、负责人、工单发起人、@提及成员）的沟通语言，
// 排除发送者自己（若为成员）与已停用成员。
func conversationMemberLanguages(ctx context.Context, db bun.IDB, tenant, conversationID string, authorType conversation.ActorType, authorID string, mentions []string) ([]string, error) {
	var memberIDs []string
	seen := map[string]bool{}
	if authorType == conversation.MemberActor && authorID != "" {
		seen[authorID] = true
	}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			memberIDs = append(memberIDs, id)
		}
	}
	for _, id := range mentions {
		add(id)
	}
	var convRow struct {
		Kind         conversation.Kind      `bun:"kind"`
		AssigneeType conversation.ActorType `bun:"assignee_type"`
		AssigneeID   string                 `bun:"assignee_id"`
	}
	err := db.NewSelect().Table("conversations").Column("kind", "assignee_type", "assignee_id").
		Where("id = ? AND tenant_id = ?", conversationID, tenant).Scan(ctx, &convRow)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, errors.Wrap(err, "load conversation for audience languages")
	}
	if convRow.AssigneeType == conversation.MemberActor {
		add(convRow.AssigneeID)
	}
	if convRow.Kind == conversation.Ticket {
		var createdBy *string
		if err := db.NewSelect().Table("tickets").Column("created_by").
			Where("conversation_id = ? AND tenant_id = ?", conversationID, tenant).Scan(ctx, &createdBy); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, errors.Wrap(err, "load ticket creator for audience languages")
		}
		if createdBy != nil {
			add(*createdBy)
		}
	}
	var partIDs []string
	if err := db.NewSelect().Table("conversation_participants").Column("participant_id").
		Where("conversation_id = ? AND participant_type = ? AND left_at IS NULL", conversationID, conversation.MemberActor).
		Scan(ctx, &partIDs); err != nil {
		return nil, errors.Wrap(err, "load participants for audience languages")
	}
	for _, id := range partIDs {
		add(id)
	}
	if len(memberIDs) == 0 {
		return nil, nil
	}
	var langs []string
	if err := db.NewSelect().TableExpr("members AS m").Column("m.language").
		Join("JOIN authz_assignments a ON a.subject_type = 'member' AND a.subject_id = m.id::text AND a.tenant = ?", tenant).
		Where("m.id IN (?) AND m.disabled_at IS NULL AND m.language <> ''", bun.In(memberIDs)).
		Scan(ctx, &langs); err != nil {
		return nil, errors.Wrap(err, "load audience member languages")
	}
	return langs, nil
}

// mergeUniqueLanguages 合并多组语言标签并按 BCP 47 语义去重排序。
func mergeUniqueLanguages(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		for _, raw := range g {
			l := strings.TrimSpace(raw)
			if l == "" {
				continue
			}
			dup := false
			for _, existing := range out {
				if lang.Same(existing, l) {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, l)
			}
		}
	}
	slices.Sort(out)
	return out
}

// lockTTL 是翻译一条消息的锁的有效期，明显长于一次模型调用；lockWait 是等别的任务翻译完同一条消息的最长时间。
const (
	lockTTL  = 3 * time.Minute
	lockWait = 2 * time.Minute
)

// Ensure 确保工作区 tenant 中的消息 itemID 识别过语言、并有 targets 中每一种语言的译文，存为派生内容（conversation.SaveTranslation）。
// 已经有译文、和原文同一种语言、或者判断不出语言的不再翻译；什么都不缺时不调用模型。识别时把发言者常用的语言给模型作参考。
// 按消息加锁：同一条消息的任务（收到时的、补译的、重复的）依次执行，后执行的看到已经翻译好就直接结束。
func (a *Incoming) Ensure(ctx context.Context, tenant, itemID string, targets []string) error {
	if a.translator != nil {
		enabled, err := a.translator.EnabledFor(ctx, tenant)
		if err != nil || !enabled {
			return err
		}
	}
	lk, err := a.locker.Wait(ctx, "translation:"+itemID, lockTTL, lockWait)
	if err != nil {
		return errors.Wrap(err, "lock item for translation")
	}
	defer func() { _ = lk.Release(context.WithoutCancel(ctx)) }()

	it, active, err := loadLatestItemForTranslation(ctx, a.db, tenant, itemID)
	if err != nil || !active {
		return err
	}
	if !it.Translatable() {
		return nil
	}
	missing := conversation.MissingTranslations(it.Derived, targets)
	source, _ := it.Derived["language"].(string)
	if source != "" && len(missing) == 0 {
		return nil
	}
	var translated conversation.Translated
	if source != "" {
		// 已经识别过源语言：只补译缺的语言，不重新识别
		translations, err := a.translator.Translate(ctx, tenant, it, source, missing)
		if errors.Is(err, llm.ErrNotConfigured) || errors.Is(err, llm.ErrBudgetExceeded) {
			slog.WarnContext(ctx, "translation skipped for message", "item_id", it.ID, "tenant_id", tenant, "error", err)
			return nil
		}
		if err != nil {
			return err
		}
		translated.Translations = translations
	} else {
		var usual string
		if it.ActorType == conversation.MemberActor && it.ActorID != "" {
			if err := a.db.NewSelect().Table("members").Column("language").Where("id = ?", it.ActorID).Scan(ctx, &usual); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return errors.Wrap(err, "load author language")
			}
		} else {
			err := a.db.NewRaw(`SELECT COALESCE(NULLIF(ct.language, ''), NULLIF(eg.language, ''), c.language) FROM conversations c
				LEFT JOIN contacts ct ON ct.id = c.contact_id AND ct.tenant_id = c.tenant_id
				LEFT JOIN external_groups eg ON eg.id = c.external_group_id AND eg.tenant_id = c.tenant_id
				WHERE c.id = ? AND c.tenant_id = ?`, it.ConversationID, tenant).Scan(ctx, &usual)
			if err != nil {
				return errors.Wrap(err, "load conversation language")
			}
		}
		detected, translations, err := a.translator.Incoming(ctx, tenant, it, usual, missing)
		if errors.Is(err, llm.ErrNotConfigured) || errors.Is(err, llm.ErrBudgetExceeded) {
			slog.WarnContext(ctx, "translation skipped for incoming message", "item_id", it.ID, "tenant_id", tenant, "error", err)
			return nil
		}
		if err != nil {
			return err
		}
		translated = conversation.Translated{Language: detected, Translations: translations}
	}
	return conversation.SaveTranslation(ctx, a.db, a.down, tenant, it.ID, translated)
}

// loadLatestItemForTranslation 读取待翻译的时间线项并叠加撤回与最新编辑修订：
// 已撤回时返回 active=false；若存在修订记录则用最新正文覆盖 Content.Text。
func loadLatestItemForTranslation(ctx context.Context, db bun.IDB, tenant, itemID string) (*conversation.Item, bool, error) {
	var it conversation.Item
	err := db.NewSelect().Model(&it).Where("id = ? AND tenant_id = ?", itemID, tenant).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errors.Wrap(err, "load timeline item")
	}
	recalled, err := db.NewSelect().Table("message_recalls").Where("item_id = ?", it.ID).Exists(ctx)
	if err != nil {
		return nil, false, errors.Wrap(err, "check message recall before translation")
	}
	if recalled {
		return nil, false, nil
	}
	var revText string
	err = db.NewRaw(`SELECT text FROM message_revisions WHERE item_id = ? ORDER BY revision DESC LIMIT 1`, it.ID).Scan(ctx, &revText)
	if err == nil && revText != "" {
		it.Content.Text = revText
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, errors.Wrap(err, "load latest revision for translation")
	}
	return &it, true, nil
}

// RegisterJobs 在 worker 上登记翻译收到的消息、补译与工单公开进度广播任务。
func RegisterJobs(w *queue.Worker, db *bun.DB, locker *lock.Locker, translator *Translator, down conversation.Downstream) {
	in := NewIncoming(db, locker, translator, down)
	Topic.Handle(w, in.Job)
	FillTopic.Handle(w, in.Fill)
	TicketBroadcastTopic.Handle(w, NewTicketBroadcast(db, locker, translator, down).Job)
}

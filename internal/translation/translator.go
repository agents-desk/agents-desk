package translation

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"
	"golang.org/x/sync/errgroup"

	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/settings"

	"agents-desk/internal/business"
	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/flags"
	"agents-desk/internal/lang"
	"agents-desk/internal/llm"
)

// maxTargetConcurrency 是单次多目标语言翻译的最大并发网关请求数。
const maxTargetConcurrency = 4

// Translator 调用统一翻译网关（POST /v1/translate）识别语言和翻译，按工作区与商务渠道的语气、术语表和会话上下文构造请求。
type Translator struct {
	db             bun.IDB
	llm            *llm.Client
	settings       *settings.Group[Settings]
	businessPolicy *settings.Group[business.Policy]
	features       *feature.Store
}

// NewTranslator 返回翻译器；client 调用平台设置中“翻译”调用类型的统一翻译接口，s 是工作区的翻译设置。
func NewTranslator(db bun.IDB, client *llm.Client, s *settings.Group[Settings]) *Translator {
	return &Translator{db: db, llm: client, settings: s, businessPolicy: business.NewPolicyGroup(db)}
}

// SetBusinessPolicy 绑定共享的工作区商务策略存储组（复用缓存实例）。
func (tr *Translator) SetBusinessPolicy(g *settings.Group[business.Policy]) {
	if g != nil {
		tr.businessPolicy = g
	}
}

// SetFeatures 绑定平台功能开关存储，按工作区检查 AI 翻译功能开关。
func (tr *Translator) SetFeatures(f *feature.Store) {
	tr.features = f
}

// businessPolicyFor 查询会话 conversationID 归属个人商务渠道的通用商务策略；非个人商务渠道时返回 isBusiness=false。
func (tr *Translator) businessPolicyFor(ctx context.Context, tenant, conversationID string) (channel.BusinessPolicy, bool, error) {
	if conversationID == "" {
		return channel.BusinessPolicy{}, false, nil
	}
	var channelID string
	err := tr.db.NewRaw(`SELECT COALESCE(reply_channel_id, channel_id)::text FROM conversations WHERE id = ? AND tenant_id = ?`,
		conversationID, tenant).Scan(ctx, &channelID)
	if errors.Is(err, sql.ErrNoRows) || channelID == "" {
		return channel.BusinessPolicy{}, false, nil
	}
	if err != nil {
		return channel.BusinessPolicy{}, false, errors.Wrap(err, "load conversation channel for business policy")
	}
	ch, err := channel.Find(ctx, tr.db, tenant, channelID)
	if errors.Is(err, channel.ErrNotFound) {
		return channel.BusinessPolicy{}, false, nil
	}
	if err != nil {
		return channel.BusinessPolicy{}, false, err
	}
	if !ch.IsPersonal() {
		return channel.BusinessPolicy{}, false, nil
	}
	return channel.BusinessPolicyOf(ch.Settings), true, nil
}

// Enabled 返回翻译是否可用：平台设置中配置了“翻译”调用类型的模型接口。
func (tr *Translator) Enabled(ctx context.Context) (bool, error) {
	return tr.llm.Configured(ctx, llm.Translation)
}

// EnabledFor 报告工作区 tenantID 是否允许且配置了 AI 翻译能力：先检查平台功能开关，再检查模型配置。
func (tr *Translator) EnabledFor(ctx context.Context, tenantID string) (bool, error) {
	if tr.features != nil && tenantID != "" && !tr.features.Active(ctx, identity.Subject{Tenant: tenantID}, flags.AITranslation) {
		return false, nil
	}
	return tr.Enabled(ctx)
}

// toneToFormality 将工作区翻译语气映射为统一翻译协议的 formality 字段；中性语气返回空值以保持默认路由行为。
func toneToFormality(tone Tone) string {
	switch tone {
	case Friendly:
		return "less"
	case Formal:
		return "more"
	default:
		return ""
	}
}

// glossaryTerms 提取出现在 text 中的工作区术语，转换为发往 /v1/translate 的内联术语表。
// Keep=true 的术语映射为 Source==Target，表示保持原样不翻译；否则匹配目标语言 target 的固定译法。
func glossaryTerms(glossary []Term, text, target string) []llm.TranslateTerm {
	if len(glossary) == 0 || text == "" {
		return nil
	}
	lower := strings.ToLower(text)
	var terms []llm.TranslateTerm
	for _, t := range glossary {
		if t.Term == "" || !strings.Contains(lower, strings.ToLower(t.Term)) {
			continue
		}
		if t.Keep {
			terms = append(terms, llm.TranslateTerm{Source: t.Term, Target: t.Term})
			continue
		}
		if target == "" {
			continue
		}
		for k, v := range t.Translations {
			if v != "" && lang.Same(k, target) {
				terms = append(terms, llm.TranslateTerm{Source: t.Term, Target: v})
				break
			}
		}
	}
	return terms
}

// detectLanguageFromItems 从翻译响应条目中提取首个确定的源语言，并按原文实际文字补全拉丁化脚本标签。
func detectLanguageFromItems(items []llm.TranslateItem, sourceText string) string {
	for _, item := range items {
		tag := strings.TrimSpace(item.DetectedSourceLanguage)
		if tag == "" || strings.EqualFold(tag, conversation.Undetermined) {
			continue
		}
		return withScript(tag, sourceText)
	}
	return conversation.Undetermined
}

// 会话上下文：识别和翻译时带上会话中最近的几条消息作参考，短句、指代和省略据此消歧。
const (
	historyMessages = 6    // 最多带几条
	historyChars    = 1500 // 总长上限（字符），从最近的往前取
	historyEach     = 300  // 每条的长度上限（字符），超出的截断
)

// history 返回会话 conversationID 中序号小于 before 的最近几条消息（对所有人可见、未撤回、合并最新编辑修订的有文字消息），
// 按时间先后每行写成“Customer: ……”或“Support: ……”，直接传给 /v1/translate 的 context 字段。before 为 0 时取最近的。
func (tr *Translator) history(ctx context.Context, tenant, conversationID string, before int64) (string, error) {
	q := tr.db.NewSelect().TableExpr("timeline_items AS t").
		Column("t.actor_type").
		ColumnExpr("COALESCE(rev.text, t.content->>'text', '') AS text").
		Join(`LEFT JOIN LATERAL (
			SELECT mr.text FROM message_revisions mr
			WHERE mr.item_id = t.id ORDER BY mr.revision DESC LIMIT 1
		) rev ON true`).
		Where("t.tenant_id = ? AND t.conversation_id = ? AND t.kind = ? AND t.visibility = ? AND t.actor_type <> ?",
			tenant, conversationID, conversation.Message, conversation.Everyone, conversation.SystemActor).
		Where("NOT EXISTS (SELECT 1 FROM message_deletions md WHERE md.item_id = t.id)").
		Where("COALESCE(rev.text, t.content->>'text', '') <> ''").
		OrderExpr("t.seq DESC").Limit(historyMessages)
	if before > 0 {
		q = q.Where("t.seq < ?", before)
	}
	var rows []struct {
		ActorType conversation.ActorType `bun:"actor_type"`
		Text      string                 `bun:"text"`
	}
	if err := q.Scan(ctx, &rows); err != nil {
		return "", errors.Wrap(err, "load conversation history")
	}
	var lines []string
	total := 0
	for _, row := range rows {
		text := strings.Join(strings.Fields(row.Text), " ")
		if r := []rune(text); len(r) > historyEach {
			text = string(r[:historyEach]) + "…"
		}
		who := "Support"
		if row.ActorType.IsExternal() {
			who = "Customer"
		}
		line := who + ": " + text
		if total+len([]rune(line)) > historyChars {
			break
		}
		total += len([]rune(line))
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "", nil
	}
	slices.Reverse(lines)
	return strings.Join(lines, "\n"), nil
}

// Incoming 识别工作区 tenant 中消息 it 的语言和书写/地区变体，并翻译成 targets 中的每一种语言；targets 为空时只识别。
// usual 是发言者常用的语言（还不知道时为空），作为 speaker_hint 与最近消息上下文一起传给网关。
// 首个目标语言在一次请求中同时完成语种识别与翻译；其余目标语言携带已识别源语言并发调用以命中专用翻译通道。
// 判断不出语言时返回 conversation.Undetermined；模型未配置时返回 llm.ErrNotConfigured。
func (tr *Translator) Incoming(ctx context.Context, tenant string, it *conversation.Item, usual string, targets []string) (string, map[string]string, error) {
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return "", nil, err
	}
	text := it.SourceText()
	earlier, err := tr.history(ctx, tenant, it.ConversationID, it.Seq)
	if err != nil {
		return "", nil, err
	}
	sessionCtx := llm.WithSession(ctx, it.ConversationID)

	// 仅识别源语言，不翻译。
	if len(targets) == 0 {
		resp, err := tr.llm.Translate(sessionCtx, llm.Target{
			Tenant: tenant, Type: "timeline_item", ID: it.ID, Operation: "incoming",
			Meta: map[string]any{"targets": targets},
		}, llm.TranslateRequest{
			Text:        []string{text},
			Context:     earlier,
			SpeakerHint: usual,
		})
		if err != nil {
			return "", nil, err
		}
		return detectLanguageFromItems(resp.Translations, text), map[string]string{}, nil
	}

	// 首个目标语言：一次请求同时完成语种识别与翻译。
	firstTarget := targets[0]
	firstResp, err := tr.llm.Translate(sessionCtx, llm.Target{
		Tenant: tenant, Type: "timeline_item", ID: it.ID, Operation: "incoming",
		Meta: map[string]any{"target": firstTarget, "targets": targets},
	}, llm.TranslateRequest{
		Text:        []string{text},
		TargetLang:  firstTarget,
		Context:     earlier,
		SpeakerHint: usual,
		Terms:       glossaryTerms(s.Glossary, text, firstTarget),
	})
	if err != nil {
		return "", nil, err
	}
	detected := detectLanguageFromItems(firstResp.Translations, text)
	if detected == conversation.Undetermined {
		return conversation.Undetermined, map[string]string{}, nil
	}

	translations := map[string]string{}
	if !lang.Same(detected, firstTarget) {
		if t := strings.TrimSpace(firstResp.Translations[0].Text); t != "" {
			translations[firstTarget] = t
		}
	}

	// 其余目标语言：携带已识别源语言并发调用，使网关优先路由到专用翻译池。
	if len(targets) > 1 {
		var mu sync.Mutex
		g, gctx := errgroup.WithContext(sessionCtx)
		g.SetLimit(maxTargetConcurrency)
		for _, target := range targets[1:] {
			if lang.Same(detected, target) {
				continue
			}
			g.Go(func() error {
				resp, err := tr.llm.Translate(gctx, llm.Target{
					Tenant: tenant, Type: "timeline_item", ID: it.ID, Operation: "incoming",
					Meta: map[string]any{"source": detected, "target": target, "targets": targets},
				}, llm.TranslateRequest{
					Text:       []string{text},
					SourceLang: detected,
					TargetLang: target,
					Context:    earlier,
					Terms:      glossaryTerms(s.Glossary, text, target),
				})
				if err != nil {
					return err
				}
				if t := strings.TrimSpace(resp.Translations[0].Text); t != "" {
					mu.Lock()
					translations[target] = t
					mu.Unlock()
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return "", nil, err
		}
	}
	return detected, translations, nil
}

// Translate 把工作区 tenant 中已知语言为 source 的消息 it 翻译成 targets 中的每一种语言，不重新识别语言，带上最近消息作上下文参考。
// 显式携带 source_lang 以优先命中专用翻译池；模型未配置时返回 llm.ErrNotConfigured。
func (tr *Translator) Translate(ctx context.Context, tenant string, it *conversation.Item, source string, targets []string) (map[string]string, error) {
	if len(targets) == 0 {
		return map[string]string{}, nil
	}
	need := make([]string, 0, len(targets))
	for _, target := range targets {
		if !lang.Same(source, target) {
			need = append(need, target)
		}
	}
	if len(need) == 0 {
		return map[string]string{}, nil
	}
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return nil, err
	}
	text := it.SourceText()
	earlier, err := tr.history(ctx, tenant, it.ConversationID, it.Seq)
	if err != nil {
		return nil, err
	}

	sessionCtx := llm.WithSession(ctx, it.ConversationID)
	translations := map[string]string{}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(sessionCtx)
	g.SetLimit(maxTargetConcurrency)
	for _, target := range need {
		g.Go(func() error {
			resp, err := tr.llm.Translate(gctx, llm.Target{
				Tenant: tenant, Type: "timeline_item", ID: it.ID, Operation: "fill",
				Meta: map[string]any{"source": source, "target": target, "targets": targets},
			}, llm.TranslateRequest{
				Text:       []string{text},
				SourceLang: source,
				TargetLang: target,
				Context:    earlier,
				Terms:      glossaryTerms(s.Glossary, text, target),
			})
			if err != nil {
				return err
			}
			if t := strings.TrimSpace(resp.Translations[0].Text); t != "" {
				mu.Lock()
				translations[target] = t
				mu.Unlock()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return translations, nil
}

// TicketMetaTranslation 是工单标题和描述的一次识别与多目标语言翻译结果。
type TicketMetaTranslation struct {
	Language     string            `json:"language"`
	Titles       map[string]string `json:"titles"`
	Descriptions map[string]string `json:"descriptions"`
}

// TranslateTicketMeta 识别工单标题与描述的源语言，并将其按批量文本翻译成 targets 中的每一种语言。
// knownSource 非空时不重新识别语言，直接按已知源语言补译 targets。
func (tr *Translator) TranslateTicketMeta(ctx context.Context, tenant, ticketID, title, description, knownSource string, targets []string) (*TicketMetaTranslation, error) {
	trimmedTitle := strings.TrimSpace(title)
	trimmedDesc := strings.TrimSpace(description)
	if trimmedTitle == "" && trimmedDesc == "" {
		return &TicketMetaTranslation{Language: conversation.Undetermined, Titles: map[string]string{}, Descriptions: map[string]string{}}, nil
	}
	if knownSource != "" && len(targets) == 0 {
		return &TicketMetaTranslation{Language: knownSource, Titles: map[string]string{}, Descriptions: map[string]string{}}, nil
	}
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return nil, err
	}

	var texts []string
	titleIdx, descIdx := -1, -1
	if trimmedTitle != "" {
		titleIdx = len(texts)
		texts = append(texts, trimmedTitle)
	}
	if trimmedDesc != "" {
		descIdx = len(texts)
		texts = append(texts, trimmedDesc)
	}
	combined := strings.Join(texts, "\n")
	sessionCtx := llm.WithSession(ctx, ticketID)

	// 未知源语言且无目标语言：仅识别语言。
	if knownSource == "" && len(targets) == 0 {
		resp, err := tr.llm.Translate(sessionCtx, llm.Target{
			Tenant: tenant, Type: "ticket", ID: ticketID, Operation: "ticket_meta",
			Meta: map[string]any{"targets": targets},
		}, llm.TranslateRequest{Text: texts})
		if err != nil {
			return nil, err
		}
		return &TicketMetaTranslation{
			Language:     detectLanguageFromItems(resp.Translations, combined),
			Titles:       map[string]string{},
			Descriptions: map[string]string{},
		}, nil
	}

	titles := map[string]string{}
	descs := map[string]string{}
	source := knownSource
	remaining := targets

	applyItems := func(target string, items []llm.TranslateItem) {
		if lang.Same(source, target) {
			return
		}
		if titleIdx >= 0 {
			if v := strings.TrimSpace(items[titleIdx].Text); v != "" {
				titles[target] = v
			}
		}
		if descIdx >= 0 {
			if v := strings.TrimSpace(items[descIdx].Text); v != "" {
				descs[target] = v
			}
		}
	}

	// 未知源语言时，借首个目标语言在一次批量请求中同时识别源语言并翻译标题与描述。
	if source == "" {
		firstTarget := targets[0]
		resp, err := tr.llm.Translate(sessionCtx, llm.Target{
			Tenant: tenant, Type: "ticket", ID: ticketID, Operation: "ticket_meta",
			Meta: map[string]any{"target": firstTarget, "targets": targets},
		}, llm.TranslateRequest{
			Text:       texts,
			TargetLang: firstTarget,
			Terms:      glossaryTerms(s.Glossary, combined, firstTarget),
		})
		if err != nil {
			return nil, err
		}
		source = detectLanguageFromItems(resp.Translations, combined)
		if source == conversation.Undetermined {
			return &TicketMetaTranslation{Language: conversation.Undetermined, Titles: map[string]string{}, Descriptions: map[string]string{}}, nil
		}
		applyItems(firstTarget, resp.Translations)
		remaining = targets[1:]
	}

	var mu sync.Mutex
	g, gctx := errgroup.WithContext(sessionCtx)
	g.SetLimit(maxTargetConcurrency)
	for _, target := range remaining {
		if lang.Same(source, target) {
			continue
		}
		g.Go(func() error {
			resp, err := tr.llm.Translate(gctx, llm.Target{
				Tenant: tenant, Type: "ticket", ID: ticketID, Operation: "ticket_meta",
				Meta: map[string]any{"source": source, "target": target, "targets": targets},
			}, llm.TranslateRequest{
				Text:       texts,
				SourceLang: source,
				TargetLang: target,
				Terms:      glossaryTerms(s.Glossary, combined, target),
			})
			if err != nil {
				return err
			}
			mu.Lock()
			applyItems(target, resp.Translations)
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &TicketMetaTranslation{Language: source, Titles: titles, Descriptions: descs}, nil
}

// TranslateNoteText 识别一段独立备注文本（如联系人长期备注）的源语言并翻译成 targets 中的每一种语言。
// knownSource 非空时不重新识别语言，直接按已知源语言补译 targets。
func (tr *Translator) TranslateNoteText(ctx context.Context, tenant, targetType, targetID, text, knownSource string, targets []string) (string, map[string]string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return conversation.Undetermined, map[string]string{}, nil
	}
	if knownSource != "" && len(targets) == 0 {
		return knownSource, map[string]string{}, nil
	}
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return "", nil, err
	}
	sessionCtx := llm.WithSession(ctx, targetID)

	if knownSource == "" && len(targets) == 0 {
		resp, err := tr.llm.Translate(sessionCtx, llm.Target{
			Tenant: tenant, Type: targetType, ID: targetID, Operation: "note_text",
			Meta: map[string]any{"targets": targets},
		}, llm.TranslateRequest{Text: []string{trimmed}})
		if err != nil {
			return "", nil, err
		}
		return detectLanguageFromItems(resp.Translations, trimmed), map[string]string{}, nil
	}

	translations := map[string]string{}
	source := knownSource
	remaining := targets

	if source == "" {
		firstTarget := targets[0]
		resp, err := tr.llm.Translate(sessionCtx, llm.Target{
			Tenant: tenant, Type: targetType, ID: targetID, Operation: "note_text",
			Meta: map[string]any{"target": firstTarget, "targets": targets},
		}, llm.TranslateRequest{
			Text:       []string{trimmed},
			TargetLang: firstTarget,
			Terms:      glossaryTerms(s.Glossary, trimmed, firstTarget),
		})
		if err != nil {
			return "", nil, err
		}
		source = detectLanguageFromItems(resp.Translations, trimmed)
		if source == conversation.Undetermined {
			return conversation.Undetermined, map[string]string{}, nil
		}
		if !lang.Same(source, firstTarget) {
			if v := strings.TrimSpace(resp.Translations[0].Text); v != "" {
				translations[firstTarget] = v
			}
		}
		remaining = targets[1:]
	}

	var mu sync.Mutex
	g, gctx := errgroup.WithContext(sessionCtx)
	g.SetLimit(maxTargetConcurrency)
	for _, target := range remaining {
		if lang.Same(source, target) {
			continue
		}
		g.Go(func() error {
			resp, err := tr.llm.Translate(gctx, llm.Target{
				Tenant: tenant, Type: targetType, ID: targetID, Operation: "note_text",
				Meta: map[string]any{"source": source, "target": target, "targets": targets},
			}, llm.TranslateRequest{
				Text:       []string{trimmed},
				SourceLang: source,
				TargetLang: target,
				Terms:      glossaryTerms(s.Glossary, trimmed, target),
			})
			if err != nil {
				return err
			}
			if v := strings.TrimSpace(resp.Translations[0].Text); v != "" {
				mu.Lock()
				translations[target] = v
				mu.Unlock()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return "", nil, err
	}
	return source, translations, nil
}

// ReplyText 把成员在工作区 tenant 的会话 conversationID 中写的文字 text 翻译成目标语言 to（不做盲回译）：
// 由统一翻译网关按文本真实语言识别并翻译（将 from 作为 speaker_hint 先验）；若文本为语言中性或已属于目标语言 to，返回 needed=false 与原文。
// 语气按「单次覆盖 -> 商务渠道覆写 -> 工作区商务默认 -> 工作区通用语气」解析并映射为 formality，附带术语表与会话上下文。
func (tr *Translator) ReplyText(ctx context.Context, tenant, conversationID, text, from, to string, toneOverride ...Tone) (string, bool, error) {
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return "", false, err
	}
	chosenTone := s.Tone
	if len(toneOverride) > 0 && toneOverride[0] != "" {
		chosenTone = toneOverride[0]
	} else {
		// 个人商务渠道按「渠道覆写 -> 工作区商务默认语气 -> 工作区通用语气」逐级回退。
		bp, isBiz, err := tr.businessPolicyFor(ctx, tenant, conversationID)
		if err != nil {
			return "", false, err
		}
		if isBiz {
			if bp.TranslationTone != "" {
				chosenTone = Tone(bp.TranslationTone)
			} else if tr.businessPolicy != nil {
				pol, err := tr.businessPolicy.Tenant(tenant).Get(ctx)
				if err != nil {
					return "", false, errors.Wrap(err, "load business policy for tone")
				}
				if pol.DefaultTranslationTone != "" {
					chosenTone = Tone(pol.DefaultTranslationTone)
				}
			}
		}
	}
	earlier, err := tr.history(ctx, tenant, conversationID, 0)
	if err != nil {
		return "", false, err
	}
	replyTarget := llm.Target{
		Tenant: tenant, Type: "conversation", ID: conversationID, Operation: "reply",
		Meta: map[string]any{"from": from, "to": to, "tone": string(chosenTone)},
	}

	resp, err := tr.llm.Translate(llm.WithSession(ctx, conversationID), replyTarget, llm.TranslateRequest{
		Text:        []string{text},
		TargetLang:  to,
		Context:     earlier,
		Formality:   toneToFormality(chosenTone),
		Terms:       glossaryTerms(s.Glossary, text, to),
		SpeakerHint: from,
	})
	if err != nil {
		return "", false, err
	}
	item := resp.Translations[0]
	detected := detectLanguageFromItems(resp.Translations, text)
	if detected == conversation.Undetermined || lang.Same(detected, to) {
		return text, false, nil
	}
	if strings.TrimSpace(item.Text) == "" || strings.TrimSpace(item.Text) == strings.TrimSpace(text) {
		return text, false, nil
	}
	return item.Text, true, nil
}

// Reply 把成员在工作区 tenant 的会话 conversationID 中写的文字 text 翻译成 to，并把译文盲回译为成员语言 from 供其核对。
// 盲回译使用 literal=true 且不传会话上下文，显式携带 source_lang=to、target_lang=from 以直达专用翻译通道。
// 若文本本身已是 to 或无需翻译（needed=false），直接返回原文且跳过盲回译。
func (tr *Translator) Reply(ctx context.Context, tenant, conversationID, text, from, to string, toneOverride ...Tone) (translation, back string, needed bool, err error) {
	translatedText, needed, err := tr.ReplyText(ctx, tenant, conversationID, text, from, to, toneOverride...)
	if err != nil {
		return "", "", false, err
	}
	if !needed {
		return text, "", false, nil
	}
	if from == "" || lang.Same(to, from) {
		return translatedText, "", true, nil
	}

	backTarget := llm.Target{
		Tenant: tenant, Type: "conversation", ID: conversationID, Operation: "back_translate",
		Meta: map[string]any{"from": to, "to": from},
	}
	backResp, err := tr.llm.Translate(llm.WithSession(ctx, conversationID), backTarget, llm.TranslateRequest{
		Text:       []string{translatedText},
		SourceLang: to,
		TargetLang: from,
		Literal:    true,
	})
	if err != nil {
		return "", "", false, err
	}
	return translatedText, backResp.Translations[0].Text, true, nil
}

// TranslateFields 将工作区 tenant 的一组命名短文本字段（如渠道标题、问候语、名片简介、快捷话题）从 source 批量翻译为 targets 中的每一种语言。
// 每个目标语言通过 /v1/translate 的文本数组一次批量完成，复用工作区的翻译语气与术语表；模型未配置时返回 llm.ErrNotConfigured。
func (tr *Translator) TranslateFields(ctx context.Context, tenant, targetType, targetID, source string, targets []string, fields map[string]string) (map[string]map[string]string, error) {
	enabled, err := tr.EnabledFor(ctx, tenant)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, llm.ErrNotConfigured.New()
	}
	if len(targets) == 0 || len(fields) == 0 {
		return map[string]map[string]string{}, nil
	}
	need := make([]string, 0, len(targets))
	for _, target := range targets {
		if !lang.Same(source, target) {
			need = append(need, target)
		}
	}
	if len(need) == 0 {
		return map[string]map[string]string{}, nil
	}
	s, err := tr.settings.Tenant(tenant).Get(ctx)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(fields))
	for k, v := range fields {
		if strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return map[string]map[string]string{}, nil
	}
	slices.Sort(keys)
	texts := make([]string, len(keys))
	for i, k := range keys {
		texts[i] = strings.TrimSpace(fields[k])
	}
	combined := strings.Join(texts, "\n")
	formality := toneToFormality(s.Tone)

	res := make(map[string]map[string]string, len(need))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxTargetConcurrency)
	for _, target := range need {
		g.Go(func() error {
			resp, err := tr.llm.Translate(gctx, llm.Target{
				Tenant: tenant, Type: targetType, ID: targetID, Operation: "translate_fields",
				Meta: map[string]any{"source": source, "target": target, "targets": targets, "fields": keys},
			}, llm.TranslateRequest{
				Text:         texts,
				SourceLang:   source,
				TargetLang:   target,
				Formality:    formality,
				Terms:        glossaryTerms(s.Glossary, combined, target),
				Instructions: "Localize concise, natural customer-facing chat widget copy (titles, greetings, away messages, bio and quick starter prompts).",
			})
			if err != nil {
				return err
			}
			translated := make(map[string]string, len(keys))
			for i, k := range keys {
				if v := strings.TrimSpace(resp.Translations[i].Text); v != "" {
					translated[k] = v
				}
			}
			if len(translated) > 0 {
				mu.Lock()
				res[target] = translated
				mu.Unlock()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return res, nil
}

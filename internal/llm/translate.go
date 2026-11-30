package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
)

const maxTranslateResponseBytes = 4 << 20

// TranslateTerm 是发往统一翻译网关的内联术语映射；Source 与 Target 相同时表示保持原样不翻译。
type TranslateTerm struct {
	Source string `json:"source"` // 原文术语
	Target string `json:"target"` // 目标译法
}

// TranslateRequest 是发往统一翻译网关 POST /v1/translate 的请求参数；model 由网关设置自动填入。
type TranslateRequest struct {
	Text               []string        `json:"text"`                          // 待翻译文本数组（最多 100 条）
	SourceLang         string          `json:"source_lang,omitempty"`         // 源语言 BCP 47；留空时由网关自动识别
	TargetLang         string          `json:"target_lang,omitempty"`         // 目标语言 BCP 47；留空时仅识别源语言
	Context            string          `json:"context,omitempty"`             // 上下文参考（不翻译，用于指代与省略消歧）
	Formality          string          `json:"formality,omitempty"`           // 语气：default | more | less | prefer_more | prefer_less
	ModelType          string          `json:"model_type,omitempty"`          // 路由偏好：latency_optimized | quality_optimized
	Terms              []TranslateTerm `json:"terms,omitempty"`               // 内联术语表
	Literal            bool            `json:"literal,omitempty"`             // 为 true 时执行逐字直译（适合盲回译）
	SpeakerHint        string          `json:"speaker_hint,omitempty"`        // 发言者常用语言先验（如 hi-Latn）
	Instructions       string          `json:"instructions,omitempty"`        // 附加翻译约束
	TagHandling        string          `json:"tag_handling,omitempty"`        // 标签处理：xml | html
	PreserveFormatting *bool           `json:"preserve_formatting,omitempty"` // 是否保留原文格式
}

// TranslateItem 是统一翻译网关响应 translations 中的单条结果。
type TranslateItem struct {
	DetectedSourceLanguage string `json:"detected_source_language"` // 识别或确认的源语言 BCP 47（未知时为 und）
	Text                   string `json:"text"`                     // 译文；无需翻译或仅检测语言时为原文
}

// TranslateUsage 是统一翻译网关响应中的 token 用量与费用。
type TranslateUsage struct {
	PromptTokens     int64   `json:"prompt_tokens"`              // 总输入 token（含缓存命中）
	CachedTokens     int64   `json:"cached_tokens,omitempty"`    // 缓存命中输入 token
	CompletionTokens int64   `json:"completion_tokens"`          // 输出 token
	ReasoningTokens  int64   `json:"reasoning_tokens,omitempty"` // 思考推理 token
	Cost             float64 `json:"cost"`                       // 花费（美元）
}

// TranslateResponse 是统一翻译网关 POST /v1/translate 的响应体。
type TranslateResponse struct {
	Translations []TranslateItem `json:"translations"`    // 与请求 text 一一对应的翻译结果
	Usage        *TranslateUsage `json:"usage,omitempty"` // 本次请求的 token 用量与费用
}

// translateWireRequest 是发往 POST /v1/translate 的完整 JSON 请求体。
type translateWireRequest struct {
	Model string `json:"model"`
	TranslateRequest
}

// Translate 调用统一翻译网关的 POST {base_url}/translate 接口（模型取自平台设置的 Translation 槽位），
// 自动执行工作区预算熔断、透传会话粘性头并记录 llm_calls。
// 网关或翻译模型未配置时返回 ErrNotConfigured，超预算时返回 ErrBudgetExceeded，调用或响应异常时返回 ErrFailed。
func (c *Client) Translate(ctx context.Context, target Target, req TranslateRequest) (*TranslateResponse, error) {
	cfg, hc, err := c.ModelConfig(ctx, Translation)
	if err != nil {
		return nil, err
	}
	var callID string
	callCtx := WithTarget(ctx, target)
	callCtx = context.WithValue(callCtx, callIDCtxKey{}, &callID)

	out, err := doTranslate(callCtx, hc, cfg.BaseURL, cfg.APIKey, cfg.Model, req)
	if err != nil {
		if errors.Is(err, ErrBudgetExceeded) {
			return nil, ErrBudgetExceeded.New()
		}
		// 若传输层已记录 2xx 响应但响应体解码或条数校验失败，将错误回写至同一条 llm_calls 记录。
		if callID != "" && c.db != nil {
			_, _ = c.db.NewUpdate().Model((*Call)(nil)).
				Set("error = ?, updated_at = ?", err.Error(), time.Now().UTC().Truncate(time.Microsecond)).
				Where("id = ? AND error = ''", callID).
				Exec(context.WithoutCancel(ctx))
		}
		return nil, ErrFailed.Wrap(err)
	}
	return out, nil
}

// doTranslate 向统一翻译网关发送 POST {baseURL}/translate 并校验响应条数与请求一一对应。
func doTranslate(ctx context.Context, hc *http.Client, baseURL, apiKey, model string, req TranslateRequest) (*TranslateResponse, error) {
	if len(req.Text) == 0 {
		return &TranslateResponse{Translations: []TranslateItem{}}, nil
	}
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/translate"
	payload, err := json.Marshal(translateWireRequest{
		Model:            model,
		TranslateRequest: req,
	})
	if err != nil {
		return nil, errors.Wrap(err, "marshal translate request")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.Wrap(err, "build translate request")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(apiKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := hc.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTranslateResponseBytes))
	if err != nil {
		return nil, errors.Wrap(err, "read translate response")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("translate gateway %s", formatHTTPStatusError(resp.StatusCode, resp.Status, raw))
	}

	var out TranslateResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.Wrap(err, "decode translate response")
	}
	if len(out.Translations) != len(req.Text) {
		return nil, errors.Newf("translate response count mismatch: got %d, want %d", len(out.Translations), len(req.Text))
	}
	return &out, nil
}

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-tenon/tenon/v2/errorx"
)

var (
	// ErrGatewayRequired 是拉取模型或测试模型时未填写网关地址。
	ErrGatewayRequired = errorx.Define(errorx.InvalidArgument, "llm.gateway_required")
	// ErrModelRequired 是测试模型时未填写逻辑模型名。
	ErrModelRequired = errorx.Define(errorx.InvalidArgument, "llm.model_required")
	// ErrInvalidCallType 是测试模型时传入了未知的业务调用类型。
	ErrInvalidCallType = errorx.Define(errorx.InvalidArgument, "llm.invalid_call_type")
)

const (
	listModelsTimeout    = 15 * time.Second
	maxModelsBodyBytes   = 4 << 20
	maxErrorPreviewRunes = 500
)

// GatewayProbe 是拉取模型列表或执行模型探针时提交的统一模型网关连接参数。
type GatewayProbe struct {
	BaseURL string `json:"base_url" maxLength:"500" pattern:"^(https?://\\S+)?$" doc:"统一模型网关地址，http:// 或 https:// 开头，例如 https://gateway.example.com/v1"`
	APIKey  string `json:"api_key,omitempty" maxLength:"500" format:"password" doc:"网关密钥（Virtual Key），可选"`
}

// GatewayModel 是从统一模型网关拉取到的单个可用模型信息。
type GatewayModel struct {
	ID      string `json:"id"`                 // 模型名（填入各调用类型输入框的值）
	OwnedBy string `json:"owned_by,omitempty"` // 所属方或提供方标识
	Type    string `json:"type,omitempty"`     // 网关返回的模型类型（若有）
}

// ListGatewayModelsInput 是从网关拉取模型列表的请求体。
type ListGatewayModelsInput struct {
	Body GatewayProbe
}

// ListGatewayModelsResult 是从网关拉取模型列表的诊断结果。
type ListGatewayModelsResult struct {
	OK         bool           `json:"ok"`                   // 请求网关 /models 是否成功
	DurationMS int            `json:"duration_ms"`          // 本次拉取耗时（毫秒）
	Models     []GatewayModel `json:"models"`               // 网关返回的可用模型列表（按 ID 排序）
	Error      string         `json:"error,omitempty"`      // 失败时的网关或网络错误详情
	RequestID  string         `json:"request_id,omitempty"` // 网关返回的请求 ID
}

// ListGatewayModelsOutput 是拉取网关模型列表接口的响应。
type ListGatewayModelsOutput struct {
	Body ListGatewayModelsResult
}

// ListGatewayModels 调用 OpenAI 兼容网关的 GET {base_url}/models 拉取可用模型列表。
type ListGatewayModels struct {
	http *http.Client
}

// NewListGatewayModels 返回拉取网关模型列表的动作；h 为用于请求模型网关的 HTTP 客户端。
func NewListGatewayModels(h *http.Client) *ListGatewayModels {
	return &ListGatewayModels{http: h}
}

// Handle 使用传入的网关地址与密钥拉取可用模型列表。网关地址为空时返回 ErrGatewayRequired；
// 连通性、鉴权或响应异常以结构化结果返回，供管理员端直接展示诊断信息。
func (a *ListGatewayModels) Handle(ctx context.Context, gw GatewayProbe) (ListGatewayModelsResult, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(gw.BaseURL), "/")
	if baseURL == "" {
		return ListGatewayModelsResult{}, ErrGatewayRequired.New(errorx.Field("base_url"))
	}

	probeCtx, cancel := context.WithTimeout(ctx, listModelsTimeout)
	defer cancel()

	endpoint := baseURL + "/models"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ListGatewayModelsResult{
			OK:     false,
			Models: []GatewayModel{},
			Error:  err.Error(),
		}, nil
	}
	req.Header.Set("Accept", "application/json")
	if apiKey := strings.TrimSpace(gw.APIKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	hc := a.http
	if hc == nil {
		hc = &http.Client{}
	}

	start := time.Now()
	resp, err := hc.Do(req)
	durationMS := int(time.Since(start).Milliseconds())
	if err != nil {
		slog.WarnContext(ctx, "list gateway models failed", "endpoint", endpoint, "duration_ms", durationMS, "error", err)
		return ListGatewayModelsResult{
			OK:         false,
			DurationMS: durationMS,
			Models:     []GatewayModel{},
			Error:      formatProbeError(err),
		}, nil
	}
	defer resp.Body.Close()

	reqID := gatewayRequestID(resp.Header)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelsBodyBytes))
	if readErr != nil {
		slog.WarnContext(ctx, "read gateway models body failed", "endpoint", endpoint, "duration_ms", durationMS, "request_id", reqID, "error", readErr)
		return ListGatewayModelsResult{
			OK:         false,
			DurationMS: durationMS,
			Models:     []GatewayModel{},
			Error:      readErr.Error(),
			RequestID:  reqID,
		}, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := formatHTTPStatusError(resp.StatusCode, resp.Status, body)
		slog.WarnContext(ctx, "gateway models returned non-2xx", "endpoint", endpoint, "status", resp.StatusCode, "duration_ms", durationMS, "request_id", reqID, "error", errMsg)
		return ListGatewayModelsResult{
			OK:         false,
			DurationMS: durationMS,
			Models:     []GatewayModel{},
			Error:      errMsg,
			RequestID:  reqID,
		}, nil
	}

	var payload struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
			Type    string `json:"type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		errMsg := fmt.Sprintf("invalid JSON response: %v", err)
		slog.WarnContext(ctx, "decode gateway models failed", "endpoint", endpoint, "duration_ms", durationMS, "request_id", reqID, "error", err)
		return ListGatewayModelsResult{
			OK:         false,
			DurationMS: durationMS,
			Models:     []GatewayModel{},
			Error:      errMsg,
			RequestID:  reqID,
		}, nil
	}

	seen := make(map[string]struct{}, len(payload.Data))
	models := make([]GatewayModel, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		models = append(models, GatewayModel{
			ID:      id,
			OwnedBy: strings.TrimSpace(item.OwnedBy),
			Type:    strings.TrimSpace(item.Type),
		})
	}
	slices.SortFunc(models, func(x, y GatewayModel) int {
		return strings.Compare(x.ID, y.ID)
	})

	slog.InfoContext(ctx, "listed gateway models", "endpoint", endpoint, "count", len(models), "duration_ms", durationMS, "request_id", reqID)
	return ListGatewayModelsResult{
		OK:         true,
		DurationMS: durationMS,
		Models:     models,
		RequestID:  reqID,
	}, nil
}

// HTTP 处理 POST /settings/model/models。
func (a *ListGatewayModels) HTTP(ctx context.Context, in *ListGatewayModelsInput) (*ListGatewayModelsOutput, error) {
	res, err := a.Handle(ctx, in.Body)
	if err != nil {
		return nil, err
	}
	return &ListGatewayModelsOutput{Body: res}, nil
}

// gatewayRequestID 优先读取 OmiRouter 请求 ID，缺失时回退标准 X-Request-Id。
func gatewayRequestID(h http.Header) string {
	if h == nil {
		return ""
	}
	if id := strings.TrimSpace(h.Get("X-Omirouter-Request-Id")); id != "" {
		return id
	}
	return strings.TrimSpace(h.Get("X-Request-Id"))
}

// formatHTTPStatusError 将网关非 2xx 响应格式化为简洁可读的错误文本。
func formatHTTPStatusError(code int, status string, body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return fmt.Sprintf("HTTP %s", status)
	}
	// 优先提取常见 OpenAI / OmiRouter 错误结构中的 message 字段，同时保留状态码。
	var envelope struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		if msg := strings.TrimSpace(envelope.Error.Message); msg != "" {
			return fmt.Sprintf("HTTP %d: %s", code, truncateRunes(msg, maxErrorPreviewRunes))
		}
		if msg := strings.TrimSpace(envelope.Message); msg != "" {
			return fmt.Sprintf("HTTP %d: %s", code, truncateRunes(msg, maxErrorPreviewRunes))
		}
	}
	return fmt.Sprintf("HTTP %d: %s", code, truncateRunes(trimmed, maxErrorPreviewRunes))
}

// formatProbeError 规范化探测过程中的网络与协议错误，保留原始报错细节并按长度截断。
func formatProbeError(err error) string {
	return truncateRunes(strings.TrimSpace(err.Error()), maxErrorPreviewRunes)
}

// truncateRunes 按 Unicode 字符数截断长字符串，超出上限时附带省略号。
func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "…"
}

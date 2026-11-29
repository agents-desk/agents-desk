package llm

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-tenon/tenon/v2/ai"
	"github.com/go-tenon/tenon/v2/ai/openai"
	"github.com/go-tenon/tenon/v2/errorx"
)

const (
	testModelTimeout       = 25 * time.Second
	maxDetailPreviewRunes  = 80
	maxProbeErrBodyBytes   = 64 << 10
	silentWAVSampleRate    = 16000
	silentWAVDurationMilli = 250
)

// TestModelRequest 是测试单个业务调用类型模型的请求体。
type TestModelRequest struct {
	Gateway  GatewayProbe `json:"gateway" doc:"要测试的统一模型网关连接"`
	CallType CallType     `json:"call_type" doc:"要测试的业务调用类型"`
	Model    string       `json:"model" minLength:"1" maxLength:"200" doc:"该调用类型对应的逻辑模型名"`
}

// TestModelInput 是模型测试接口的输入。
type TestModelInput struct {
	Body TestModelRequest
}

// TestModelResult 是单次模型探针测试的诊断结果。
type TestModelResult struct {
	OK         bool     `json:"ok"`                   // 探针调用是否成功
	CallType   CallType `json:"call_type"`            // 测试的调用类型
	Model      string   `json:"model"`                // 测试的模型名
	DurationMS int      `json:"duration_ms"`          // 本次探针耗时（毫秒）
	Detail     string   `json:"detail,omitempty"`     // 成功时的简短结果回显
	Error      string   `json:"error,omitempty"`      // 失败时的网关或上游错误详情
	RequestID  string   `json:"request_id,omitempty"` // 网关返回的请求 ID
}

// TestModelOutput 是模型测试接口的响应。
type TestModelOutput struct {
	Body TestModelResult
}

// TestModel 按调用类型发起与业务协议一致的最小探针请求，验证网关连通性、模型映射和协议兼容性。
// 探针不写入 llm_calls 表，不触发工作区预算熔断。
type TestModel struct {
	http *http.Client
}

// NewTestModel 返回模型探测动作；h 为用于请求模型网关的 HTTP 客户端。
func NewTestModel(h *http.Client) *TestModel {
	return &TestModel{http: h}
}

// Handle 使用传入的网关和模型名执行对应调用类型的最小探针。
// 缺少网关地址或模型名时返回校验错误；远端探测失败以结构化结果返回，供管理员排查配置问题。
func (a *TestModel) Handle(ctx context.Context, req TestModelRequest) (TestModelResult, error) {
	baseURL := strings.TrimSpace(req.Gateway.BaseURL)
	if baseURL == "" {
		return TestModelResult{}, ErrGatewayRequired.New(errorx.Field("gateway.base_url"))
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return TestModelResult{}, ErrModelRequired.New(errorx.Field("model"))
	}

	probeCtx, cancel := context.WithTimeout(ctx, testModelTimeout)
	defer cancel()

	// 包装底层 Transport，捕获网关响应头中的请求 ID，不落库 llm_calls。
	baseClient := a.http
	if baseClient == nil {
		baseClient = &http.Client{}
	}
	baseTransport := baseClient.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	capture := &requestIDCaptureTransport{base: baseTransport}
	hc := &http.Client{
		Transport:     capture,
		CheckRedirect: baseClient.CheckRedirect,
	}

	oa := openai.New(ai.ModelConfig{
		Model:      model,
		BaseURL:    baseURL,
		APIKey:     strings.TrimSpace(req.Gateway.APIKey),
		MaxRetries: -1, // 探针立即暴露失败，不重复重试
	}, openai.WithHTTPClient(hc))

	start := time.Now()
	var detail string
	var err error
	switch req.CallType {
	case Chat:
		var reply string
		reply, err = oa.Complete(probeCtx, ai.CompleteRequest{
			Messages:  []ai.Message{{Role: ai.RoleUser, Content: "Reply with OK."}},
			MaxTokens: 64,
		})
		if err == nil {
			detail = truncateRunes(strings.TrimSpace(reply), maxDetailPreviewRunes)
		}
	case FastRouter:
		var reply string
		reply, err = oa.Complete(probeCtx, ai.CompleteRequest{
			Messages:        []ai.Message{{Role: ai.RoleUser, Content: "Reply with OK."}},
			MaxTokens:       32,
			ReasoningEffort: "none",
		})
		if err == nil {
			detail = truncateRunes(strings.TrimSpace(reply), maxDetailPreviewRunes)
		}
	case Translation:
		// 复现翻译业务的真实请求参数：关闭思考 + 严格 JSON Schema 输出。
		temp := 0.2
		var out struct {
			Text string `json:"text"`
		}
		out, err = ai.CompleteJSON[struct {
			Text string `json:"text"`
		}](probeCtx, oa, ai.CompleteRequest{
			Messages: []ai.Message{
				{Role: ai.RoleSystem, Content: "Translate the user text into Simplified Chinese and return JSON matching the schema."},
				{Role: ai.RoleUser, Content: "Hello"},
			},
			Temperature:     &temp,
			ReasoningEffort: "none",
			JSONSchema: &ai.JSONSchema{
				Name:   "translation_probe",
				Strict: true,
				Schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"text": map[string]any{"type": "string"},
					},
					"required":             []string{"text"},
					"additionalProperties": false,
				},
			},
		})
		if err == nil {
			detail = truncateRunes(strings.TrimSpace(out.Text), maxDetailPreviewRunes)
		}
	case Embedding:
		var vecs [][]float32
		vecs, err = oa.Embed(probeCtx, ai.EmbedRequest{
			Inputs:  []ai.Content{ai.Text("hello")},
			Purpose: ai.ForQuery,
		})
		if err == nil {
			if len(vecs) == 0 || len(vecs[0]) == 0 {
				err = fmt.Errorf("empty embedding vector returned")
			} else {
				detail = fmt.Sprintf("%d dim", len(vecs[0]))
			}
		}
	case Rerank:
		var ranked []ai.Ranked
		ranked, err = oa.Rerank(probeCtx, ai.Text("refund"), []ai.Content{
			ai.Text("refund policy"),
			ai.Text("weather forecast"),
		}, 1)
		if err == nil {
			if len(ranked) == 0 {
				err = fmt.Errorf("empty rerank results returned")
			} else {
				detail = fmt.Sprintf("#%d (%.3f)", ranked[0].Index, ranked[0].Score)
			}
		}
	case Transcribe:
		var text string
		text, err = oa.Transcribe(probeCtx, ai.TranscriptionRequest{
			Audio: ai.Media{Data: buildSilentWAV(), MIME: "audio/wav"},
		})
		if err == nil {
			detail = truncateRunes(strings.TrimSpace(text), maxDetailPreviewRunes)
		}
	default:
		return TestModelResult{}, ErrInvalidCallType.New(errorx.Field("call_type"))
	}

	durationMS := int(time.Since(start).Milliseconds())
	reqID, statusCode, statusText, errBody := capture.Snapshot()
	if err != nil {
		errMsg := formatProbeError(err)
		if statusCode >= 400 {
			errMsg = formatHTTPStatusError(statusCode, statusText, errBody)
		}
		slog.WarnContext(ctx, "model probe failed", "call_type", req.CallType, "model", model, "duration_ms", durationMS, "request_id", reqID, "error", errMsg)
		return TestModelResult{
			OK:         false,
			CallType:   req.CallType,
			Model:      model,
			DurationMS: durationMS,
			Error:      errMsg,
			RequestID:  reqID,
		}, nil
	}

	slog.InfoContext(ctx, "model probe succeeded", "call_type", req.CallType, "model", model, "duration_ms", durationMS, "request_id", reqID)
	return TestModelResult{
		OK:         true,
		CallType:   req.CallType,
		Model:      model,
		DurationMS: durationMS,
		Detail:     detail,
		RequestID:  reqID,
	}, nil
}

// HTTP 处理 POST /settings/model/test。
func (a *TestModel) HTTP(ctx context.Context, in *TestModelInput) (*TestModelOutput, error) {
	res, err := a.Handle(ctx, in.Body)
	if err != nil {
		return nil, err
	}
	return &TestModelOutput{Body: res}, nil
}

// requestIDCaptureTransport 在透传 HTTP 请求的同时记录最后一次响应中的网关请求 ID 与非 2xx 错误体。
type requestIDCaptureTransport struct {
	base       http.RoundTripper
	mu         sync.Mutex
	id         string
	statusCode int
	statusText string
	errBody    []byte
}

// RoundTrip 实现 http.RoundTripper，记录网关返回的请求 ID 与失败响应正文并还原 Body 给调用方。
func (t *requestIDCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if resp != nil {
		id := gatewayRequestID(resp.Header)
		var errBody []byte
		if resp.StatusCode >= 400 && resp.Body != nil {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProbeErrBodyBytes))
			_ = resp.Body.Close()
			if readErr == nil {
				errBody = raw
			}
			resp.Body = io.NopCloser(bytes.NewReader(raw))
		}
		t.mu.Lock()
		if id != "" {
			t.id = id
		}
		t.statusCode = resp.StatusCode
		t.statusText = resp.Status
		t.errBody = errBody
		t.mu.Unlock()
	}
	return resp, err
}

// Snapshot 返回捕获到的网关请求 ID 与最后一次响应的状态和错误体。
func (t *requestIDCaptureTransport) Snapshot() (reqID string, statusCode int, statusText string, errBody []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.id, t.statusCode, t.statusText, t.errBody
}

// buildSilentWAV 构造一段 16kHz 16-bit 单声道的合法静音 WAV 音频，供语音识别接口连通性探针使用。
func buildSilentWAV() []byte {
	const (
		numChannels   = 1
		bitsPerSample = 16
		bytesPerSamp  = bitsPerSample / 8
	)
	numSamples := silentWAVSampleRate * silentWAVDurationMilli / 1000
	dataSize := numSamples * numChannels * bytesPerSamp
	buf := make([]byte, 44+dataSize)

	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16) // PCM fmt chunk size
	binary.LittleEndian.PutUint16(buf[20:22], 1)  // PCM format
	binary.LittleEndian.PutUint16(buf[22:24], numChannels)
	binary.LittleEndian.PutUint32(buf[24:28], silentWAVSampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], silentWAVSampleRate*numChannels*bytesPerSamp)
	binary.LittleEndian.PutUint16(buf[32:34], numChannels*bytesPerSamp)
	binary.LittleEndian.PutUint16(buf[34:36], bitsPerSample)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	return buf
}

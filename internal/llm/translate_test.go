package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agents-desk/internal/apptest"
	"agents-desk/internal/llm"
	"agents-desk/internal/tenant"
)

// TestClientTranslate 验证统一翻译客户端：POST /v1/translate 请求与会话头、网关路由/计量响应头落库 llm_calls、
// 响应条数不匹配回写错误以及工作区预算熔断。
func TestClientTranslate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "TransAlpha", Slug: "trans-alpha", OwnerEmail: "owner@ta.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0: 正常 1: 条数不匹配 2: HTTP 503
	var gotPath, gotAuth, gotSession string
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotSession = r.Header.Get("X-Omirouter-Session")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotPayload)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Omirouter-Request-Id", "req-tr-1")
		switch mode.Load() {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"translations": []any{},
			})
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded"}}`))
		default:
			w.Header().Set("X-Omirouter-Cost", "0.00025")
			w.Header().Set("X-Omirouter-Prompt-Tokens", "180")
			w.Header().Set("X-Omirouter-Cached-Tokens", "64")
			w.Header().Set("X-Omirouter-Completion-Tokens", "40")
			w.Header().Set("X-Omirouter-Model", "hy-mt3-pro")
			w.Header().Set("X-Omirouter-Route-Reason", "dedicated:direct_pair")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"translations": []any{
					map[string]any{"detected_source_language": "zh-CN", "text": "Refund processed"},
				},
				"usage": map[string]any{
					"prompt_tokens":     180,
					"cached_tokens":     64,
					"completion_tokens": 40,
					"cost":              0.00025,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)

	group := llm.NewGroup(env.DB, env.Crypt)
	client := llm.NewClient(env.DB, group, srv.Client())

	// 未配置时返回 ErrNotConfigured。
	if _, err := client.Translate(ctx, llm.Target{Tenant: tn.ID, Operation: "reply"}, llm.TranslateRequest{
		Text: []string{"退款已处理"}, TargetLang: "en",
	}); !errors.Is(err, llm.ErrNotConfigured) {
		t.Fatalf("未配置时应返回 ErrNotConfigured，实际：%v", err)
	}

	if err := llm.NewSaveSettings(env.DB, group).Handle(ctx, apptest.Admin, llm.Settings{
		Gateway:       llm.Gateway{BaseURL: srv.URL + "/v1", APIKey: "sk-tr"},
		Models:        llm.Models{Translation: "auto-translate"},
		DefaultBudget: llm.Budget{DailyCostUSD: 0.0002},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 正常翻译调用：校验路径、鉴权头、会话头、请求体以及 llm_calls 计量与路由元数据落库。
	resp, err := client.Translate(llm.WithSession(ctx, "conv-123"), llm.Target{
		Tenant: tn.ID, Type: "conversation", ID: "conv-123", Operation: "reply",
		Meta: map[string]any{"to": "en"},
	}, llm.TranslateRequest{
		Text:       []string{"退款已处理"},
		SourceLang: "zh-CN",
		TargetLang: "en",
		Literal:    true,
		Terms:      []llm.TranslateTerm{{Source: "AgentsDesk", Target: "AgentsDesk"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Translations) != 1 || resp.Translations[0].Text != "Refund processed" || resp.Translations[0].DetectedSourceLanguage != "zh-CN" {
		t.Fatalf("翻译结果异常：%+v", resp)
	}
	if gotPath != "/v1/translate" || gotAuth != "Bearer sk-tr" || gotSession != "conv-123" {
		t.Fatalf("请求头或路径异常：path=%s auth=%s session=%s", gotPath, gotAuth, gotSession)
	}
	if gotPayload["model"] != "auto-translate" || gotPayload["literal"] != true {
		t.Fatalf("请求体字段异常：%+v", gotPayload)
	}

	var call llm.Call
	if err := env.DB.NewSelect().Model(&call).Where("target_id = ?", "conv-123").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if call.CallType != llm.Translation || call.Model != "auto-translate" || call.RequestID != "req-tr-1" ||
		call.PromptTokens != 180 || call.CachedTokens != 64 || call.CompletionTokens != 40 ||
		call.Cost == nil || *call.Cost != 0.00025 || call.Error != "" ||
		call.Meta["routed_model"] != "hy-mt3-pro" || call.Meta["route_reason"] != "dedicated:direct_pair" {
		t.Fatalf("llm_calls 落库异常：%+v", call)
	}

	// 2. 达到工作区每日预算上限（0.00025 >= 0.0002）后熔断，不发起上游请求。
	if _, err := client.Translate(ctx, llm.Target{Tenant: tn.ID, Operation: "reply"}, llm.TranslateRequest{
		Text: []string{"第二条"}, TargetLang: "en",
	}); !errors.Is(err, llm.ErrBudgetExceeded) {
		t.Fatalf("超预算应返回 ErrBudgetExceeded，实际：%v", err)
	}

	// 取消预算上限，验证条数不匹配与 503 错误回写 llm_calls.error。
	if err := llm.NewSaveSettings(env.DB, group).Handle(ctx, apptest.Admin, llm.Settings{
		Gateway: llm.Gateway{BaseURL: srv.URL + "/v1", APIKey: "sk-tr"},
		Models:  llm.Models{Translation: "auto-translate"},
	}); err != nil {
		t.Fatal(err)
	}

	mode.Store(1)
	if _, err := client.Translate(ctx, llm.Target{Tenant: tn.ID, Type: "conversation", ID: "conv-mismatch", Operation: "reply"}, llm.TranslateRequest{
		Text: []string{"一条"}, TargetLang: "en",
	}); !errors.Is(err, llm.ErrFailed) {
		t.Fatalf("条数不匹配应返回 ErrFailed，实际：%v", err)
	}
	var mismatchCall llm.Call
	if err := env.DB.NewSelect().Model(&mismatchCall).Where("target_id = ?", "conv-mismatch").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mismatchCall.Error, "mismatch") {
		t.Fatalf("条数不匹配错误应回写 llm_calls.error：%+v", mismatchCall)
	}

	mode.Store(2)
	if _, err := client.Translate(ctx, llm.Target{Tenant: tn.ID, Type: "conversation", ID: "conv-503", Operation: "reply"}, llm.TranslateRequest{
		Text: []string{"一条"}, TargetLang: "en",
	}); !errors.Is(err, llm.ErrFailed) {
		t.Fatalf("503 应返回 ErrFailed，实际：%v", err)
	}
}

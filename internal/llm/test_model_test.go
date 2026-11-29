package llm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/outbound/outboundtest"

	"agents-desk/internal/llm"
)

func TestListGatewayModels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing base url", func(t *testing.T) {
		t.Parallel()
		act := llm.NewListGatewayModels(outboundtest.New(t).Client())
		_, err := act.Handle(ctx, llm.GatewayProbe{})
		if !errors.Is(err, llm.ErrGatewayRequired) {
			t.Fatalf("期望 ErrGatewayRequired，实际：%v", err)
		}
	})

	t.Run("success deduplicated and sorted", func(t *testing.T) {
		t.Parallel()
		fake := outboundtest.New(t)
		fake.On("GET https://gw.example.com/v1/models").Reply(
			outboundtest.JSON(http.StatusOK, map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "translate-fast", "owned_by": "omirouter", "type": "chat"},
					{"id": "chat-pro", "owned_by": "omirouter"},
					{"id": "translate-fast", "owned_by": "dup"},
					{"id": "  "},
				},
			}).Header("X-Omirouter-Request-Id", "req-models-1"),
		)

		act := llm.NewListGatewayModels(fake.Client())
		res, err := act.Handle(ctx, llm.GatewayProbe{
			BaseURL: "https://gw.example.com/v1/",
			APIKey:  "sk-secret-key",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.RequestID != "req-models-1" {
			t.Fatalf("结果异常：%+v", res)
		}
		if len(res.Models) != 2 || res.Models[0].ID != "chat-pro" || res.Models[1].ID != "translate-fast" || res.Models[1].Type != "chat" {
			t.Fatalf("模型列表未去重排序：%+v", res.Models)
		}
		sent := fake.Sent("GET https://gw.example.com/v1/models")
		if len(sent) != 1 || sent[0].Header.Get("Authorization") != "Bearer sk-secret-key" {
			t.Fatalf("鉴权请求头缺失：%v", sent)
		}
	})

	t.Run("gateway 401 error", func(t *testing.T) {
		t.Parallel()
		fake := outboundtest.New(t)
		fake.On("GET https://gw.example.com/v1/models").Reply(
			outboundtest.JSON(http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"message": "invalid virtual key"},
			}).Header("X-Omirouter-Request-Id", "req-unauth"),
		)

		act := llm.NewListGatewayModels(fake.Client())
		res, err := act.Handle(ctx, llm.GatewayProbe{BaseURL: "https://gw.example.com/v1", APIKey: "bad"})
		if err != nil {
			t.Fatal(err)
		}
		if res.OK || res.RequestID != "req-unauth" || !strings.Contains(res.Error, "invalid virtual key") {
			t.Fatalf("期望返回 401 错误详情：%+v", res)
		}
	})

	t.Run("network error surfaced", func(t *testing.T) {
		t.Parallel()
		fake := outboundtest.New(t)
		fake.On("GET https://gw.example.com/v1/models").Reply(outboundtest.Fail(errors.New("dial tcp: connection refused")))

		act := llm.NewListGatewayModels(fake.Client())
		res, err := act.Handle(ctx, llm.GatewayProbe{BaseURL: "https://gw.example.com/v1"})
		if err != nil {
			t.Fatal(err)
		}
		if res.OK || !strings.Contains(res.Error, "connection refused") {
			t.Fatalf("期望透传原始网络错误：%+v", res)
		}
	})
}

func TestTestModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("validation errors", func(t *testing.T) {
		t.Parallel()
		act := llm.NewTestModel(outboundtest.New(t).Client())
		if _, err := act.Handle(ctx, llm.TestModelRequest{CallType: llm.Chat, Model: "m"}); !errors.Is(err, llm.ErrGatewayRequired) {
			t.Fatalf("期望 ErrGatewayRequired，实际：%v", err)
		}
		if _, err := act.Handle(ctx, llm.TestModelRequest{
			Gateway:  llm.GatewayProbe{BaseURL: "https://gw.example.com/v1"},
			CallType: llm.Chat,
		}); !errors.Is(err, llm.ErrModelRequired) {
			t.Fatalf("期望 ErrModelRequired，实际：%v", err)
		}
		if _, err := act.Handle(ctx, llm.TestModelRequest{
			Gateway:  llm.GatewayProbe{BaseURL: "https://gw.example.com/v1"},
			CallType: llm.CallType("unknown"),
			Model:    "m",
		}); !errors.Is(err, llm.ErrInvalidCallType) {
			t.Fatalf("期望 ErrInvalidCallType，实际：%v", err)
		}
	})

	t.Run("all six call types succeed", func(t *testing.T) {
		t.Parallel()
		var translationBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Omirouter-Request-Id", "req-probe-ok")
			switch r.URL.Path {
			case "/v1/chat/completions":
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				switch body["model"] {
				case "translate-fast":
					translationBody = body
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []any{map[string]any{"message": map[string]any{"content": `{"text":"你好"}`}}},
					})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []any{map[string]any{"message": map[string]any{"content": "OK"}}},
					})
				}
			case "/v1/embeddings":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{"index": 0, "embedding": []float32{0.1, 0.2, 0.3, 0.4}}},
				})
			case "/v1/rerank":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []any{map[string]any{"index": 0, "relevance_score": 0.912}},
				})
			case "/v1/audio/transcriptions":
				_ = json.NewEncoder(w).Encode(map[string]any{"text": ""})
			default:
				http.Error(w, "not found: "+r.URL.Path, http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		act := llm.NewTestModel(srv.Client())
		gw := llm.GatewayProbe{BaseURL: srv.URL + "/v1", APIKey: "sk-probe"}
		cases := []struct {
			callType   llm.CallType
			model      string
			wantDetail string
		}{
			{llm.Chat, "chat-pro", "OK"},
			{llm.FastRouter, "router-fast", "OK"},
			{llm.Translation, "translate-fast", "你好"},
			{llm.Embedding, "embed-large", "4 dim"},
			{llm.Rerank, "rerank-v3", "#0 (0.912)"},
			{llm.Transcribe, "whisper-1", ""},
		}
		for _, tc := range cases {
			res, err := act.Handle(ctx, llm.TestModelRequest{Gateway: gw, CallType: tc.callType, Model: tc.model})
			if err != nil {
				t.Fatalf("%s 意外返回错误：%v", tc.callType, err)
			}
			if !res.OK || res.RequestID != "req-probe-ok" || res.Detail != tc.wantDetail {
				t.Fatalf("%s 结果不匹配：%+v", tc.callType, res)
			}
		}
		// 确认翻译探针与生产翻译请求一致：带 reasoning_effort="none" 和 strict json_schema。
		if translationBody["reasoning_effort"] != "none" {
			t.Fatalf("翻译探针缺少 reasoning_effort=none：%+v", translationBody)
		}
		rf, _ := translationBody["response_format"].(map[string]any)
		if rf == nil || rf["type"] != "json_schema" {
			t.Fatalf("翻译探针缺少 json_schema：%+v", translationBody)
		}
	})

	t.Run("gateway 400 error surfaced to admin", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Omirouter-Request-Id", "req-no-provider")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_request","message":"模型 deepseek-flash 没有可用的供应商","type":"invalid_request_error"}`))
		}))
		t.Cleanup(srv.Close)

		act := llm.NewTestModel(srv.Client())
		res, err := act.Handle(ctx, llm.TestModelRequest{
			Gateway:  llm.GatewayProbe{BaseURL: srv.URL + "/v1", APIKey: "sk-probe"},
			CallType: llm.Translation,
			Model:    "deepseek-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.OK || res.RequestID != "req-no-provider" || !strings.Contains(res.Error, "没有可用的供应商") {
			t.Fatalf("期望透传网关错误与请求 ID：%+v", res)
		}
	})
}

func TestModelProbeRoutesAuth(t *testing.T) {
	t.Parallel()

	router := chi.NewRouter()
	api := rest.New(router, rest.Options{
		Title: "test", Version: "0.1.0", BasePath: "/",
		Accounts: identity.Accounts{"platform_admin": nil},
		Validate: func(_ context.Context, token string) (identity.Subject, error) {
			switch token {
			case "admin-manage":
				return identity.Subject{Type: "platform_admin", ID: "1", Permissions: []string{"platform-settings:manage"}}, nil
			case "admin-readonly":
				return identity.Subject{Type: "platform_admin", ID: "2"}, nil
			default:
				return identity.Subject{}, errors.New("bad token")
			}
		},
	})
	fake := outboundtest.New(t)
	fake.On("GET https://gw.example.com/v1/models").Reply(
		outboundtest.JSON(http.StatusOK, map[string]any{"data": []map[string]any{{"id": "m1"}}}),
	)
	llm.RegisterRoutes(api, api.RequireToken("platform-settings:manage"), nil, nil, fake.Client())

	doReq := func(path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 未登录返回 401，无权限返回 403，有权限返回 200。
	if rec := doReq("/settings/model/models", "", `{"base_url":"https://gw.example.com/v1"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录期望 401，实际 %d", rec.Code)
	}
	if rec := doReq("/settings/model/test", "admin-readonly", `{"gateway":{"base_url":"https://gw.example.com/v1"},"call_type":"chat","model":"m1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("无权限期望 403，实际 %d", rec.Code)
	}
	if rec := doReq("/settings/model/models", "admin-manage", `{"base_url":"https://gw.example.com/v1"}`); rec.Code != http.StatusOK {
		t.Fatalf("有权限期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

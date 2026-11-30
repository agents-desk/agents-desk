package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/config"
	"github.com/go-tenon/tenon/v2/lock"
	"github.com/go-tenon/tenon/v2/lock/pglock"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/realtime"
	"github.com/go-tenon/tenon/v2/sheet/exports"

	"agents-desk/internal/apptest"
	"agents-desk/internal/business"
	"agents-desk/internal/flags"
	"agents-desk/internal/llm"
	"agents-desk/internal/platformsettings"
	"agents-desk/internal/telegram"
	"agents-desk/internal/translation"
)

// testAppOption 自定义测试用 App 实例的配置或可选依赖。
type testAppOption func(*App)

// withTestConfig 覆盖测试用 App 的默认配置。
func withTestConfig(cfg Config) testAppOption {
	return func(a *App) { a.cfg = cfg }
}

// withTestHub 为测试用 App 绑定实时广播中心，并同步重建渠道连接器注册表。
func withTestHub(hub *broadcast.Hub) testAppOption {
	return func(a *App) {
		a.infra.hub = hub
		a.channels.registry = buildChannelRegistry(hub, a.auth.crypt, a.infra.files, a.channels.telegram, nil, nil)
	}
}

// withTestPresence 为测试用 App 绑定在线成员状态存储。
func withTestPresence(p realtime.PresenceStore) testAppOption {
	return func(a *App) { a.infra.presence = p }
}

// withTestTelegram 为测试用 App 绑定 Telegram Bot API 客户端，并同步重建渠道连接器注册表。
func withTestTelegram(c *telegram.Client) testAppOption {
	return func(a *App) {
		a.channels.telegram = c
		a.channels.registry = buildChannelRegistry(a.infra.hub, a.auth.crypt, a.infra.files, c, nil, nil)
	}
}

// newTestApp 基于临时测试库 env 构造装配完整的测试 App。
func newTestApp(env *apptest.Env, opts ...testAppOption) *App {
	cfg := config.Default[Config]()
	cfg.HTTP.PublicURL = "http://localhost:8081"
	tokens := apitoken.Config{Lifetime: time.Hour, IdleTimeout: time.Hour}
	ops := operation.New(env.DB)
	exporter := exports.New(env.DB, ops, env.Files)
	a := &App{
		cfg: cfg,
		infra: infraDeps{
			db:          env.DB,
			locker:      lock.New(pglock.New(env.DB)),
			files:       env.Files,
			ops:         ops,
			exporter:    exporter,
			defaultDisk: env.Disk,
			localDisk:   env.Disk,
		},
		auth: authDeps{
			roles:         env.Roles,
			adminLogins:   env.AdminLogins,
			adminTokens:   apitoken.NewStore(env.DB, tokens),
			memberLogins:  env.MemberLogins,
			memberTokens:  apitoken.NewStore(env.DB, tokens),
			contactTokens: apitoken.NewStore(env.DB, tokens),
			crypt:         env.Crypt,
		},
		settings: settingsDeps{
			general:        platformsettings.NewGeneralGroup(env.DB),
			attachments:    platformsettings.NewAttachmentsGroup(env.DB),
			llm:            llm.NewGroup(env.DB, env.Crypt),
			translation:    translation.NewGroup(env.DB),
			businessPolicy: business.NewPolicyGroup(env.DB),
			features:       flags.NewStore(env.DB),
		},
		channels: channelDeps{
			registry: buildChannelRegistry(nil, env.Crypt, env.Files, nil, nil, nil),
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	a.down = a.buildDownstream()
	return a
}

// response 是一次请求的结果：状态码、错误码和响应体。
type response struct {
	status  int
	code    string
	body    string
	cookie  *http.Cookie
	cookies []*http.Cookie
}

// call 向 h 发送请求，cookie 非空时带上它。
func call(h http.Handler, method, path, body string, cookie *http.Cookie) response {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &problem)
	r := response{status: rec.Code, code: problem.Code, body: rec.Body.String(), cookies: rec.Result().Cookies()}
	if len(r.cookies) > 0 {
		r.cookie = r.cookies[0]
	}
	return r
}

// roleID 返回工作区 slug 中名为 name 的角色的 ID，cookie 是有 members:manage 权限的成员。
func roleID(t *testing.T, h http.Handler, slug, name string, cookie *http.Cookie) string {
	t.Helper()
	r := call(h, "GET", "/t/"+slug+"/api/roles?name="+url.QueryEscape(name), "", cookie)
	var p struct{ Items []struct{ ID, Name string } }
	_ = json.Unmarshal([]byte(r.body), &p)
	for _, item := range p.Items {
		if item.Name == name {
			return item.ID
		}
	}
	t.Fatalf("找不到工作区 %s 中的角色 %s：%d %s", slug, name, r.status, r.body)
	return ""
}

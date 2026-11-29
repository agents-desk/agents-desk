package platformsettings

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/mail"
	"github.com/go-tenon/tenon/v2/settings"

	"agents-desk/internal/file"
)

// TestMailDeps 携带测试邮件发送接口所需的登录域与邮件模板依赖。
type TestMailDeps struct {
	Logins    *login.Realm
	Templates *mail.Templates
}

// RegisterRoutes 注册平台常规设置、邮件服务设置、测试邮件与附件策略接口，并通过 api.Settings 声明常规与邮件表单。
// requireManage 要求 platform-settings:manage 权限；files 用于确认和替换平台 Logo 文件；serverMaxUpload 为服务器单文件硬顶。
func RegisterRoutes(api *rest.API, requireManage func(*huma.Operation), db *bun.DB, general *settings.Group[General], mailGroup *settings.Group[Mail], attachments *settings.Group[file.AttachmentPolicy], files *filesystem.Service, serverMaxUpload filesystem.ByteSize, testDeps ...TestMailDeps) {
	route := func(id, method, path, summary string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Tags: []string{"settings"}}
		requireManage(&op)
		return op
	}
	var td TestMailDeps
	if len(testDeps) > 0 {
		td = testDeps[0]
	}
	rest.Register(api, route("general-settings-get", http.MethodGet, "/settings/general", "读取常规设置"), NewGetGeneral(general).HTTP)
	rest.Register(api, route("general-settings-update", http.MethodPut, "/settings/general", "保存常规设置"), NewSaveGeneral(db, general, files).HTTP)
	rest.Register(api, route("mail-settings-get", http.MethodGet, "/settings/mail", "读取邮件服务设置"), NewGetMail(mailGroup).HTTP)
	rest.Register(api, route("mail-settings-update", http.MethodPut, "/settings/mail", "保存邮件服务设置"), NewSaveMail(db, mailGroup).HTTP)
	rest.Register(api, route("mail-settings-test", http.MethodPost, "/settings/mail/test", "发送测试邮件"), NewTestMail(general, mailGroup, td.Logins, td.Templates).HTTP)
	rest.Register(api, route("attachments-settings-get", http.MethodGet, "/settings/attachments", "读取附件设置"), NewGetAttachments(attachments, serverMaxUpload).HTTP)
	rest.Register(api, route("attachments-settings-update", http.MethodPut, "/settings/attachments", "保存附件设置"), NewSaveAttachments(db, attachments, serverMaxUpload).HTTP)

	api.Settings(rest.Settings{
		Name:   "general",
		Get:    "general-settings-get",
		Update: "general-settings-update",
	})
	api.Settings(rest.Settings{
		Name:   "mail",
		Get:    "mail-settings-get",
		Update: "mail-settings-update",
	})
}

// RegisterPublicRoutes 注册免登录的平台公开信息接口（GET /site），供管理端与工作区端读取平台名称、Logo 与生效附件限制。
func RegisterPublicRoutes(api *rest.API, general *settings.Group[General], attachments *settings.Group[file.AttachmentPolicy], files *filesystem.Service, serverMaxUpload filesystem.ByteSize) {
	op := huma.Operation{
		OperationID: "site-get",
		Method:      http.MethodGet,
		Path:        "/site",
		Summary:     "读取平台公开信息",
		Tags:        []string{"site"},
	}
	rest.Public()(&op)
	rest.Register(api, op, NewGetPublicSite(general, attachments, files, serverMaxUpload).HTTP)
}

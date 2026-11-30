// Command agents-desk 是应用的入口：serve 运行 HTTP 服务、队列 worker 与定时任务，migrate 管理数据库迁移，admin 管理平台管理员，
// health 供 systemd 等存活探针使用，openapi、routes、client 供 go tool tenon 生成文档和客户端。
package main

import (
	// 程序内嵌时区数据：校验成员选的时区时，不依赖服务器（例如容器镜像）中有没有系统的时区文件。
	_ "time/tzdata"

	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/i18n"

	"agents-desk/internal/bootstrap"
	"agents-desk/locales"
)

func main() {
	// 命令失败时，业务错误按应用的翻译文件显示提示和错误码。
	command.Execute(bootstrap.Root(), command.Languages(i18n.MustNew("zh-CN", locales.FS)))
}

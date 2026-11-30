package bootstrap

import (
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/database/migrate"
	"github.com/go-tenon/tenon/v2/doctor"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/s3"
	"github.com/go-tenon/tenon/v2/frontend"
	"github.com/go-tenon/tenon/v2/mcpx/opsmcp"
	"github.com/go-tenon/tenon/v2/queue"

	"agents-desk/internal/conversation"
	"agents-desk/migrations"
)

// doctor 返回运行环境自检分组：数据库、迁移、队列（数据表与 NATS/JetStream）以及默认文件存储。
// doctor 命令和管理后台的 /admin/api/system/doctor 接口共用这一份检查定义。
func (a *App) doctor() []doctor.Group {
	groups := []doctor.Group{
		database.Doctor(a.infra.db),
		migrate.Doctor(a.infra.db, migrations.FS),
		queue.Doctor(a.infra.db, a.infra.nc),
	}
	if a.infra.defaultDisk != nil {
		groups = append(groups, filesystem.Doctor(a.infra.defaultDisk))
	}
	if a.infra.s3Disk != nil {
		if origin := frontend.Origin(a.cfg.HTTP.PublicURL); origin != "" {
			groups = append(groups, s3.Doctor(a.infra.s3Disk, origin))
		} else {
			groups = append(groups, s3.Doctor(a.infra.s3Disk))
		}
	}
	opsDB := a.infra.opsDB
	if opsDB == nil {
		opsDB = a.infra.db
	}
	if opsDB != nil {
		groups = append(groups, opsmcp.Doctor(opsDB))
	}
	groups = append(groups, conversation.VideoThumbDoctor())
	return groups
}

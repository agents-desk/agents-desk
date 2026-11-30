// Package bootstrap 装配应用的配置、基础设施、运行部分（HTTP、队列 worker、定时任务）与命令行入口。
package bootstrap

import (
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/hashing"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/imgproxy"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/natsx"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/schedule"
	"github.com/go-tenon/tenon/v2/telemetry"
)

// Config 是应用的配置：config/app.yaml。
type Config struct {
	HTTP         httpx.Config      `yaml:"http"`
	Logs         logging.Config    `yaml:"logs"`
	Telemetry    telemetry.Config  `yaml:"telemetry"`
	Database     database.Config   `yaml:"database"`
	OpsDSN       string            `yaml:"ops_dsn"` // 可选：只读排障数据库连接串（建议使用 pg_read_all_data 角色）；留空时复用主库并在只读事务中执行
	NATS         natsx.Config      `yaml:"nats"`
	Queue        queue.Config      `yaml:"queue"`
	Crypt        crypt.Config      `yaml:"crypt"`
	Hashing      hashing.Config    `yaml:"hashing"`
	AdminToken   apitoken.Config   `yaml:"admin_token"`   // 平台管理员登录 token 的有效期
	MemberToken  apitoken.Config   `yaml:"member_token"`  // 工作区成员登录 token 的有效期
	ContactToken apitoken.Config   `yaml:"contact_token"` // 客户在聊天插件中的令牌的有效期
	Filesystem   filesystem.Config `yaml:"filesystem"`    // 上传的文件（头像、附件等）：本地目录或 S3
	Imgproxy     imgproxy.Config   `yaml:"imgproxy"`      // 图片缩略图服务，未配置 url 时返回原图地址
	Schedule     schedule.Config   `yaml:"schedule"`      // 定时任务
	DevServers   map[string]string `yaml:"dev_servers"`   // 各前端开发服务器的地址，按前端的名称（apps 中的目录名）；只在 tenon dev 时有值，它把地址写入 .tenon/dev.yaml，页面请求转给对应的开发服务器
}

// SetDefaults 给出开发时的对外地址与默认遥测服务名。
func (c *Config) SetDefaults() {
	if c.HTTP.PublicURL == "" {
		c.HTTP.PublicURL = "http://localhost:8081"
	}
	if c.Telemetry.Service == "" {
		c.Telemetry.Service = "agents-desk"
	}
}

// Validate 要求配置对外地址，格式由 httpx.Config.Validate 检查。
func (c Config) Validate() error {
	_, err := c.HTTP.BaseURL()
	return err
}

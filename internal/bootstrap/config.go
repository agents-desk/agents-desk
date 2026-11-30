// Package bootstrap 装配应用的配置、基础设施、运行部分（HTTP、队列 worker、定时任务）与命令行入口。
package bootstrap

import (
	"net/netip"
	"time"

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

// Config 是应用的根配置；代码默认值面向生产环境，开发环境覆盖写在 config/app.yaml。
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

// SetDefaults 填充生产环境推荐的默认值；各实例专属项（对外地址、数据库与 NATS 连接串、应用密钥和文件磁盘）在配置文件中显式提供。
// Telemetry.Service 保持留空，由 telemetry 包按远端可执行文件名自动推导实例服务名。
func (c *Config) SetDefaults() {
	c.HTTP.Addr = "127.0.0.1:8081"
	c.HTTP.DrainDelay = 8 * time.Second
	c.HTTP.ReadTimeout = 120 * time.Second
	c.HTTP.WriteTimeout = 60 * time.Second
	c.HTTP.ClientIP.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	c.HTTP.AccessLog.Disabled = true

	c.Database.MaxConns = 25
	c.Database.SlowQuery = 500 * time.Millisecond

	c.Queue.Stream = "agents_desk_jobs"

	c.AdminToken = apitoken.Config{
		Lifetime:            12 * time.Hour,
		IdleTimeout:         2 * time.Hour,
		RememberIdleTimeout: 2 * time.Hour,
	}
	c.MemberToken = apitoken.Config{
		Lifetime:            720 * time.Hour,
		IdleTimeout:         168 * time.Hour,
		RememberIdleTimeout: 168 * time.Hour,
	}
	c.ContactToken = apitoken.Config{
		Lifetime:            8760 * time.Hour,
		IdleTimeout:         2160 * time.Hour,
		RememberIdleTimeout: 2160 * time.Hour,
	}

	c.Filesystem.MaxUploadSize = 256 * filesystem.MiB
}

// Validate 要求配置对外地址，格式由 httpx.Config.Validate 检查。
func (c Config) Validate() error {
	_, err := c.HTTP.BaseURL()
	return err
}

package bootstrap

import (
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/config"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/filesystem"
)

// TestConfigDefaults 检查代码层默认配置为生产环境推荐值，且对外地址与遥测服务名保持留空。
func TestConfigDefaults(t *testing.T) {
	t.Parallel()

	cfg := config.Default[Config]()
	if cfg.HTTP.Addr != "127.0.0.1:8081" {
		t.Errorf("http.addr = %q, want 127.0.0.1:8081", cfg.HTTP.Addr)
	}
	if cfg.HTTP.PublicURL != "" {
		t.Errorf("http.public_url = %q, want empty", cfg.HTTP.PublicURL)
	}
	if cfg.HTTP.DrainDelay != 8*time.Second {
		t.Errorf("http.drain_delay = %s, want 8s", cfg.HTTP.DrainDelay)
	}
	if cfg.HTTP.ReadTimeout != 120*time.Second {
		t.Errorf("http.read_timeout = %s, want 120s", cfg.HTTP.ReadTimeout)
	}
	if cfg.HTTP.WriteTimeout != 60*time.Second {
		t.Errorf("http.write_timeout = %s, want 60s", cfg.HTTP.WriteTimeout)
	}
	wantV4, wantV6 := netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")
	if len(cfg.HTTP.ClientIP.TrustedProxies) != 2 ||
		cfg.HTTP.ClientIP.TrustedProxies[0] != wantV4 ||
		cfg.HTTP.ClientIP.TrustedProxies[1] != wantV6 {
		t.Errorf("http.client_ip.trusted_proxies = %v, want [%s %s]", cfg.HTTP.ClientIP.TrustedProxies, wantV4, wantV6)
	}
	if !cfg.HTTP.AccessLog.Disabled {
		t.Errorf("http.access_log.disabled = false, want true")
	}
	if cfg.Logs.Level != slog.LevelInfo {
		t.Errorf("logs.level = %s, want info", cfg.Logs.Level)
	}
	if cfg.Telemetry.Service != "" {
		t.Errorf("telemetry.service = %q, want empty", cfg.Telemetry.Service)
	}
	if cfg.Database.MaxConns != 25 || cfg.Database.SlowQuery != 500*time.Millisecond {
		t.Errorf("database = {max_conns:%d, slow_query:%s}, want {25, 500ms}", cfg.Database.MaxConns, cfg.Database.SlowQuery)
	}
	if cfg.Queue.Stream != "agents_desk_jobs" {
		t.Errorf("queue.stream = %q, want agents_desk_jobs", cfg.Queue.Stream)
	}
	wantAdmin := apitoken.Config{Lifetime: 12 * time.Hour, IdleTimeout: 2 * time.Hour, RememberIdleTimeout: 2 * time.Hour}
	if cfg.AdminToken != wantAdmin {
		t.Errorf("admin_token = %+v, want %+v", cfg.AdminToken, wantAdmin)
	}
	wantMember := apitoken.Config{Lifetime: 720 * time.Hour, IdleTimeout: 168 * time.Hour, RememberIdleTimeout: 168 * time.Hour}
	if cfg.MemberToken != wantMember {
		t.Errorf("member_token = %+v, want %+v", cfg.MemberToken, wantMember)
	}
	wantContact := apitoken.Config{Lifetime: 8760 * time.Hour, IdleTimeout: 2160 * time.Hour, RememberIdleTimeout: 2160 * time.Hour}
	if cfg.ContactToken != wantContact {
		t.Errorf("contact_token = %+v, want %+v", cfg.ContactToken, wantContact)
	}
	if cfg.Filesystem.MaxUploadSize != 256*filesystem.MiB {
		t.Errorf("filesystem.max_upload_size = %s, want 256MiB", cfg.Filesystem.MaxUploadSize)
	}
}

// TestConfigValidateRequiresPublicURL 检查生产配置缺少 http.public_url 时校验报错。
func TestConfigValidateRequiresPublicURL(t *testing.T) {
	t.Parallel()

	p := filepath.Join(t.TempDir(), "prod.yaml")
	content := strings.Join([]string{
		"database:",
		"  dsn: postgres://user:pass@127.0.0.1:5432/app?sslmode=disable",
		"nats:",
		"  url: nats://127.0.0.1:4222",
		"crypt:",
		"  key: " + crypt.GenerateKey(),
		"filesystem:",
		"  default_disk: local",
		"  disks:",
		"    local:",
		"      root: /opt/agents-desk/storage/files",
		"      public_url: /storage",
	}, "\n")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load[Config](p)
	if err == nil || !strings.Contains(err.Error(), "public_url") {
		t.Fatalf("config.Load error = %v, want public_url validation error", err)
	}
}

// TestDeployExampleConfigSingleFile 检查生产单文件模板填写真实密钥后可独立通过校验，并保留全部生产推荐默认值。
func TestDeployExampleConfigSingleFile(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "example", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	replaced := strings.ReplaceAll(string(raw), "replace-with-openssl-rand-base64-32", crypt.GenerateKey())
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(replaced), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load[Config](p)
	if err != nil {
		t.Fatalf("load deploy/example/config.yaml: %v", err)
	}
	if cfg.HTTP.Addr != "127.0.0.1:8081" {
		t.Errorf("http.addr = %q, want 127.0.0.1:8081", cfg.HTTP.Addr)
	}
	if cfg.HTTP.PublicURL != "https://example.com" {
		t.Errorf("http.public_url = %q, want https://example.com", cfg.HTTP.PublicURL)
	}
	if !cfg.HTTP.AccessLog.Disabled {
		t.Errorf("http.access_log.disabled = false, want true")
	}
	if cfg.AdminToken.Lifetime != 12*time.Hour || cfg.ContactToken.Lifetime != 8760*time.Hour {
		t.Errorf("tokens = {admin:%s, contact:%s}, want {12h, 8760h}", cfg.AdminToken.Lifetime, cfg.ContactToken.Lifetime)
	}
	if cfg.Filesystem.DefaultDisk != "s3" || cfg.Filesystem.MaxUploadSize != 256*filesystem.MiB {
		t.Errorf("filesystem = {disk:%q, max:%s}, want {s3, 256MiB}", cfg.Filesystem.DefaultDisk, cfg.Filesystem.MaxUploadSize)
	}
	if cfg.Telemetry.Service != "" {
		t.Errorf("telemetry.service = %q, want empty", cfg.Telemetry.Service)
	}
}

// TestDevConfigOverridesProductionDefaults 检查 config/app.yaml 仅覆盖开发环境差异项，并继承生产默认业务参数。
func TestDevConfigOverridesProductionDefaults(t *testing.T) {
	for _, k := range []string{"APP_URL", "LOG_LEVEL", "DATABASE_URL", "NATS_URL", "QUEUE_STREAM", "FILES_DISK", "FILES_ROOT"} {
		t.Setenv(k, "")
	}
	t.Setenv("APP_KEY", crypt.GenerateKey())

	cfg, err := config.Load[Config](filepath.Join("..", "..", "config", "app.yaml"))
	if err != nil {
		t.Fatalf("load config/app.yaml: %v", err)
	}
	if cfg.HTTP.Addr != ":8081" {
		t.Errorf("http.addr = %q, want :8081", cfg.HTTP.Addr)
	}
	if cfg.HTTP.PublicURL != "http://localhost:8081" {
		t.Errorf("http.public_url = %q, want http://localhost:8081", cfg.HTTP.PublicURL)
	}
	if cfg.HTTP.AccessLog.Disabled {
		t.Errorf("http.access_log.disabled = true, want false")
	}
	if cfg.Filesystem.DefaultDisk != "local" || cfg.Filesystem.Disks.Local.Root != "storage/files" {
		t.Errorf("filesystem.local = {disk:%q, root:%q}, want {local, storage/files}", cfg.Filesystem.DefaultDisk, cfg.Filesystem.Disks.Local.Root)
	}
	if cfg.HTTP.DrainDelay != 8*time.Second || cfg.AdminToken.Lifetime != 12*time.Hour || cfg.Filesystem.MaxUploadSize != 256*filesystem.MiB {
		t.Errorf("inherited production defaults mismatch: drain=%s admin=%s max=%s", cfg.HTTP.DrainDelay, cfg.AdminToken.Lifetime, cfg.Filesystem.MaxUploadSize)
	}
}

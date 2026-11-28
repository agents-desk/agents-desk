-- +goose Up
CREATE TABLE blocked_ips (
    id         uuid PRIMARY KEY,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    tenant_id  uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    cidr       inet NOT NULL,
    reason     text NOT NULL DEFAULT '',
    created_by uuid
);

CREATE UNIQUE INDEX blocked_ips_tenant_cidr_unique ON blocked_ips (tenant_id, cidr);
CREATE INDEX blocked_ips_tenant_created_idx ON blocked_ips (tenant_id, created_at DESC);

COMMENT ON TABLE blocked_ips IS '工作区访客 IP 与网段黑名单';
COMMENT ON COLUMN blocked_ips.id IS '黑名单规则唯一标识';
COMMENT ON COLUMN blocked_ips.created_at IS '创建时间';
COMMENT ON COLUMN blocked_ips.updated_at IS '更新时间';
COMMENT ON COLUMN blocked_ips.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN blocked_ips.cidr IS '封禁的单 IP 或 CIDR 网段';
COMMENT ON COLUMN blocked_ips.reason IS '封禁原因说明';
COMMENT ON COLUMN blocked_ips.created_by IS '创建该规则的工作区成员 ID';

-- +goose Down
DROP TABLE blocked_ips;

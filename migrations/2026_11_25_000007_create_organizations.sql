-- +goose Up
CREATE TABLE organizations (
    id          uuid PRIMARY KEY,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    tenant_id   uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name        text NOT NULL,
    domain      text NOT NULL DEFAULT '',
    external_id text NOT NULL DEFAULT '',
    notes       text NOT NULL DEFAULT '',
    attributes  jsonb NOT NULL DEFAULT '{}'
);

CREATE UNIQUE INDEX organizations_tenant_name ON organizations (tenant_id, lower(name));
CREATE UNIQUE INDEX organizations_tenant_external_id ON organizations (tenant_id, external_id) WHERE external_id <> '';
CREATE INDEX organizations_tenant_created ON organizations (tenant_id, created_at DESC, id DESC);

COMMENT ON TABLE organizations IS '客户公司/组织：按客户主体聚合联系人和外部协作群的企业实体';
COMMENT ON COLUMN organizations.id IS '主键';
COMMENT ON COLUMN organizations.created_at IS '创建时间';
COMMENT ON COLUMN organizations.updated_at IS '更新时间';
COMMENT ON COLUMN organizations.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN organizations.name IS '组织名称（同一工作区内不区分大小写唯一）';
COMMENT ON COLUMN organizations.domain IS '组织主域名（如 acme.com）';
COMMENT ON COLUMN organizations.external_id IS '业务系统的外部客户编号（非空时同一工作区内唯一）';
COMMENT ON COLUMN organizations.notes IS '组织备注信息';
COMMENT ON COLUMN organizations.attributes IS '组织的扩展属性（JSON 对象）';

-- +goose Down
DROP TABLE organizations;

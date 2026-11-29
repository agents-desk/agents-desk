-- +goose Up
ALTER TABLE authz_roles ADD COLUMN code text NOT NULL DEFAULT '';
COMMENT ON COLUMN authz_roles.code IS '可选的稳定程序标识，在同一租户内非空唯一，自定义角色为空';

ALTER TABLE authz_roles DROP CONSTRAINT authz_roles_tenant_name_unique;
CREATE UNIQUE INDEX authz_roles_tenant_name_unique ON authz_roles (tenant, name) WHERE name <> '';
CREATE UNIQUE INDEX authz_roles_tenant_code_unique ON authz_roles (tenant, code) WHERE code <> '';

-- +goose Down
DROP INDEX authz_roles_tenant_code_unique;
DROP INDEX authz_roles_tenant_name_unique;
ALTER TABLE authz_roles ADD CONSTRAINT authz_roles_tenant_name_unique UNIQUE (tenant, name);
ALTER TABLE authz_roles DROP COLUMN code;

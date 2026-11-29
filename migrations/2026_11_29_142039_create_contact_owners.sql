-- +goose Up
CREATE TABLE contact_owners (
    tenant_id  uuid NOT NULL REFERENCES tenants (id),
    contact_id uuid NOT NULL REFERENCES contacts (id) ON DELETE CASCADE,
    member_id  uuid NOT NULL REFERENCES members (id) ON DELETE CASCADE,
    is_primary boolean NOT NULL DEFAULT false,
    source     text NOT NULL CHECK (source IN ('channel', 'manual', 'handover')),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (contact_id, member_id)
);

CREATE UNIQUE INDEX contact_owners_primary_uniq ON contact_owners (contact_id) WHERE is_primary = true;
CREATE INDEX contact_owners_tenant_member ON contact_owners (tenant_id, member_id, contact_id);

-- 按历史个人商务渠道的身份记录回填归属关系，每个联系人最早建联的成员设为主负责人
WITH ranked AS (
    SELECT
        ci.tenant_id,
        ci.contact_id,
        ch.owner_member_id AS member_id,
        MIN(ci.created_at) AS first_at,
        ROW_NUMBER() OVER (PARTITION BY ci.contact_id ORDER BY MIN(ci.created_at) ASC, ch.owner_member_id ASC) AS rn
    FROM contact_identities ci
    JOIN channels ch ON ch.id = ci.channel_id AND ch.tenant_id = ci.tenant_id
    WHERE ch.owner_member_id IS NOT NULL
    GROUP BY ci.tenant_id, ci.contact_id, ch.owner_member_id
)
INSERT INTO contact_owners (tenant_id, contact_id, member_id, is_primary, source, created_at)
SELECT tenant_id, contact_id, member_id, (rn = 1), 'channel', first_at
FROM ranked
ON CONFLICT (contact_id, member_id) DO NOTHING;

COMMENT ON TABLE contact_owners IS '联系人的归属成员关系：与自然人档案、通信渠道和会话参与正交，用于商务联系人归属、筛选与工作交接';
COMMENT ON COLUMN contact_owners.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN contact_owners.contact_id IS '关联的联系人 ID';
COMMENT ON COLUMN contact_owners.member_id IS '归属的工作区成员 ID';
COMMENT ON COLUMN contact_owners.is_primary IS '是否为主负责人，同一联系人最多一位主负责人';
COMMENT ON COLUMN contact_owners.source IS '归属建立来源：channel（个人商务渠道自动建联）、manual（手动设置）或 handover（工作交接）';
COMMENT ON COLUMN contact_owners.created_at IS '建立归属关系的时间';

-- +goose Down
DROP TABLE contact_owners;

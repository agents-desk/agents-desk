-- +goose Up
-- 1. 为 contacts 增加正交关系域集合 audiences，并按原 kind、渠道域与会话域无损迁移历史数据
ALTER TABLE contacts
    ADD COLUMN audiences text[] NOT NULL DEFAULT ARRAY['customer']::text[];

UPDATE contacts c
SET audiences = CASE
    WHEN c.kind = 'internal' THEN ARRAY['internal']::text[]
    ELSE COALESCE(
        (
            SELECT ARRAY(
                SELECT aud
                FROM (
                    SELECT DISTINCT ch.audience AS aud
                    FROM contact_identities ci
                    JOIN channels ch ON ch.id = ci.channel_id AND ch.tenant_id = ci.tenant_id
                    WHERE ci.tenant_id = c.tenant_id AND ci.contact_id = c.id
                      AND ch.audience IN ('customer', 'partner', 'internal')
                    UNION
                    SELECT DISTINCT conv.audience AS aud
                    FROM conversations conv
                    WHERE conv.tenant_id = c.tenant_id AND conv.contact_id = c.id
                      AND conv.audience IN ('customer', 'partner', 'internal')
                    UNION
                    SELECT 'customer'::text AS aud
                    WHERE c.external_user_id <> ''
                ) s
                ORDER BY CASE aud WHEN 'customer' THEN 1 WHEN 'partner' THEN 2 ELSE 3 END
            )
        ),
        ARRAY['customer']::text[]
    )
END;

UPDATE contacts
SET audiences = ARRAY['customer']::text[]
WHERE cardinality(audiences) = 0;

ALTER TABLE contacts
    ADD CONSTRAINT contacts_audiences_valid
        CHECK (cardinality(audiences) > 0 AND audiences <@ ARRAY['customer', 'partner', 'internal']::text[]);

DROP INDEX IF EXISTS contacts_tenant_kind;
ALTER TABLE contacts DROP COLUMN kind;

CREATE INDEX contacts_audiences_gin ON contacts USING GIN (audiences);

COMMENT ON TABLE contacts IS '联系人：与工作区沟通的自然人档案，关系域由 audiences 表示，强认证身份由 external_user_id/member_id 表示';
COMMENT ON COLUMN contacts.audiences IS '联系人的业务关系域集合（customer 客户、partner 商务、internal 内部员工），可多值并存';

-- 2. 为 contact_identities 增加强身份认证标记 verified
ALTER TABLE contact_identities
    ADD COLUMN verified boolean NOT NULL DEFAULT false;

UPDATE contact_identities ci
SET verified = true
FROM contacts c
WHERE c.id = ci.contact_id AND c.tenant_id = ci.tenant_id AND c.external_user_id <> '';

COMMENT ON COLUMN contact_identities.verified IS '该渠道身份是否经过强身份认证（如 HMAC 签名、网关绑定）';

-- 3. 迁移已有联系人保存视图中的 kind 筛选条件为正交 audience + verified 条件
UPDATE saved_views
SET config = CASE
    WHEN config->>'kind' = 'user' THEN (config - 'kind') || '{"audience":"customer","verified":true}'::jsonb
    WHEN config->>'kind' = 'lead' THEN (config - 'kind') || '{"audience":"customer","verified":false}'::jsonb
    WHEN config->>'kind' = 'internal' THEN (config - 'kind') || '{"audience":"internal"}'::jsonb
    ELSE config - 'kind'
END
WHERE target = 'contact' AND config ? 'kind';

-- 4. 更新内置自动化规则 collect_lead_contact 的条件：从 contact.kind = lead 改为 contact.verified = false
UPDATE automation_rules
SET conditions = jsonb_set(
    conditions,
    '{all}',
    COALESCE(
        (
            SELECT jsonb_agg(
                CASE
                    WHEN elem->>'field' = 'contact.kind' AND elem->>'value' = 'lead'
                        THEN '{"field":"contact.verified","op":"eq","value":false}'::jsonb
                    ELSE elem
                END
            )
            FROM jsonb_array_elements(conditions->'all') AS elem
        ),
        conditions->'all'
    )
)
WHERE builtin_key = 'collect_lead_contact' AND jsonb_typeof(conditions->'all') = 'array';

-- +goose Down
UPDATE automation_rules
SET conditions = jsonb_set(
    conditions,
    '{all}',
    COALESCE(
        (
            SELECT jsonb_agg(
                CASE
                    WHEN elem->>'field' = 'contact.verified' AND elem->>'value' = 'false'
                        THEN '{"field":"contact.kind","op":"eq","value":"lead"}'::jsonb
                    ELSE elem
                END
            )
            FROM jsonb_array_elements(conditions->'all') AS elem
        ),
        conditions->'all'
    )
)
WHERE builtin_key = 'collect_lead_contact' AND jsonb_typeof(conditions->'all') = 'array';

UPDATE saved_views
SET config = CASE
    WHEN config->>'audience' = 'internal' THEN (config - 'audience' - 'verified') || '{"kind":"internal"}'::jsonb
    WHEN config->>'audience' = 'customer' AND config->>'verified' = 'true' THEN (config - 'audience' - 'verified') || '{"kind":"user"}'::jsonb
    WHEN config->>'audience' = 'customer' AND config->>'verified' = 'false' THEN (config - 'audience' - 'verified') || '{"kind":"lead"}'::jsonb
    ELSE config - 'audience' - 'verified'
END
WHERE target = 'contact' AND (config ? 'audience' OR config ? 'verified');

ALTER TABLE contact_identities DROP COLUMN verified;

DROP INDEX IF EXISTS contacts_audiences_gin;
ALTER TABLE contacts ADD COLUMN kind text NOT NULL DEFAULT 'lead';

UPDATE contacts
SET kind = CASE
    WHEN 'internal' = ANY(audiences) THEN 'internal'
    WHEN external_user_id <> '' THEN 'user'
    ELSE 'lead'
END;

ALTER TABLE contacts ALTER COLUMN kind DROP DEFAULT;
ALTER TABLE contacts DROP CONSTRAINT IF EXISTS contacts_audiences_valid;
ALTER TABLE contacts DROP COLUMN audiences;

CREATE INDEX contacts_tenant_kind ON contacts (tenant_id, kind, created_at DESC);
COMMENT ON TABLE contacts IS '联系人：与工作区沟通的外部客户或访客线索';
COMMENT ON COLUMN contacts.kind IS '联系人类型：user（已识别客户）、lead（访客线索）或 internal（内部联系人）';

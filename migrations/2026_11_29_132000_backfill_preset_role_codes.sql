-- +goose Up
UPDATE authz_roles
SET code = name
WHERE tenant = '' AND code = '' AND name IN ('platform-admin', 'ops-observer', 'owner');

UPDATE authz_roles
SET code = 'admin',
    name = '',
    description = CASE
        WHEN description = '管理成员、团队收件箱、渠道和工作区的设置，可以看到全部会话' THEN ''
        ELSE description
    END
WHERE tenant <> '' AND code = '' AND name = '管理员';

UPDATE authz_roles
SET code = 'agent',
    name = '',
    description = CASE
        WHEN description = '处理所在团队收件箱的和指派给自己的会话' THEN ''
        ELSE description
    END
WHERE tenant <> '' AND code = '' AND name = '坐席';

-- +goose Down
UPDATE authz_roles
SET name = CASE WHEN name = '' THEN '管理员' ELSE name END,
    description = CASE WHEN description = '' THEN '管理成员、团队收件箱、渠道和工作区的设置，可以看到全部会话' ELSE description END,
    code = ''
WHERE tenant <> '' AND code = 'admin';

UPDATE authz_roles
SET name = CASE WHEN name = '' THEN '坐席' ELSE name END,
    description = CASE WHEN description = '' THEN '处理所在团队收件箱的和指派给自己的会话' ELSE description END,
    code = ''
WHERE tenant <> '' AND code = 'agent';

UPDATE authz_roles
SET code = ''
WHERE tenant = '' AND code IN ('platform-admin', 'ops-observer', 'owner');

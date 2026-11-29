-- +goose Up
DROP TABLE message_corrections;
DROP TABLE message_recalls;
DROP TABLE message_revisions;

CREATE TABLE message_revisions (
    item_id         uuid NOT NULL REFERENCES timeline_items (id) ON DELETE CASCADE,
    revision        integer NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL,
    text            text NOT NULL,
    original_text   text NOT NULL DEFAULT '',
    language        text NOT NULL DEFAULT '',
    editor_type     text NOT NULL,
    editor_id       text NOT NULL,
    source          text NOT NULL,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (item_id, revision)
);

CREATE INDEX message_revisions_tenant_created ON message_revisions (tenant_id, created_at DESC);

COMMENT ON TABLE message_revisions IS '消息编辑修订记录：时间线项不可变，每次本地或外部编辑追加一版修订';
COMMENT ON COLUMN message_revisions.item_id IS '被编辑的时间线项 ID';
COMMENT ON COLUMN message_revisions.revision IS '修订序号，从 1 递增';
COMMENT ON COLUMN message_revisions.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN message_revisions.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN message_revisions.text IS '该版对对方生效的正文或媒体说明';
COMMENT ON COLUMN message_revisions.original_text IS '成员翻译发送时的原文，无译文时为空';
COMMENT ON COLUMN message_revisions.language IS '翻译发送时的目标语言（BCP 47），无译文时为空';
COMMENT ON COLUMN message_revisions.editor_type IS '编辑者类型（member、contact、external_user、bot 或 system）';
COMMENT ON COLUMN message_revisions.editor_id IS '编辑者 ID';
COMMENT ON COLUMN message_revisions.source IS '编辑来源（local 为本平台发起，external 为外部渠道同步）';
COMMENT ON COLUMN message_revisions.created_at IS '编辑时间（外部同步时采用远端编辑时间）';

CREATE TABLE message_deletions (
    item_id         uuid PRIMARY KEY REFERENCES timeline_items (id) ON DELETE CASCADE,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL,
    actor_type      text NOT NULL,
    actor_id        text NOT NULL,
    scope           text NOT NULL,
    source          text NOT NULL,
    created_at      timestamptz NOT NULL
);

CREATE INDEX message_deletions_tenant_conv ON message_deletions (tenant_id, conversation_id, created_at DESC);

COMMENT ON TABLE message_deletions IS '消息删除记录：时间线项保留序号连续性，删除后对聊天时间线隐藏';
COMMENT ON COLUMN message_deletions.item_id IS '被删除的时间线项 ID';
COMMENT ON COLUMN message_deletions.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN message_deletions.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN message_deletions.actor_type IS '发起删除的主体类型（member、contact、external_user、bot 或 system）';
COMMENT ON COLUMN message_deletions.actor_id IS '发起删除的主体 ID';
COMMENT ON COLUMN message_deletions.scope IS '删除范围（everyone 为双向或全员删除，self 为仅本端删除）';
COMMENT ON COLUMN message_deletions.source IS '删除来源（local 为本平台发起，external 为外部渠道同步）';
COMMENT ON COLUMN message_deletions.created_at IS '删除时间';

CREATE TABLE timeline_item_external_refs (
    channel_id      uuid NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    scope_key       text NOT NULL,
    external_msg_id text NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL,
    item_id         uuid NOT NULL REFERENCES timeline_items (id) ON DELETE CASCADE,
    seq             integer NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (channel_id, scope_key, external_msg_id)
);

CREATE INDEX timeline_item_external_refs_item ON timeline_item_external_refs (item_id, seq);
CREATE INDEX timeline_item_external_refs_conv ON timeline_item_external_refs (tenant_id, conversation_id);

COMMENT ON TABLE timeline_item_external_refs IS '时间线项与外部渠道消息 ID 的统一映射表，支持无 Peer 删除事件反查与多附件一对多映射';
COMMENT ON COLUMN timeline_item_external_refs.channel_id IS '所属渠道 ID';
COMMENT ON COLUMN timeline_item_external_refs.scope_key IS '外部消息 ID 命名空间（如 Telegram 单聊/普通群为 account，超级群为 channel:<id>）';
COMMENT ON COLUMN timeline_item_external_refs.external_msg_id IS '外部渠道中的消息编号';
COMMENT ON COLUMN timeline_item_external_refs.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN timeline_item_external_refs.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN timeline_item_external_refs.item_id IS '关联的时间线项 ID';
COMMENT ON COLUMN timeline_item_external_refs.seq IS '同一时间线项拆分为多条外部消息时的顺序号，0 为主消息';
COMMENT ON COLUMN timeline_item_external_refs.created_at IS '映射写入时间';

-- +goose Down
DROP TABLE timeline_item_external_refs;
DROP TABLE message_deletions;
DROP TABLE message_revisions;

CREATE TABLE message_revisions (
    item_id         uuid NOT NULL REFERENCES timeline_items (id) ON DELETE CASCADE,
    revision        integer NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL,
    text            text NOT NULL,
    editor_id       uuid REFERENCES members (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (item_id, revision)
);

CREATE INDEX message_revisions_tenant_created ON message_revisions (tenant_id, created_at DESC);

COMMENT ON TABLE message_revisions IS '消息的编辑历史：时间线项不可变，编辑作为新的修订追加';
COMMENT ON COLUMN message_revisions.item_id IS '被编辑的时间线项 ID';
COMMENT ON COLUMN message_revisions.revision IS '第几版修订，从 1 递增；时间线项本身是最初的一版';
COMMENT ON COLUMN message_revisions.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN message_revisions.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN message_revisions.text IS '这一版的正文';
COMMENT ON COLUMN message_revisions.editor_id IS '编辑的成员 ID；成员被删除后为空';
COMMENT ON COLUMN message_revisions.created_at IS '编辑时间';

CREATE TABLE message_recalls (
    item_id         uuid PRIMARY KEY REFERENCES timeline_items (id) ON DELETE CASCADE,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL,
    recalled_by     uuid REFERENCES members (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL
);

CREATE INDEX message_recalls_tenant_created ON message_recalls (tenant_id, conversation_id, created_at DESC);

COMMENT ON TABLE message_recalls IS '消息的撤回记录：时间线项不可变，撤回作为独立记录追加';
COMMENT ON COLUMN message_recalls.item_id IS '被撤回的时间线项 ID';
COMMENT ON COLUMN message_recalls.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN message_recalls.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN message_recalls.recalled_by IS '撤回的成员 ID；成员被删除后为空';
COMMENT ON COLUMN message_recalls.created_at IS '撤回时间';

CREATE TABLE message_corrections (
    original_item_id   uuid PRIMARY KEY REFERENCES timeline_items (id) ON DELETE CASCADE,
    correction_item_id uuid NOT NULL REFERENCES timeline_items (id) ON DELETE CASCADE,
    tenant_id          uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id    uuid NOT NULL,
    created_at         timestamptz NOT NULL
);

CREATE UNIQUE INDEX message_corrections_item ON message_corrections (correction_item_id);
CREATE INDEX message_corrections_tenant_created ON message_corrections (tenant_id, conversation_id, created_at DESC);

COMMENT ON TABLE message_corrections IS '消息的更正：更正是一条新消息，指向被更正的原消息；原消息读取时投影成已更正';
COMMENT ON COLUMN message_corrections.original_item_id IS '被更正的时间线项 ID；一条消息只保留最近一次更正';
COMMENT ON COLUMN message_corrections.correction_item_id IS '作为更正发出的时间线项 ID';
COMMENT ON COLUMN message_corrections.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN message_corrections.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN message_corrections.created_at IS '更正时间';

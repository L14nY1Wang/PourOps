-- 0015: 畅饮（先收费、按酒头号/单杯价限制、不关台多次记账出杯）

-- 1. 扩展预设折扣规则表支持 free_flow 畅饮类型与酒头/单杯限价
ALTER TABLE discount_rules DROP CONSTRAINT IF EXISTS discount_rules_kind_check;
ALTER TABLE discount_rules
    ADD CONSTRAINT discount_rules_kind_check
    CHECK (kind IN ('percent', 'fixed', 'round_down', 'comp', 'free_flow')) NOT VALID;
ALTER TABLE discount_rules VALIDATE CONSTRAINT discount_rules_kind_check;

ALTER TABLE discount_rules
    ADD COLUMN IF NOT EXISTS allowed_taps text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS max_unit_cents integer NOT NULL DEFAULT 0;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'discount_rules_max_unit_nonneg' AND conrelid = 'discount_rules'::regclass) THEN
        ALTER TABLE discount_rules
            ADD CONSTRAINT discount_rules_max_unit_nonneg CHECK (max_unit_cents >= 0) NOT VALID;
        ALTER TABLE discount_rules VALIDATE CONSTRAINT discount_rules_max_unit_nonneg;
    END IF;
END $$;

-- 2. 订单畅饮会话（先收费开通，离店手动结束清台）
CREATE TABLE IF NOT EXISTS order_free_flows (
    id               bigserial PRIMARY KEY,
    order_id         bigint NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
    discount_rule_id bigint REFERENCES discount_rules(id) ON DELETE SET NULL,
    rule_name        text NOT NULL,
    unit_price_cents integer NOT NULL CHECK (unit_price_cents > 0),
    headcount        integer NOT NULL DEFAULT 1 CHECK (headcount > 0),
    total_paid_cents integer NOT NULL CHECK (total_paid_cents > 0),
    allowed_taps     text NOT NULL DEFAULT '',
    max_unit_cents   integer NOT NULL DEFAULT 0 CHECK (max_unit_cents >= 0),
    status           text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'ended')),
    started_at       timestamptz NOT NULL DEFAULT now(),
    ended_at         timestamptz,
    actor            text NOT NULL DEFAULT '',
    note             text NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS order_free_flows_active_order_uidx
    ON order_free_flows (order_id)
    WHERE status = 'active';

CREATE INDEX IF NOT EXISTS order_free_flows_order_idx
    ON order_free_flows (order_id, id DESC);

-- 3. 扩展订单明细支持畅饮收费项与酒头号快照/畅饮归属
ALTER TABLE order_items DROP CONSTRAINT IF EXISTS order_items_valid;
ALTER TABLE order_items
    ADD CONSTRAINT order_items_valid
    CHECK (kind IN ('beer', 'retail', 'free_flow') AND unit_cents >= 0 AND ml >= 0 AND qty > 0) NOT VALID;
ALTER TABLE order_items VALIDATE CONSTRAINT order_items_valid;

ALTER TABLE order_items
    ADD COLUMN IF NOT EXISTS tap_no text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS free_flow_id bigint REFERENCES order_free_flows(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS order_items_free_flow_idx
    ON order_items (free_flow_id)
    WHERE free_flow_id IS NOT NULL;

-- 4. 扩展支付单记录畅饮关联与活动内记账折让额
ALTER TABLE payments
    ADD COLUMN IF NOT EXISTS free_flow_id bigint REFERENCES order_free_flows(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS free_flow_discount_cents integer NOT NULL DEFAULT 0;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_free_flow_nonneg' AND conrelid = 'payments'::regclass) THEN
        ALTER TABLE payments
            ADD CONSTRAINT payments_free_flow_nonneg CHECK (free_flow_discount_cents >= 0) NOT VALID;
        ALTER TABLE payments VALIDATE CONSTRAINT payments_free_flow_nonneg;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS payments_free_flow_idx
    ON payments (free_flow_id)
    WHERE free_flow_id IS NOT NULL;

-- 5. 默认初始化一条示例畅饮规则（幂等）
INSERT INTO discount_rules
    (name, kind, discount_bps, fixed_cents, round_unit_cents, scope, min_amount_cents, allowed_taps, max_unit_cents, allow_staff, stack_with_member, active, sort_order)
VALUES
    ('精酿畅饮', 'free_flow', 10000, 12800, 100, 'beer', 0, '', 0, true, false, true, 60)
ON CONFLICT (lower(btrim(name))) DO NOTHING;

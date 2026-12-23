-- 0018: 财务与进销存账务闭环、退款冲红、月卡分摊确认、酒桶成本调整与唯一/外键/检查约束加固

-- 1. retail_sales 关联 POS 支付单与退单作废标记
ALTER TABLE retail_sales
    ADD COLUMN IF NOT EXISTS payment_id bigint,
    ADD COLUMN IF NOT EXISTS voided_at timestamptz;

UPDATE retail_sales rs
SET payment_id = NULL
WHERE rs.payment_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.id = rs.payment_id);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'retail_sales_payment_id_fkey' AND conrelid = 'retail_sales'::regclass) THEN
        ALTER TABLE retail_sales ADD CONSTRAINT retail_sales_payment_id_fkey
            FOREIGN KEY (payment_id) REFERENCES payments(id) ON DELETE RESTRICT NOT VALID;
        ALTER TABLE retail_sales VALIDATE CONSTRAINT retail_sales_payment_id_fkey;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS retail_sales_payment_idx
    ON retail_sales (payment_id)
    WHERE payment_id IS NOT NULL;

-- 2. keg_pours 原价快照、优惠来源与退单作废标记
ALTER TABLE keg_pours
    ADD COLUMN IF NOT EXISTS gross_cents integer,
    ADD COLUMN IF NOT EXISTS promo_kind text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS voided_at timestamptz;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'keg_pours_gross_nonneg' AND conrelid = 'keg_pours'::regclass) THEN
        ALTER TABLE keg_pours ADD CONSTRAINT keg_pours_gross_nonneg CHECK (
            gross_cents IS NULL OR gross_cents >= 0
        ) NOT VALID;
        ALTER TABLE keg_pours VALIDATE CONSTRAINT keg_pours_gross_nonneg;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'keg_pours_promo_kind_check' AND conrelid = 'keg_pours'::regclass) THEN
        ALTER TABLE keg_pours ADD CONSTRAINT keg_pours_promo_kind_check CHECK (
            promo_kind IN ('', 'pass', 'free_flow', 'discount')
        ) NOT VALID;
        ALTER TABLE keg_pours VALIDATE CONSTRAINT keg_pours_promo_kind_check;
    END IF;
END $$;

-- 3. beers 软删除归档与酒头编号唯一索引（先按 on_screen DESC, id DESC 保留优先者，清理重复号位）
ALTER TABLE beers
    ADD COLUMN IF NOT EXISTS archived_at timestamptz;

UPDATE beers b
SET no = ''
FROM (
    SELECT id,
           ROW_NUMBER() OVER (PARTITION BY no ORDER BY on_screen DESC, id DESC) AS rn
    FROM beers
    WHERE no <> ''
) dup
WHERE b.id = dup.id
  AND dup.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS beers_no_uidx
    ON beers (no)
    WHERE no <> '';

-- 4. member_passes / member_pass_usages 权责发生收入确认与退卡字段
ALTER TABLE member_passes
    ADD COLUMN IF NOT EXISTS duration_days integer NOT NULL DEFAULT 31,
    ADD COLUMN IF NOT EXISTS recognized_cents integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS refund_cents integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS refunded_at timestamptz,
    ADD COLUMN IF NOT EXISTS refund_note text NOT NULL DEFAULT '';

-- 回填历史月卡的有效天数快照（优先取方案原值，否则按到期与生效时间差估算并钳位）
UPDATE member_passes mp
SET duration_days = COALESCE(
    (SELECT pp.duration_days FROM pass_plans pp WHERE pp.id = mp.plan_id),
    GREATEST(1, LEAST(3650, ROUND(EXTRACT(EPOCH FROM (mp.expires_at - mp.starts_at)) / 86400.0)::integer))
)
WHERE mp.duration_days = 31
  AND (
      EXISTS (SELECT 1 FROM pass_plans pp WHERE pp.id = mp.plan_id AND pp.duration_days <> 31)
      OR GREATEST(1, LEAST(3650, ROUND(EXTRACT(EPOCH FROM (mp.expires_at - mp.starts_at)) / 86400.0)::integer)) <> 31
  );

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'member_passes_accounting_valid' AND conrelid = 'member_passes'::regclass) THEN
        ALTER TABLE member_passes ADD CONSTRAINT member_passes_accounting_valid CHECK (
            duration_days BETWEEN 1 AND 3650
            AND recognized_cents >= 0
            AND refund_cents >= 0
        ) NOT VALID;
        ALTER TABLE member_passes VALIDATE CONSTRAINT member_passes_accounting_valid;
    END IF;
END $$;

ALTER TABLE member_pass_usages
    ADD COLUMN IF NOT EXISTS recognized_cents integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS voided_at timestamptz;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'member_pass_usages_recognized_nonneg' AND conrelid = 'member_pass_usages'::regclass) THEN
        ALTER TABLE member_pass_usages ADD CONSTRAINT member_pass_usages_recognized_nonneg CHECK (
            recognized_cents >= 0
        ) NOT VALID;
        ALTER TABLE member_pass_usages VALIDATE CONSTRAINT member_pass_usages_recognized_nonneg;
    END IF;
END $$;

-- 对已有历史月卡核销按杯数比例安全回填分摊确认额（FLOOR + 分母 >= 已核销总杯数，确保总和不超过卡售价）
WITH pass_totals AS (
    SELECT
        mp.id AS pass_id,
        mp.price_cents,
        GREATEST(
            CASE
                WHEN mp.total_limit > 0 THEN mp.total_limit
                WHEN mp.daily_limit > 0 THEN mp.daily_limit * mp.duration_days
                ELSE 1
            END,
            COALESCE(SUM(u.cups) FILTER (WHERE u.voided_at IS NULL), 0)
        )::numeric AS denom_cups
    FROM member_passes mp
    LEFT JOIN member_pass_usages u ON u.member_pass_id = mp.id
    GROUP BY mp.id
)
UPDATE member_pass_usages u
SET recognized_cents = LEAST(
    pt.price_cents,
    GREATEST(0, FLOOR((pt.price_cents::numeric * u.cups::numeric) / pt.denom_cups)::integer)
)
FROM pass_totals pt
WHERE u.member_pass_id = pt.pass_id
  AND u.voided_at IS NULL
  AND u.recognized_cents = 0
  AND pt.price_cents > 0;

UPDATE member_passes mp
SET recognized_cents = sub.total_rec
FROM (
    SELECT
        u.member_pass_id,
        LEAST(MAX(mp2.price_cents), COALESCE(SUM(u.recognized_cents), 0))::integer AS total_rec
    FROM member_pass_usages u
    JOIN member_passes mp2 ON mp2.id = u.member_pass_id
    WHERE u.voided_at IS NULL
    GROUP BY u.member_pass_id
) sub
WHERE mp.id = sub.member_pass_id
  AND mp.recognized_cents = 0
  AND sub.total_rec > 0;

-- 5. 酒桶成本调整只追加台账（结桶损耗/超打冲回/手工调账/退单调账），并对已结桶回填历史冻结差额
CREATE TABLE IF NOT EXISTS keg_cost_adjustments (
    id               bigserial PRIMARY KEY,
    keg_id           bigint NOT NULL REFERENCES kegs(id) ON DELETE RESTRICT,
    kind             text NOT NULL CHECK (kind IN ('finish_waste', 'overpour_credit', 'manual_adjust', 'void_adjust')),
    delta_cost_cents integer NOT NULL,
    occurred_at      timestamptz NOT NULL DEFAULT now(),
    actor            text NOT NULL DEFAULT '',
    note             text NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS keg_cost_adjustments_occurred_idx
    ON keg_cost_adjustments (occurred_at);

CREATE INDEX IF NOT EXISTS keg_cost_adjustments_keg_idx
    ON keg_cost_adjustments (keg_id);

INSERT INTO keg_cost_adjustments (keg_id, kind, delta_cost_cents, occurred_at, actor, note)
SELECT
    s.keg_id,
    CASE WHEN s.delta_cents > 0 THEN 'finish_waste' ELSE 'overpour_credit' END,
    GREATEST(-2147483647, LEAST(2147483647, s.delta_cents))::integer,
    s.finished_at,
    '',
    '历史已结桶成本差额回填'
FROM (
    SELECT
        k.id AS keg_id,
        k.finished_at,
        (
            k.cost_cents::bigint - COALESCE(ROUND(SUM(
                CASE
                    WHEN p.cost_cents IS NOT NULL THEN p.cost_cents::numeric
                    WHEN k.capacity_ml > 0 THEN k.cost_cents::numeric * p.ml::numeric / k.capacity_ml::numeric
                    ELSE 0
                END
            )), 0)::bigint
        ) AS delta_cents
    FROM kegs k
    LEFT JOIN keg_pours p ON p.keg_id = k.id AND p.voided_at IS NULL
    WHERE k.finished_at IS NOT NULL
      AND k.cost_cents > 0
      AND NOT EXISTS (
          SELECT 1 FROM keg_cost_adjustments a
          WHERE a.keg_id = k.id AND a.kind IN ('finish_waste', 'overpour_credit')
      )
    GROUP BY k.id, k.finished_at, k.cost_cents, k.capacity_ml
) s
WHERE s.delta_cents <> 0;

-- 6. 支付单退款只追加台账与 payments 退款汇总列
CREATE TABLE IF NOT EXISTS payment_refunds (
    id                     bigserial PRIMARY KEY,
    payment_id             bigint NOT NULL UNIQUE REFERENCES payments(id) ON DELETE RESTRICT,
    order_id               bigint NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
    amount_cents           integer NOT NULL CHECK (amount_cents >= 0),
    balance_refund_cents   integer NOT NULL DEFAULT 0 CHECK (balance_refund_cents >= 0),
    principal_refund_cents integer NOT NULL DEFAULT 0 CHECK (principal_refund_cents >= 0),
    external_refund_cents  integer NOT NULL DEFAULT 0 CHECK (external_refund_cents >= 0),
    points_delta           integer NOT NULL DEFAULT 0,
    pass_cups_restored     integer NOT NULL DEFAULT 0 CHECK (pass_cups_restored >= 0),
    actor                  text NOT NULL DEFAULT '',
    note                   text NOT NULL DEFAULT '',
    created_at             timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS payment_refunds_created_idx
    ON payment_refunds (created_at DESC);

CREATE INDEX IF NOT EXISTS payment_refunds_order_idx
    ON payment_refunds (order_id);

ALTER TABLE payments
    ADD COLUMN IF NOT EXISTS refunded_cents integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS refunded_at timestamptz;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_refunded_nonneg' AND conrelid = 'payments'::regclass) THEN
        ALTER TABLE payments ADD CONSTRAINT payments_refunded_nonneg CHECK (
            refunded_cents >= 0
        ) NOT VALID;
        ALTER TABLE payments VALIDATE CONSTRAINT payments_refunded_nonneg;
    END IF;
END $$;

-- 7. 预设折扣规则单单限享一次配置（立减类历史规则默认回填为 true）
ALTER TABLE discount_rules
    ADD COLUMN IF NOT EXISTS once_per_order boolean NOT NULL DEFAULT false;

UPDATE discount_rules
SET once_per_order = true
WHERE kind = 'fixed' AND once_per_order = false;

-- 8. 高频索引、幂等索引修复、外键收紧与账务不变量 CHECK
CREATE INDEX IF NOT EXISTS order_items_unpaid_ref_idx
    ON order_items (kind, ref_id)
    WHERE paid_at IS NULL;

CREATE INDEX IF NOT EXISTS member_passes_active_expires_idx
    ON member_passes (expires_at)
    WHERE status = 'active';

DROP INDEX IF EXISTS member_point_txns_idem_uidx;
CREATE UNIQUE INDEX IF NOT EXISTS member_point_txns_idem_uidx
    ON member_point_txns (member_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL AND idempotency_key <> '';

DROP INDEX IF EXISTS member_balance_txns_idem_uidx;
CREATE UNIQUE INDEX IF NOT EXISTS member_balance_txns_idem_uidx
    ON member_balance_txns (member_id, kind, idempotency_key)
    WHERE idempotency_key IS NOT NULL AND idempotency_key <> '';

UPDATE payments p
SET discount_rule_id = NULL
WHERE p.discount_rule_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM discount_rules d WHERE d.id = p.discount_rule_id);

ALTER TABLE payments DROP CONSTRAINT IF EXISTS payments_discount_rule_id_fkey;
ALTER TABLE payments ADD CONSTRAINT payments_discount_rule_id_fkey
    FOREIGN KEY (discount_rule_id) REFERENCES discount_rules(id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE payments VALIDATE CONSTRAINT payments_discount_rule_id_fkey;

UPDATE order_free_flows f
SET discount_rule_id = NULL
WHERE f.discount_rule_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM discount_rules d WHERE d.id = f.discount_rule_id);

ALTER TABLE order_free_flows DROP CONSTRAINT IF EXISTS order_free_flows_discount_rule_id_fkey;
ALTER TABLE order_free_flows ADD CONSTRAINT order_free_flows_discount_rule_id_fkey
    FOREIGN KEY (discount_rule_id) REFERENCES discount_rules(id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE order_free_flows VALIDATE CONSTRAINT order_free_flows_discount_rule_id_fkey;

UPDATE members
SET principal_balance_cents = balance_cents
WHERE principal_balance_cents > balance_cents;

UPDATE member_passes
SET total_limit = used_total
WHERE total_limit > 0 AND used_total > total_limit;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'members_principal_le_balance' AND conrelid = 'members'::regclass) THEN
        ALTER TABLE members ADD CONSTRAINT members_principal_le_balance CHECK (
            principal_balance_cents <= balance_cents
        ) NOT VALID;
        ALTER TABLE members VALIDATE CONSTRAINT members_principal_le_balance;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'member_passes_used_within_limit' AND conrelid = 'member_passes'::regclass) THEN
        ALTER TABLE member_passes ADD CONSTRAINT member_passes_used_within_limit CHECK (
            total_limit = 0 OR used_total <= total_limit
        ) NOT VALID;
        ALTER TABLE member_passes VALIDATE CONSTRAINT member_passes_used_within_limit;
    END IF;
END $$;

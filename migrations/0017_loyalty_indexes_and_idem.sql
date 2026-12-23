-- 0017: 补齐折扣规则/月卡核销高频查询索引，并为积分调账补充幂等键

CREATE INDEX IF NOT EXISTS payments_discount_rule_idx
    ON payments (discount_rule_id)
    WHERE discount_rule_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS order_free_flows_discount_rule_idx
    ON order_free_flows (discount_rule_id)
    WHERE discount_rule_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS member_pass_usages_member_idx
    ON member_pass_usages (member_id, id DESC);

CREATE INDEX IF NOT EXISTS member_pass_usages_payment_idx
    ON member_pass_usages (payment_id);

ALTER TABLE member_point_txns
    ADD COLUMN IF NOT EXISTS idempotency_key text;

CREATE UNIQUE INDEX IF NOT EXISTS member_point_txns_idem_uidx
    ON member_point_txns (member_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

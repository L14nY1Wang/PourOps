package loyalty

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

// ---------- 预设折扣规则与畅饮读模型 ----------

func ListDiscountRules(ctx context.Context, q platform.Querier, onlyActive bool) ([]DiscountRule, error) {
	sqlStr := `select id, name, kind, discount_bps, fixed_cents, round_unit_cents, scope,
		min_amount_cents, allowed_taps, max_unit_cents, allow_staff, stack_with_member, once_per_order, active, sort_order
		from discount_rules`
	if onlyActive {
		sqlStr += ` where active`
	}
	sqlStr += ` order by sort_order asc, id asc`
	rows, err := q.Query(ctx, sqlStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DiscountRule
	for rows.Next() {
		var r DiscountRule
		if err := rows.Scan(&r.ID, &r.Name, &r.Kind, &r.DiscountBPS, &r.FixedCents, &r.RoundUnitCents,
			&r.Scope, &r.MinAmountCents, &r.AllowedTaps, &r.MaxUnitCents, &r.AllowStaff, &r.StackWithMember, &r.OncePerOrder, &r.Active, &r.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func GetDiscountRule(ctx context.Context, q platform.Querier, id int64) (DiscountRule, error) {
	var r DiscountRule
	err := q.QueryRow(ctx, `select id, name, kind, discount_bps, fixed_cents, round_unit_cents, scope,
		min_amount_cents, allowed_taps, max_unit_cents, allow_staff, stack_with_member, once_per_order, active, sort_order
		from discount_rules where id=$1`, id).
		Scan(&r.ID, &r.Name, &r.Kind, &r.DiscountBPS, &r.FixedCents, &r.RoundUnitCents,
			&r.Scope, &r.MinAmountCents, &r.AllowedTaps, &r.MaxUnitCents, &r.AllowStaff, &r.StackWithMember, &r.OncePerOrder, &r.Active, &r.SortOrder)
	return r, err
}

func SaveDiscountRule(ctx context.Context, pool *pgxpool.Pool, r DiscountRule) (int64, error) {
	r.Name = strings.TrimSpace(r.Name)
	r.Kind = strings.TrimSpace(r.Kind)
	r.Scope = strings.TrimSpace(r.Scope)
	if r.Scope == "" {
		r.Scope = "all"
	}
	if r.Name == "" {
		return 0, platform.UserErr("折扣名称不能为空")
	}
	if utf8.RuneCountInString(r.Name) > 60 {
		return 0, platform.UserErr("折扣名称最多 60 字")
	}
	if r.Scope != "all" && r.Scope != "beer" && r.Scope != "retail" {
		return 0, platform.UserErr("适用范围无效")
	}
	if r.MinAmountCents < 0 || r.MinAmountCents > maxMoneyCents {
		return 0, platform.UserErr("门槛金额需在 0 到 ¥100,000 之间")
	}
	switch r.Kind {
	case "percent":
		if r.DiscountBPS < 100 || r.DiscountBPS > 10000 {
			return 0, platform.UserErr("折率需在 0.1 折到 10 折之间")
		}
		r.FixedCents = 0
		r.RoundUnitCents = 100
		r.AllowedTaps = ""
		r.MaxUnitCents = 0
		r.StackWithMember = false
	case "fixed":
		if r.FixedCents <= 0 || r.FixedCents > maxMoneyCents {
			return 0, platform.UserErr("立减金额需在 ¥0.01 到 ¥100,000 之间")
		}
		r.DiscountBPS = 10000
		r.RoundUnitCents = 100
		r.AllowedTaps = ""
		r.MaxUnitCents = 0
		r.StackWithMember = false
	case "round_down":
		if r.RoundUnitCents <= 0 {
			r.RoundUnitCents = 100
		}
		if r.RoundUnitCents > maxMoneyCents {
			return 0, platform.UserErr("抹零单位不能超过 ¥100,000")
		}
		r.DiscountBPS = 10000
		r.FixedCents = 0
		r.AllowedTaps = ""
		r.MaxUnitCents = 0
	case "comp":
		r.DiscountBPS = 0
		r.FixedCents = 0
		r.RoundUnitCents = 100
		r.AllowedTaps = ""
		r.MaxUnitCents = 0
		r.StackWithMember = false
	case "free_flow":
		if r.FixedCents <= 0 || r.FixedCents > maxMoneyCents {
			return 0, platform.UserErr("畅饮收费需在 ¥0.01 到 ¥100,000 之间")
		}
		if r.MaxUnitCents < 0 || r.MaxUnitCents > maxMoneyCents {
			return 0, platform.UserErr("畅饮单杯价格上限需在 0 到 ¥100,000 之间")
		}
		taps, err := ValidateAllowedTaps(r.AllowedTaps)
		if err != nil {
			return 0, err
		}
		r.AllowedTaps = taps
		r.Scope = "beer"
		r.DiscountBPS = 10000
		r.RoundUnitCents = 100
		r.MinAmountCents = 0
		r.StackWithMember = false
		r.OncePerOrder = false
	default:
		return 0, platform.UserErr("不支持的折扣类型")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var id int64
	verb := "新建折扣规则"
	if r.ID == 0 {
		err = tx.QueryRow(ctx, `insert into discount_rules
			(name, kind, discount_bps, fixed_cents, round_unit_cents, scope, min_amount_cents, allowed_taps, max_unit_cents, allow_staff, stack_with_member, once_per_order, active, sort_order)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) returning id`,
			r.Name, r.Kind, r.DiscountBPS, r.FixedCents, r.RoundUnitCents, r.Scope, r.MinAmountCents,
			r.AllowedTaps, r.MaxUnitCents, r.AllowStaff, r.StackWithMember, r.OncePerOrder, r.Active, r.SortOrder).Scan(&id)
	} else {
		verb = "更新折扣规则"
		err = tx.QueryRow(ctx, `update discount_rules
			set name=$2, kind=$3, discount_bps=$4, fixed_cents=$5, round_unit_cents=$6, scope=$7,
			    min_amount_cents=$8, allowed_taps=$9, max_unit_cents=$10, allow_staff=$11, stack_with_member=$12,
			    once_per_order=$13, active=$14, sort_order=$15
			where id=$1 returning id`,
			r.ID, r.Name, r.Kind, r.DiscountBPS, r.FixedCents, r.RoundUnitCents, r.Scope, r.MinAmountCents,
			r.AllowedTaps, r.MaxUnitCents, r.AllowStaff, r.StackWithMember, r.OncePerOrder, r.Active, r.SortOrder).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, platform.UserErr("找不到这个折扣规则")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return 0, platform.UserErr("折扣名称已存在")
	}
	if err != nil {
		return 0, err
	}

	staffText := "仅店长/BOSS"
	if r.AllowStaff {
		staffText = "店员可用"
	}
	onceText := ""
	if r.OncePerOrder {
		onceText = " · 每单限1次"
	}
	statusText := "启用"
	if !r.Active {
		statusText = "停用"
	}
	detail := fmt.Sprintf("%s · %s · %s · %s%s · %s",
		verb, r.Summary(), r.ScopeText(), staffText, onceText, statusText)
	if err := platform.LogOperation(ctx, tx, platform.OpDiscountRule, "折扣规则 · "+r.Name, detail); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

func ToggleDiscountRule(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name string
	var active bool
	err = tx.QueryRow(ctx, `update discount_rules set active = not active where id=$1 returning name, active`, id).
		Scan(&name, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个折扣规则")
	}
	if err != nil {
		return err
	}
	detail := "停用折扣规则"
	if active {
		detail = "启用折扣规则"
	}
	if err := platform.LogOperation(ctx, tx, platform.OpDiscountRule, "折扣规则 · "+name, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func DeleteDiscountRule(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// 先对规则行加排他锁，阻止并发结账/开畅饮引用后再删除造成的 TOCTOU（叠加 0018 的 ON DELETE RESTRICT 外键兜底）
	var name string
	if err := tx.QueryRow(ctx, `select name from discount_rules where id=$1 for update`, id).Scan(&name); errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个折扣规则")
	} else if err != nil {
		return err
	}
	var referenced bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from payments where discount_rule_id=$1)
		or exists(select 1 from order_free_flows where discount_rule_id=$1)`, id).Scan(&referenced); err != nil {
		return err
	}
	if referenced {
		return platform.UserErr("该折扣规则已被历史订单或畅饮记录引用，不能删除，请改为停用")
	}
	ct, err := tx.Exec(ctx, `delete from discount_rules where id=$1`, id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return platform.UserErr("该折扣规则已被历史订单或畅饮记录引用，不能删除，请改为停用")
		}
		return err
	}
	if ct.RowsAffected() == 0 {
		return platform.UserErr("找不到这个折扣规则")
	}
	if err := platform.LogOperation(ctx, tx, platform.OpDiscountRule, "折扣规则 · "+name, "删除折扣规则"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LoadOrderActiveFreeFlow 读取某台位订单当前有效畅饮会话及已记账杯数；forUpdate=true 时仅锁 order_free_flows 行后再汇总已记账数据。
func LoadOrderActiveFreeFlow(ctx context.Context, q platform.Querier, orderID int64, forUpdate bool) (*FreeFlowSession, error) {
	if orderID <= 0 {
		return nil, nil
	}
	sqlStr := `select id, order_id, discount_rule_id, rule_name, unit_price_cents, headcount,
		total_paid_cents, allowed_taps, max_unit_cents, status, started_at, expires_at, ended_at, actor, note
		from order_free_flows where order_id=$1 and status='active'`
	if forUpdate {
		sqlStr += ` for update`
	}
	var ff FreeFlowSession
	err := q.QueryRow(ctx, sqlStr, orderID).Scan(
		&ff.ID, &ff.OrderID, &ff.DiscountRuleID, &ff.RuleName, &ff.UnitPriceCents, &ff.Headcount,
		&ff.TotalPaidCents, &ff.AllowedTaps, &ff.MaxUnitCents, &ff.Status, &ff.StartedAt, &ff.ExpiresAt, &ff.EndedAt, &ff.Actor, &ff.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := q.QueryRow(ctx, `select coalesce(sum(qty), 0)::int, coalesce(sum(ml * qty), 0)::int
		from order_items where free_flow_id=$1 and kind='beer' and paid_at is not null`, ff.ID).
		Scan(&ff.RecordedCups, &ff.RecordedML); err != nil {
		return nil, err
	}
	return &ff, nil
}

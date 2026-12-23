package loyalty

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/platform"
)

// ---------- 会员等级 ----------

type Tier struct {
	ID            int64
	Name          string
	SortOrder     int
	MinSpentCents int
	DiscountBPS   int
	ApplyScope    string
	PointsRateBPS int
	Active        bool
	CreatedAt     time.Time
}

func (t Tier) DiscountText() string  { return DiscountBPSLabel(t.DiscountBPS) }
func (t Tier) MinSpentText() string  { return platform.PriceText(t.MinSpentCents) }
func (t Tier) MinSpentInput() string { return platform.MoneyInput(t.MinSpentCents) }
func (t Tier) ScopeText() string     { return ScopeLabel(t.ApplyScope) }
func (t Tier) PointsRateText() string {
	return fmt.Sprintf("%.2gx", float64(t.PointsRateBPS)/10000)
}

func ListTiers(ctx context.Context, q platform.Querier, onlyActive bool) ([]Tier, error) {
	sqlStr := `select id, name, sort_order, min_spent_cents, discount_bps, apply_scope, points_rate_bps, active, created_at
		from member_tiers`
	if onlyActive {
		sqlStr += ` where active`
	}
	sqlStr += ` order by min_spent_cents asc, sort_order asc, id asc`
	rows, err := q.Query(ctx, sqlStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tier
	for rows.Next() {
		var t Tier
		if err := rows.Scan(&t.ID, &t.Name, &t.SortOrder, &t.MinSpentCents, &t.DiscountBPS, &t.ApplyScope, &t.PointsRateBPS, &t.Active, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func SaveTier(ctx context.Context, pool *pgxpool.Pool, t Tier) (int64, error) {
	t.Name = strings.TrimSpace(t.Name)
	t.ApplyScope = strings.TrimSpace(t.ApplyScope)
	if t.ApplyScope == "" {
		t.ApplyScope = "all"
	}
	if t.Name == "" {
		return 0, platform.UserErr("等级名称不能为空")
	}
	if utf8.RuneCountInString(t.Name) > 40 {
		return 0, platform.UserErr("等级名称最多 40 字")
	}
	if t.MinSpentCents < 0 || t.MinSpentCents > math.MaxInt32 {
		return 0, platform.UserErr("升级累计消费门槛超出合理范围")
	}
	if t.DiscountBPS < 100 || t.DiscountBPS > 10000 {
		return 0, platform.UserErr("会员折率需在 0.1 折到无折扣(10000)之间")
	}
	if t.ApplyScope != "all" && t.ApplyScope != "beer" && t.ApplyScope != "retail" {
		return 0, platform.UserErr("适用范围无效")
	}
	if t.PointsRateBPS < 0 || t.PointsRateBPS > 100000 {
		return 0, platform.UserErr("积分倍率超出范围")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var id int64
	verb := "新建等级"
	if t.ID == 0 {
		err = tx.QueryRow(ctx, `insert into member_tiers
			(name, sort_order, min_spent_cents, discount_bps, apply_scope, points_rate_bps, active)
			values ($1,$2,$3,$4,$5,$6,$7) returning id`,
			t.Name, t.SortOrder, t.MinSpentCents, t.DiscountBPS, t.ApplyScope, t.PointsRateBPS, t.Active).Scan(&id)
	} else {
		verb = "更新等级"
		err = tx.QueryRow(ctx, `update member_tiers
			set name=$2, sort_order=$3, min_spent_cents=$4, discount_bps=$5, apply_scope=$6, points_rate_bps=$7, active=$8
			where id=$1 returning id`,
			t.ID, t.Name, t.SortOrder, t.MinSpentCents, t.DiscountBPS, t.ApplyScope, t.PointsRateBPS, t.Active).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, platform.UserErr("找不到这个会员等级")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return 0, platform.UserErr("等级名称已存在")
	}
	if err != nil {
		return 0, err
	}

	statusText := "启用"
	if !t.Active {
		statusText = "停用"
	}
	detail := fmt.Sprintf("%s · 门槛 %s · %s(%s) · 积分 %s · %s",
		verb, t.MinSpentText(), t.DiscountText(), t.ScopeText(), t.PointsRateText(), statusText)
	if err := platform.LogOperation(ctx, tx, platform.OpTierUpdate, "会员等级 · "+t.Name, detail); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

func ToggleTier(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var name string
	var active bool
	err = tx.QueryRow(ctx, `update member_tiers set active = not active where id=$1 returning name, active`, id).
		Scan(&name, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员等级")
	}
	if err != nil {
		return err
	}
	detail := "停用会员等级"
	if active {
		detail = "启用会员等级"
	}
	if err := platform.LogOperation(ctx, tx, platform.OpTierUpdate, "会员等级 · "+name, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func resolveNextTierTx(ctx context.Context, tx pgx.Tx, curTierID *int64, newLifetime int64) (*int64, error) {
	nextTierID := curTierID
	var curMinSpent int
	curDiscountBPS := 10000
	curActive := false
	if curTierID != nil {
		err := tx.QueryRow(ctx, `select active, coalesce(min_spent_cents, 0), coalesce(discount_bps, 10000)
			from member_tiers where id=$1`, *curTierID).Scan(&curActive, &curMinSpent, &curDiscountBPS)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var bestTierID int64
	var bestMinSpent, bestDiscountBPS int
	err := tx.QueryRow(ctx, `select id, min_spent_cents, discount_bps from member_tiers
		where active and min_spent_cents <= $1
		order by min_spent_cents desc, discount_bps asc, id asc limit 1`, newLifetime).Scan(&bestTierID, &bestMinSpent, &bestDiscountBPS)
	if err == nil {
		// 仅在无等级、当前等级已停用，或候选等级门槛更高且折率不低于（即 discount_bps <=）当前手工 VIP 折率时升档
		if curTierID == nil || !curActive || (bestMinSpent > curMinSpent && bestDiscountBPS <= curDiscountBPS) {
			nextTierID = &bestTierID
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return nextTierID, nil
}

// resolveTierAfterRefundTx 在退单冲正回减累计消费后重算自动等级：
// - 保护手工指定的高折 VIP（原先累计消费本就低于当前等级门槛，或当前等级门槛仍 <= 新累计消费）；
// - 若会员原本依靠累计消费达标升档，退款后跌破当前等级门槛，则平滑回退至新累计消费对应的最高启用等级。
func resolveTierAfterRefundTx(ctx context.Context, tx pgx.Tx, curTierID *int64, prevLifetime, newLifetime int64) (*int64, error) {
	if curTierID == nil {
		return resolveNextTierTx(ctx, tx, nil, newLifetime)
	}
	var curActive bool
	var curMinSpent, curDiscountBPS int
	err := tx.QueryRow(ctx, `select active, coalesce(min_spent_cents, 0), coalesce(discount_bps, 10000)
		from member_tiers where id=$1`, *curTierID).Scan(&curActive, &curMinSpent, &curDiscountBPS)
	if errors.Is(err, pgx.ErrNoRows) {
		return resolveNextTierTx(ctx, tx, nil, newLifetime)
	}
	if err != nil {
		return nil, err
	}
	// 仅当当前等级有效且曾凭消费达标、退款后跌破该门槛时才考虑降档；手工高折 VIP（如 min_spent=0 或原消费本就不达门槛）不受影响
	if curActive && curMinSpent > 0 && prevLifetime >= int64(curMinSpent) && newLifetime < int64(curMinSpent) {
		var bestTierID int64
		qerr := tx.QueryRow(ctx, `select id from member_tiers
			where active and min_spent_cents <= $1
			order by min_spent_cents desc, discount_bps asc, id asc limit 1`, newLifetime).Scan(&bestTierID)
		if qerr == nil {
			return &bestTierID, nil
		}
		if !errors.Is(qerr, pgx.ErrNoRows) {
			return nil, qerr
		}
	}
	return resolveNextTierTx(ctx, tx, curTierID, newLifetime)
}

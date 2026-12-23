package loyalty

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
)

// ---------- POS 结账落账与退单冲正 ----------

// CheckoutApplyRequest 描述 POS 结账事务写入会员扣款、积分、月卡核销与折扣审计的完整载荷。
type CheckoutApplyRequest struct {
	OrderID   int64
	PaymentID int64
	SpotLabel string
	Member    *MemberSnapshot
	Pricing   PricingResult
	Now       time.Time
}

// CheckoutApplyResult 返回结账落账产生的月卡权责收入确认额、本金扣减额与实发积分。
type CheckoutApplyResult struct {
	PassRecognizedCents int
	PrincipalDeltaCents int
	PointsEarned        int
}

// ApplyCheckoutTx 兼容既有调用签名，委托至 ApplyCheckoutWithResultTx。
func ApplyCheckoutTx(ctx context.Context, tx pgx.Tx, req CheckoutApplyRequest) error {
	_, err := ApplyCheckoutWithResultTx(ctx, tx, req)
	return err
}

// ApplyCheckoutWithResultTx 在 POS 结账事务内完成会员余额原子扣减、月卡核销与按杯权责折算、积分变更、自动升档与优惠审计落账。
// 函数内部强制按 members -> member_passes 顺序加锁并全部采用 SQL 相对增量 + 前置条件守卫，消除隐式锁依赖与 Lost Update。
func ApplyCheckoutWithResultTx(ctx context.Context, tx pgx.Tx, req CheckoutApplyRequest) (CheckoutApplyResult, error) {
	var out CheckoutApplyResult
	actor := platform.OperationActor(ctx)
	p := req.Pricing
	if p.ManualDiscountCents > 0 || (p.DiscountRuleID != nil && p.DiscountLabel != "") {
		subj := req.SpotLabel
		if req.Member != nil {
			subj += " · " + req.Member.Name
		}
		detail := p.DiscountLabel
		if detail == "" {
			detail = "人工折扣"
		}
		if p.ManualDiscountCents > 0 {
			detail += fmt.Sprintf("（优惠 %s）", platform.PriceText(p.ManualDiscountCents))
		}
		if p.DiscountNote != "" {
			detail += " · " + p.DiscountNote
		}
		if err := platform.LogOperation(ctx, tx, platform.OpDiscount, subj, detail); err != nil {
			return out, err
		}
	}

	if req.Member == nil {
		return out, nil
	}
	m := req.Member
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	// 0. 显式锁住 members 行读取最新余额/积分/累计消费（若外层已按全局锁序锁定则重入无额外开销，未锁定则自动按 members -> member_passes 补锁）
	var curBal, curPrincipal, curPoints int
	var curLifetime int64
	var curTierID *int64
	err := tx.QueryRow(ctx, `
		select balance_cents, principal_balance_cents, points, lifetime_spent_cents, tier_id
		from members where id=$1 for update`, m.ID).
		Scan(&curBal, &curPrincipal, &curPoints, &curLifetime, &curTierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return out, err
	}

	// 1. 复核并原子写入月卡核销与按杯权责确认额
	if p.PassCupsUsed > 0 && p.MemberPassID != nil {
		if m.ActivePass == nil || m.ActivePass.ID != *p.MemberPassID {
			return out, platform.UserErr("月卡状态已变更，请刷新后重试")
		}
		var dbPrice, dbDaily, dbTotal, dbDur, dbUsedTotal, dbRecognized int
		var dbStatus string
		var dbStarts, dbExpires time.Time
		err := tx.QueryRow(ctx, `
			select price_cents, daily_limit, total_limit, duration_days, used_total, recognized_cents,
			       status, starts_at, expires_at
			from member_passes
			where id=$1 and member_id=$2
			for update`, *p.MemberPassID, m.ID).
			Scan(&dbPrice, &dbDaily, &dbTotal, &dbDur, &dbUsedTotal, &dbRecognized, &dbStatus, &dbStarts, &dbExpires)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, platform.UserErr("月卡状态已变更，请刷新后重试")
		}
		if err != nil {
			return out, err
		}
		if dbStatus != "active" || dbStarts.After(now) || !dbExpires.After(now) {
			return out, platform.UserErr("月卡已失效或尚未生效")
		}
		if dbTotal > 0 && dbUsedTotal+p.PassCupsUsed > dbTotal {
			return out, platform.UserErr("月卡总核销次数不足")
		}
		bizDay := platform.BusinessDayKey(now)
		var usedToday int
		if err := tx.QueryRow(ctx, `select coalesce(sum(cups), 0)::int
			from member_pass_usages where member_pass_id=$1 and business_day=$2 and voided_at is null`,
			*p.MemberPassID, bizDay).Scan(&usedToday); err != nil {
			return out, err
		}
		if dbDaily > 0 && usedToday+p.PassCupsUsed > dbDaily {
			return out, platform.UserErr("月卡今日可用免单杯数已用完")
		}

		recDelta := CalcPassRecognizedCents(dbPrice, dbTotal, dbDaily, dbDur, dbUsedTotal, p.PassCupsUsed, dbRecognized)
		ct, err := tx.Exec(ctx, `update member_passes
			set used_total = used_total + $2,
			    recognized_cents = recognized_cents + $3
			where id = $1
			  and status = 'active'
			  and (total_limit = 0 or used_total + $2 <= total_limit)`,
			*p.MemberPassID, p.PassCupsUsed, recDelta)
		if err != nil {
			return out, err
		}
		if ct.RowsAffected() != 1 {
			return out, platform.UserErr("月卡状态已变更或总核销次数不足，请刷新后重试")
		}

		saved := p.PassQuotaSavedCents
		if saved <= 0 {
			saved = p.PassDiscountCents
		}
		if _, err := tx.Exec(ctx, `insert into member_pass_usages
			(member_pass_id, member_id, order_id, payment_id, business_day, cups, saved_cents, recognized_cents)
			values ($1,$2,$3,$4,$5,$6,$7,$8)`,
			*p.MemberPassID, m.ID, req.OrderID, req.PaymentID, bizDay, p.PassCupsUsed, saved, recDelta); err != nil {
			return out, err
		}
		out.PassRecognizedCents = recDelta
	}

	// 2. 校验余额与积分并计算相对变动额
	if p.BalancePaidCents > 0 && curBal < p.BalancePaidCents {
		return out, platform.UserErr("会员储值余额不足，请刷新核对")
	}
	if p.PointsSpent > 0 && curPoints < p.PointsSpent {
		return out, platform.UserErr("会员积分不足，请刷新核对")
	}
	principalDeduct := 0
	if p.BalancePaidCents > 0 {
		principalDeduct = roundPrincipalDelta(curPrincipal, curBal, p.BalancePaidCents)
	}
	pointsAfterRedeem := curPoints - p.PointsSpent
	earned := p.PointsEarned
	if earned > 0 && int64(pointsAfterRedeem)+int64(earned) > math.MaxInt32 {
		earned = math.MaxInt32 - pointsAfterRedeem
	}
	if earned < 0 {
		earned = 0
	}

	// 3. 相对增量原子更新 members（带 balance_cents >= $2 和 points >= $4 条件守卫）
	newLifetime := curLifetime + p.LifetimeSpentDelta
	nextTierID, err := resolveNextTierTx(ctx, tx, curTierID, newLifetime)
	if err != nil {
		return out, err
	}

	var newBal, newPrincipal, newPoints int
	err = tx.QueryRow(ctx, `update members
		set balance_cents = balance_cents - $2,
		    principal_balance_cents = greatest(0, least(balance_cents - $2, principal_balance_cents - $3)),
		    points = points - $4 + $5,
		    lifetime_spent_cents = lifetime_spent_cents + $6,
		    lifetime_orders = lifetime_orders + case
		        when $7 > 0 and not exists (
		            select 1 from payments
		            where order_id = $9
		              and amount_cents > 0
		              and refunded_at is null
		              and id <> $10
		        ) then 1 else 0 end,
		    tier_id = $8,
		    updated_at = now()
		where id = $1
		  and balance_cents >= $2
		  and points >= $4
		returning balance_cents, principal_balance_cents, points`,
		m.ID, p.BalancePaidCents, principalDeduct, p.PointsSpent, earned, p.LifetimeSpentDelta, p.AmountCents, nextTierID, req.OrderID, req.PaymentID).
		Scan(&newBal, &newPrincipal, &newPoints)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, platform.UserErr("会员储值余额或积分不足，请刷新核对")
	}
	if err != nil {
		return out, err
	}

	// 4. 写入不可变储值与积分流水（严格对齐 DB 更新后的最新余额/积分）
	if p.BalancePaidCents > 0 {
		principalDelta := newPrincipal - curPrincipal
		out.PrincipalDeltaCents = principalDelta
		if _, err := tx.Exec(ctx, `insert into member_balance_txns
			(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, payment_id, actor, note)
			values ($1, 'consume', $2, $3, $4, 'balance', $5, $6, $7)`,
			m.ID, -p.BalancePaidCents, principalDelta, newBal, req.PaymentID, actor, req.SpotLabel); err != nil {
			return out, err
		}
	}
	if p.PointsSpent > 0 {
		if _, err := tx.Exec(ctx, `insert into member_point_txns
			(member_id, kind, delta_points, points_after, payment_id, actor, note)
			values ($1, 'redeem', $2, $3, $4, $5, $6)`,
			m.ID, -p.PointsSpent, pointsAfterRedeem, req.PaymentID, actor, req.SpotLabel+" 抵现"); err != nil {
			return out, err
		}
	}
	if earned > 0 {
		out.PointsEarned = earned
		if _, err := tx.Exec(ctx, `insert into member_point_txns
			(member_id, kind, delta_points, points_after, payment_id, actor, note)
			values ($1, 'earn', $2, $3, $4, $5, $6)`,
			m.ID, earned, newPoints, req.PaymentID, actor, req.SpotLabel+" 消费"); err != nil {
			return out, err
		}
	}
	return out, nil
}

// FreeFlowPurchaseApplyRequest 描述开通畅饮券收费时对绑定会员的累计消费、订单计数、积分与自动升档写入请求。
type FreeFlowPurchaseApplyRequest struct {
	PaymentID    int64
	SpotLabel    string
	RuleName     string
	Member       *MemberSnapshot
	FeeCents     int
	PointsEarned int
}

// ApplyFreeFlowPurchaseTx 在单人畅饮收费事务内以相对增量计入会员累计消费与累计订单(+1)，并发放畅饮券购票积分。
func ApplyFreeFlowPurchaseTx(ctx context.Context, tx pgx.Tx, req FreeFlowPurchaseApplyRequest) error {
	if req.Member == nil || req.FeeCents <= 0 {
		return nil
	}
	m := req.Member
	var curPoints int
	var curLifetime int64
	var curTierID *int64
	err := tx.QueryRow(ctx, `select points, lifetime_spent_cents, tier_id from members where id=$1 for update`, m.ID).
		Scan(&curPoints, &curLifetime, &curTierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return err
	}

	earned := req.PointsEarned
	if earned > 0 && int64(curPoints)+int64(earned) > math.MaxInt32 {
		earned = math.MaxInt32 - curPoints
	}
	if earned < 0 {
		earned = 0
	}
	newLifetime := curLifetime + int64(req.FeeCents)
	nextTierID, err := resolveNextTierTx(ctx, tx, curTierID, newLifetime)
	if err != nil {
		return err
	}

	var newPoints int
	if err := tx.QueryRow(ctx, `update members
		set points = points + $2,
		    lifetime_spent_cents = lifetime_spent_cents + $3,
		    lifetime_orders = lifetime_orders + case
		        when not exists (
		            select 1 from payments p1
		            join payments p2 on p2.order_id = p1.order_id
		            where p1.id = $5
		              and p2.amount_cents > 0
		              and p2.refunded_at is null
		              and p2.id <> p1.id
		        ) then 1 else 0 end,
		    tier_id = $4,
		    updated_at = now()
		where id = $1
		returning points`,
		m.ID, earned, req.FeeCents, nextTierID, req.PaymentID).Scan(&newPoints); err != nil {
		return err
	}

	if earned > 0 {
		if _, err := tx.Exec(ctx, `insert into member_point_txns
			(member_id, kind, delta_points, points_after, payment_id, actor, note)
			values ($1, 'earn', $2, $3, $4, $5, $6)`,
			m.ID, earned, newPoints, req.PaymentID, platform.OperationActor(ctx),
			req.SpotLabel+" 畅饮券 · "+req.RuleName); err != nil {
			return err
		}
	}
	return nil
}

// CheckoutReverseParams 描述整笔 POS 支付单退单冲正时需回滚的会员储值、月卡、积分与累计消费参数。
type CheckoutReverseParams struct {
	PaymentID                     int64
	OrderID                       int64
	MemberID                      int64
	OrderHasOtherPositivePayments bool
	AmountCents                   int
	BalancePaidCents              int
	PointsEarned                  int
	PointsSpent                   int
	Note                          string
}

// CheckoutReverseResult 汇总单笔支付冲正实际退回的本金、恢复月卡杯数、冲回月卡权责额与积分净变动。
type CheckoutReverseResult struct {
	PrincipalRefundCents   int
	PassCupsRestored       int
	PassRecognizedReversed int
	PointsDelta            int
}

// ReverseCheckoutLoyaltyTx 在退单事务内按 members -> member_passes 顺序完整冲正一笔支付关联的储值、月卡核销、积分与累计消费。
func ReverseCheckoutLoyaltyTx(ctx context.Context, tx pgx.Tx, params CheckoutReverseParams) (CheckoutReverseResult, error) {
	var res CheckoutReverseResult
	if params.MemberID <= 0 {
		return res, nil
	}
	note, err := validateLoyaltyNote(params.Note)
	if err != nil {
		return res, err
	}
	if note == "" {
		note = "退单冲正"
	}
	actor := platform.OperationActor(ctx)

	// 1. 严格先锁 members 行
	var curBal, curPrincipal, curPoints int
	var curLifetime int64
	var curTierID *int64
	err = tx.QueryRow(ctx, `
		select balance_cents, principal_balance_cents, points, lifetime_spent_cents, tier_id
		from members where id=$1 for update`, params.MemberID).
		Scan(&curBal, &curPrincipal, &curPoints, &curLifetime, &curTierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, platform.UserErr("找不到这个会员")
	}
	if err != nil {
		return res, err
	}

	// 2. 退回储值余额与精确原比例本金
	if params.BalancePaidCents > 0 {
		if int64(curBal)+int64(params.BalancePaidCents) > math.MaxInt32 {
			return res, platform.UserErr("退回后储值余额超出系统上限")
		}
		origPrincipal := params.BalancePaidCents
		var consumePrincipalDelta int
		cerr := tx.QueryRow(ctx, `
			select principal_delta_cents
			from member_balance_txns
			where payment_id=$1 and member_id=$2 and kind='consume'
			order by id asc limit 1`, params.PaymentID, params.MemberID).Scan(&consumePrincipalDelta)
		if cerr == nil {
			origPrincipal = max(0, min(-consumePrincipalDelta, params.BalancePaidCents))
		} else if !errors.Is(cerr, pgx.ErrNoRows) {
			return res, cerr
		}

		var newBal, newPrincipal int
		if err := tx.QueryRow(ctx, `update members
			set balance_cents = balance_cents + $2,
			    principal_balance_cents = least(balance_cents + $2, principal_balance_cents + $3),
			    updated_at = now()
			where id = $1
			returning balance_cents, principal_balance_cents`,
			params.MemberID, params.BalancePaidCents, origPrincipal).Scan(&newBal, &newPrincipal); err != nil {
			return res, err
		}
		actualPrincipal := newPrincipal - curPrincipal
		res.PrincipalRefundCents = actualPrincipal
		var payIDPtr *int64
		if params.PaymentID > 0 {
			pid := params.PaymentID
			payIDPtr = &pid
		}
		if _, err := tx.Exec(ctx, `insert into member_balance_txns
			(member_id, kind, delta_cents, principal_delta_cents, balance_after_cents, pay_method, payment_id, actor, note)
			values ($1, 'refund', $2, $3, $4, 'balance', $5, $6, $7)`,
			params.MemberID, params.BalancePaidCents, actualPrincipal, newBal, payIDPtr, actor, note); err != nil {
			return res, err
		}
	}

	// 3. 冲正该支付单关联的全部未作废月卡核销记录并按 pass_id ASC 回减月卡计数与权责确认额
	if params.PaymentID > 0 {
		type usageAgg struct {
			passID int64
			cups   int
			rec    int
		}
		urows, err := tx.Query(ctx, `
			select member_pass_id, cups, recognized_cents
			from member_pass_usages
			where payment_id=$1 and member_id=$2 and voided_at is null
			order by member_pass_id asc, id asc
			for update`, params.PaymentID, params.MemberID)
		if err != nil {
			return res, err
		}
		var aggs []usageAgg
		idxByPass := make(map[int64]int)
		for urows.Next() {
			var pid int64
			var cups, rec int
			if err := urows.Scan(&pid, &cups, &rec); err != nil {
				urows.Close()
				return res, err
			}
			if idx, ok := idxByPass[pid]; ok {
				aggs[idx].cups += cups
				aggs[idx].rec += rec
			} else {
				idxByPass[pid] = len(aggs)
				aggs = append(aggs, usageAgg{passID: pid, cups: cups, rec: rec})
			}
		}
		urows.Close()
		if err := urows.Err(); err != nil {
			return res, err
		}
		if len(aggs) > 0 {
			if _, err := tx.Exec(ctx, `update member_pass_usages
				set voided_at = now()
				where payment_id=$1 and member_id=$2 and voided_at is null`,
				params.PaymentID, params.MemberID); err != nil {
				return res, err
			}
			for _, a := range aggs {
				if _, err := tx.Exec(ctx, `update member_passes
					set used_total = greatest(used_total - $2, 0),
					    recognized_cents = greatest(recognized_cents - $3, 0)
					where id = $1 and member_id = $4`,
					a.passID, a.cups, a.rec, params.MemberID); err != nil {
					return res, err
				}
				res.PassCupsRestored += a.cups
				res.PassRecognizedReversed += a.rec
			}
		}
	}

	// 4. 积分回冲（退还抵扣分 - 扣回实发分，结果夹断在 [0, MaxInt32]）
	reqPointsDelta := params.PointsSpent - params.PointsEarned
	if reqPointsDelta != 0 {
		var newPoints int
		if err := tx.QueryRow(ctx, `update members
			set points = least(2147483647, greatest(points::bigint + $2::bigint, 0))::integer,
			    updated_at = now()
			where id = $1
			returning points`, params.MemberID, reqPointsDelta).Scan(&newPoints); err != nil {
			return res, err
		}
		actualPointsDelta := newPoints - curPoints
		res.PointsDelta = actualPointsDelta
		var payIDPtr *int64
		if params.PaymentID > 0 {
			pid := params.PaymentID
			payIDPtr = &pid
		}
		if _, err := tx.Exec(ctx, `insert into member_point_txns
			(member_id, kind, delta_points, points_after, payment_id, actor, note)
			values ($1, 'adjust', $2, $3, $4, $5, $6)`,
			params.MemberID, actualPointsDelta, newPoints, payIDPtr, actor, note); err != nil {
			return res, err
		}
	}

	// 5. 回减累计消费、累计订单数并重算自动等级（保护手工高折 VIP）
	spentDec := int64(max(params.AmountCents, 0))
	orderDec := 0
	if !params.OrderHasOtherPositivePayments && params.AmountCents > 0 {
		orderDec = 1
	}
	newLifetime := max(curLifetime-spentDec, int64(0))
	nextTierID, err := resolveTierAfterRefundTx(ctx, tx, curTierID, curLifetime, newLifetime)
	if err != nil {
		return res, err
	}
	if _, err := tx.Exec(ctx, `update members
		set lifetime_spent_cents = greatest(lifetime_spent_cents - $2, 0),
		    lifetime_orders = greatest(lifetime_orders - $3, 0),
		    tier_id = $4,
		    updated_at = now()
		where id = $1`,
		params.MemberID, spentDec, orderDec, nextTierID); err != nil {
		return res, err
	}
	return res, nil
}

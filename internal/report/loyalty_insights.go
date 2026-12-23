package report

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
)

// LoyaltyInsights 汇总统计周期内的优惠让利、储值消耗与充值/售卡预收资金、月卡折算营收与赠金折让，以及当前在效会员/余额/月卡负债快照。
type LoyaltyInsights struct {
	DiscountTotal              int64
	FreeFlowRevenueCents       int64
	FreeFlowCups               int64
	PassCupsRedeemed           int64
	PassSavedCents             int64
	PassRecognizedCents        int64
	BonusDiscountCents         int64
	BalanceConsumedCents       int64 // 仅计 POS 储值扣款（不再静默混入储值购月卡）
	BalancePassBuyCents        int64 // 储值余额购月卡独立列示
	BalanceAdjustCents         int64
	ExternalReceivedCents      int64
	RechargeCashCents          int64
	RechargeBonusCents         int64
	PassSalesCashCents         int64 // 外部渠道售卡净实收（已扣期内退卡退款）
	TotalMembers               int64
	ActiveMembers              int64
	TotalBalanceLiability      int64
	PassDeferredLiabilityCents int64
	ActivePasses               int64
}

func (l LoyaltyInsights) TotalCashInflowCents() int64 {
	return l.ExternalReceivedCents + l.RechargeCashCents + l.PassSalesCashCents
}

func (l LoyaltyInsights) DiscountTotalText() string { return platform.MoneyText64(l.DiscountTotal) }
func (l LoyaltyInsights) FreeFlowRevenueText() string {
	return platform.MoneyText64(l.FreeFlowRevenueCents)
}
func (l LoyaltyInsights) PassSavedText() string { return platform.MoneyText64(l.PassSavedCents) }
func (l LoyaltyInsights) PassRecognizedText() string {
	return platform.MoneyText64(l.PassRecognizedCents)
}
func (l LoyaltyInsights) BonusDiscountText() string {
	return platform.MoneyText64(l.BonusDiscountCents)
}
func (l LoyaltyInsights) BalanceConsumedText() string {
	return platform.MoneyText64(l.BalanceConsumedCents)
}
func (l LoyaltyInsights) BalancePassBuyText() string {
	return platform.MoneyText64(l.BalancePassBuyCents)
}
func (l LoyaltyInsights) BalanceAdjustText() string {
	if l.BalanceAdjustCents > 0 {
		return "+" + platform.MoneyText64(l.BalanceAdjustCents)
	}
	return platform.MoneyText64(l.BalanceAdjustCents)
}
func (l LoyaltyInsights) ExternalReceivedText() string {
	return platform.MoneyText64(l.ExternalReceivedCents)
}
func (l LoyaltyInsights) RechargeCashText() string {
	return platform.MoneyText64(l.RechargeCashCents)
}
func (l LoyaltyInsights) RechargeBonusText() string {
	return platform.MoneyText64(l.RechargeBonusCents)
}
func (l LoyaltyInsights) PassSalesCashText() string {
	return platform.MoneyText64(l.PassSalesCashCents)
}
func (l LoyaltyInsights) TotalCashInflowText() string {
	return platform.MoneyText64(l.TotalCashInflowCents())
}
func (l LoyaltyInsights) TotalBalanceLiabilityText() string {
	return platform.MoneyText64(l.TotalBalanceLiability)
}
func (l LoyaltyInsights) PassDeferredLiabilityText() string {
	return platform.MoneyText64(l.PassDeferredLiabilityCents)
}

// LoadLoyaltyInsights 在调用方只读 RepeatableRead 事务快照内聚合会员与优惠资金指标。
func LoadLoyaltyInsights(ctx context.Context, tx pgx.Tx, start, end, now time.Time) (LoyaltyInsights, error) {
	paySum, err := loadPaymentsPeriodSummary(ctx, tx, start, end)
	if err != nil {
		return LoyaltyInsights{}, err
	}
	return loadLoyaltyInsightsWithSummary(ctx, tx, start, end, now, paySum)
}

func loadLoyaltyInsightsWithSummary(ctx context.Context, tx pgx.Tx, start, end, now time.Time, paySum paymentsPeriodSummary) (LoyaltyInsights, error) {
	out := LoyaltyInsights{
		DiscountTotal:         paySum.discountTotal,
		PassSavedCents:        paySum.passSavedCents,
		BalanceConsumedCents:  paySum.balancePaidCents,
		ExternalReceivedCents: paySum.externalReceivedCents,
	}

	if err := tx.QueryRow(ctx, `
		select coalesce(sum(coalesce(i.paid_cents, i.unit_cents::bigint * i.qty)) filter (where i.kind = 'free_flow'), 0)::bigint,
		       coalesce(sum(i.qty) filter (where i.kind = 'beer' and i.free_flow_id is not null), 0)::bigint
		from order_items i
		left join payments p on p.id = i.payment_id
		where i.paid_at >= $1 and i.paid_at < $2
		  and (p.id is null or p.refunded_at is null)`, start, end).
		Scan(&out.FreeFlowRevenueCents, &out.FreeFlowCups); err != nil {
		return out, err
	}

	if err := tx.QueryRow(ctx, `
		select coalesce(sum(u.cups), 0)::bigint,
		       coalesce(sum(u.recognized_cents), 0)::bigint
		from member_pass_usages u
		left join payments p on p.id = u.payment_id
		where u.voided_at is null
		  and u.created_at >= $1 and u.created_at < $2
		  and (p.id is null or p.refunded_at is null)`, start, end).
		Scan(&out.PassCupsRedeemed, &out.PassRecognizedCents); err != nil {
		return out, err
	}

	if err := tx.QueryRow(ctx, `
		select coalesce(sum(t.delta_cents) filter (where t.kind = 'recharge'), 0)::bigint,
		       coalesce(sum(t.delta_cents) filter (where t.kind = 'recharge_bonus'), 0)::bigint,
		       coalesce(sum(-t.delta_cents) filter (where t.kind = 'pass_buy'), 0)::bigint,
		       coalesce(sum(t.delta_cents) filter (where t.kind = 'adjust' or (t.kind = 'refund' and t.payment_id is null)), 0)::bigint,
		       coalesce(sum(greatest(abs(t.delta_cents) - abs(t.principal_delta_cents), 0))
		           filter (where t.kind = 'consume' and (p.id is null or p.refunded_at is null)), 0)::bigint
		from member_balance_txns t
		left join payments p on p.id = t.payment_id
		where t.created_at >= $1 and t.created_at < $2`, start, end).
		Scan(&out.RechargeCashCents, &out.RechargeBonusCents, &out.BalancePassBuyCents, &out.BalanceAdjustCents, &out.BonusDiscountCents); err != nil {
		return out, err
	}

	// 外部售卡现金流入扣除期内发生的外部退卡退款，排除储值余额购卡（储值已在充值时计入现金流入）。
	if err := tx.QueryRow(ctx, `
		select coalesce(sum(price_cents) filter (where created_at >= $1 and created_at < $2), 0)::bigint
		       - coalesce(sum(refund_cents) filter (
		           where refund_cents > 0
		             and coalesce(refunded_at, created_at) >= $1
		             and coalesce(refunded_at, created_at) < $2
		       ), 0)::bigint
		from member_passes
		where pay_method <> 'balance'
		  and (
		      (created_at >= $1 and created_at < $2)
		      or (refund_cents > 0 and coalesce(refunded_at, created_at) >= $1 and coalesce(refunded_at, created_at) < $2)
		  )`, start, end).
		Scan(&out.PassSalesCashCents); err != nil {
		return out, err
	}

	if err := tx.QueryRow(ctx, `
		select count(*)::bigint,
		       count(*) filter (where active)::bigint,
		       coalesce(sum(balance_cents), 0)::bigint,
		       (select count(*)::bigint from member_passes
		        where status='active' and starts_at <= $1 and expires_at > $1
		          and not (benefit_type = 'free_quota' and total_limit > 0 and used_total >= total_limit)),
		       (select coalesce(sum(
		            case
		                when benefit_type = 'discount' then
		                    round(
		                        greatest(price_cents - refund_cents, 0)::numeric
		                        * greatest(0, extract(epoch from (expires_at - greatest(starts_at, $1))))
		                        / greatest(1, extract(epoch from (expires_at - starts_at)))
		                    )::bigint
		                when benefit_type = 'free_quota' and total_limit > 0 and used_total >= total_limit then
		                    0::bigint
		                else
		                    greatest(price_cents - recognized_cents - refund_cents, 0)::bigint
		            end
		        ), 0)::bigint
		        from member_passes
		        where status = 'active' and expires_at > $1)
		from members`, now).
		Scan(&out.TotalMembers, &out.ActiveMembers, &out.TotalBalanceLiability, &out.ActivePasses, &out.PassDeferredLiabilityCents); err != nil {
		return out, err
	}
	return out, nil
}

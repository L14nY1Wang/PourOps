package report

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"pourops/internal/platform"
)

// PassPlanCampaignRow 按月卡方案统计期内售卡、退卡、核销折算营收、到期余值结转、桶装成本与期末递延负债。
type PassPlanCampaignRow struct {
	PlanID                 int64
	PlanName               string
	BenefitType            string // free_quota | discount | hybrid
	IssuedCount            int64
	SalesCashCents         int64 // 期内售卡实付扣除期内退卡额
	RefundedCents          int64 // 期内退卡额
	RedeemedCups           int64 // 期内核销杯数
	RecognizedCents        int64 // 期内确认营收（免杯/混合卡按杯折算；纯折扣卡按重叠有效期线性折算）
	BreakageCents          int64 // 期内到期且未作废卡的未核销余值结转
	PourCostCents          int64 // 关联月卡核销杯的桶装成本
	NetProfitCents         int64 // RecognizedCents + BreakageCents - PourCostCents
	MarginPct              float64
	DeferredLiabilityCents int64 // 期末（end）在效未履约余额
}

func (r PassPlanCampaignRow) BenefitTypeLabel() string {
	switch r.BenefitType {
	case "free_quota":
		return "免单杯数卡"
	case "discount":
		return "包月折扣卡"
	case "hybrid":
		return "免杯+折扣卡"
	default:
		return r.BenefitType
	}
}
func (r PassPlanCampaignRow) TotalRevenueCents() int64 { return r.RecognizedCents + r.BreakageCents }
func (r PassPlanCampaignRow) SalesCashText() string    { return platform.MoneyText64(r.SalesCashCents) }
func (r PassPlanCampaignRow) RefundedText() string     { return platform.MoneyText64(r.RefundedCents) }
func (r PassPlanCampaignRow) RecognizedText() string   { return platform.MoneyText64(r.RecognizedCents) }
func (r PassPlanCampaignRow) BreakageText() string     { return platform.MoneyText64(r.BreakageCents) }
func (r PassPlanCampaignRow) PourCostText() string     { return platform.MoneyText64(r.PourCostCents) }
func (r PassPlanCampaignRow) NetProfitText() string    { return platform.MoneyText64(r.NetProfitCents) }
func (r PassPlanCampaignRow) DeferredLiabilityText() string {
	return platform.MoneyText64(r.DeferredLiabilityCents)
}
func (r PassPlanCampaignRow) MarginText() string {
	return ratioPercentText(r.NetProfitCents, r.RecognizedCents+r.BreakageCents)
}

// FreeFlowCampaignRow 按畅饮活动规则统计期内开通人次、畅饮实收、出酒杯数/毫升与真实桶装成本盈亏。
type FreeFlowCampaignRow struct {
	RuleID         int64
	RuleName       string
	Sessions       int64
	RevenueCents   int64
	Cups           int64
	ML             int64
	PourCostCents  int64
	NetProfitCents int64
	MarginPct      float64
}

func (r FreeFlowCampaignRow) RevenueText() string   { return platform.MoneyText64(r.RevenueCents) }
func (r FreeFlowCampaignRow) PourCostText() string  { return platform.MoneyText64(r.PourCostCents) }
func (r FreeFlowCampaignRow) NetProfitText() string { return platform.MoneyText64(r.NetProfitCents) }
func (r FreeFlowCampaignRow) MarginText() string {
	return ratioPercentText(r.NetProfitCents, r.RevenueCents)
}
func (r FreeFlowCampaignRow) AvgCupsText() string {
	if r.Sessions <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f 杯/人", float64(r.Cups)/float64(r.Sessions))
}
func (r FreeFlowCampaignRow) MLText() string {
	if r.ML < 1000 {
		return fmt.Sprintf("%dml", r.ML)
	}
	return fmt.Sprintf("%.1fL", float64(r.ML)/1000)
}

// DiscountCampaignRow 按折扣规则（percent/fixed/round_down/comp）统计期内使用笔数、原价、折让、实收与真实毛利。
type DiscountCampaignRow struct {
	RuleID          int64
	RuleName        string
	Kind            string // percent | fixed | round_down | comp
	UseCount        int64
	GrossCents      int64
	DiscountCents   int64
	NetRevenueCents int64
	CostCents       int64
	NetProfitCents  int64
	MarginPct       float64
}

func (r DiscountCampaignRow) KindLabel() string {
	switch r.Kind {
	case "percent":
		return "打折"
	case "fixed":
		return "立减"
	case "round_down":
		return "抹零"
	case "comp":
		return "免单"
	default:
		return r.Kind
	}
}
func (r DiscountCampaignRow) GrossText() string      { return platform.MoneyText64(r.GrossCents) }
func (r DiscountCampaignRow) DiscountText() string   { return platform.MoneyText64(r.DiscountCents) }
func (r DiscountCampaignRow) NetRevenueText() string { return platform.MoneyText64(r.NetRevenueCents) }
func (r DiscountCampaignRow) CostText() string       { return platform.MoneyText64(r.CostCents) }
func (r DiscountCampaignRow) NetProfitText() string  { return platform.MoneyText64(r.NetProfitCents) }
func (r DiscountCampaignRow) MarginText() string {
	return ratioPercentText(r.NetProfitCents, r.NetRevenueCents)
}

// StoredValueCampaignSummary 汇总期内储值充值、赠金发放、本金/赠金消耗拆分以及当前本金与赠金余额快照。
type StoredValueCampaignSummary struct {
	RechargeCount                  int64
	RechargeCashCents              int64
	BonusGrantedCents              int64
	PrincipalConsumedCents         int64
	BonusConsumedCents             int64
	CurrentPrincipalLiabilityCents int64
	CurrentBonusBalanceCents       int64
}

func (s StoredValueCampaignSummary) TotalConsumedCents() int64 {
	return s.PrincipalConsumedCents + s.BonusConsumedCents
}
func (s StoredValueCampaignSummary) RechargeCashText() string {
	return platform.MoneyText64(s.RechargeCashCents)
}
func (s StoredValueCampaignSummary) BonusGrantedText() string {
	return platform.MoneyText64(s.BonusGrantedCents)
}
func (s StoredValueCampaignSummary) PrincipalConsumedText() string {
	return platform.MoneyText64(s.PrincipalConsumedCents)
}
func (s StoredValueCampaignSummary) BonusConsumedText() string {
	return platform.MoneyText64(s.BonusConsumedCents)
}
func (s StoredValueCampaignSummary) TotalConsumedText() string {
	return platform.MoneyText64(s.TotalConsumedCents())
}
func (s StoredValueCampaignSummary) CurrentPrincipalLiabilityText() string {
	return platform.MoneyText64(s.CurrentPrincipalLiabilityCents)
}
func (s StoredValueCampaignSummary) CurrentBonusBalanceText() string {
	return platform.MoneyText64(s.CurrentBonusBalanceCents)
}
func (s StoredValueCampaignSummary) HasData() bool {
	return s.RechargeCount > 0 || s.RechargeCashCents > 0 || s.BonusGrantedCents > 0 ||
		s.PrincipalConsumedCents > 0 || s.BonusConsumedCents > 0 ||
		s.CurrentPrincipalLiabilityCents > 0 || s.CurrentBonusBalanceCents > 0
}

// CampaignInsights 汇总营业日半开区间 [start, end) 内四类具体经营活动的营收、成本与盈亏表现。
type CampaignInsights struct {
	PassPlans                       []PassPlanCampaignRow
	FreeFlows                       []FreeFlowCampaignRow
	Discounts                       []DiscountCampaignRow
	StoredValue                     StoredValueCampaignSummary
	TotalRecognizedCents            int64
	TotalCostCents                  int64
	TotalProfitCents                int64
	TotalPassBreakageCents          int64
	TotalPassDeferredLiabilityCents int64
	HasData                         bool
}

func (c CampaignInsights) TotalRecognizedText() string {
	return platform.MoneyText64(c.TotalRecognizedCents)
}
func (c CampaignInsights) TotalCostText() string { return platform.MoneyText64(c.TotalCostCents) }
func (c CampaignInsights) TotalProfitText() string {
	return platform.MoneyText64(c.TotalProfitCents)
}
func (c CampaignInsights) TotalMarginText() string {
	return ratioPercentText(c.TotalProfitCents, c.TotalRecognizedCents)
}
func (c CampaignInsights) TotalPassBreakageText() string {
	return platform.MoneyText64(c.TotalPassBreakageCents)
}
func (c CampaignInsights) TotalPassDeferredLiabilityText() string {
	return platform.MoneyText64(c.TotalPassDeferredLiabilityCents)
}

func calcMarginPct(profit, revenue int64) float64 {
	if revenue <= 0 {
		return 0
	}
	return math.Round(float64(profit)*1000/float64(revenue)) / 10
}

// LoadCampaignInsights 按统一营业日半开区间 [start, end) 聚合月卡方案、畅饮活动、折扣规则与储值赠金专项盈亏。
func LoadCampaignInsights(ctx context.Context, q platform.Querier, start, end time.Time) (CampaignInsights, error) {
	var out CampaignInsights

	// 1. 按月卡方案统计：售卡/退卡/纯折扣卡线性折算/到期余值结转/期末递延负债 + 核销杯数/按杯折算/真实出酒成本
	passMap := make(map[string]*PassPlanCampaignRow)
	getPassRow := func(grp string, planID int64, planName, benefitType string) *PassPlanCampaignRow {
		r, ok := passMap[grp]
		if !ok {
			r = &PassPlanCampaignRow{
				PlanID:      planID,
				PlanName:    planName,
				BenefitType: benefitType,
			}
			passMap[grp] = r
		} else {
			if r.PlanID == 0 && planID > 0 {
				r.PlanID = planID
			}
			if r.PlanName == "" {
				r.PlanName = planName
			}
			if r.BenefitType == "" {
				r.BenefitType = benefitType
			}
		}
		return r
	}

	passRows, err := q.Query(ctx, `
		with scoped_passes as (
			select mp.*
			from member_passes mp
			where mp.created_at < $2
			  and (
			      mp.created_at >= $1
			      or mp.expires_at >= $1
			      or (mp.refund_cents > 0 and coalesce(mp.refunded_at, mp.created_at) >= $1 and coalesce(mp.refunded_at, mp.created_at) < $2)
			  )
		), usage_as_of_end as (
			select u.member_pass_id,
			       true as has_usage,
			       coalesce(sum(u.recognized_cents) filter (where u.voided_at is null and u.created_at < $2), 0)::bigint as rec_before_end,
			       coalesce(sum(u.cups) filter (where u.voided_at is null and u.created_at < $2), 0)::bigint as used_before_end
			from member_pass_usages u
			where u.member_pass_id in (select id from scoped_passes)
			group by u.member_pass_id
		)
		select case when mp.plan_id is not null then 'id:' || mp.plan_id::text else 'name:' || mp.plan_name end as grp,
		       max(coalesce(mp.plan_id, 0))::bigint as plan_id,
		       (array_agg(mp.plan_name order by mp.created_at desc, mp.id desc))[1] as plan_name,
		       (array_agg(mp.benefit_type order by mp.created_at desc, mp.id desc))[1] as benefit_type,
		       count(*) filter (where mp.created_at >= $1 and mp.created_at < $2)::bigint as issued_count,
		       coalesce(sum(mp.price_cents) filter (where mp.created_at >= $1 and mp.created_at < $2), 0)::bigint as issued_gross,
		       coalesce(sum(mp.refund_cents) filter (
		           where mp.refund_cents > 0
		             and coalesce(mp.refunded_at, mp.created_at) >= $1
		             and coalesce(mp.refunded_at, mp.created_at) < $2
		       ), 0)::bigint as refunded_cents,
		       coalesce(sum(
		           case
		               when mp.benefit_type <> 'discount' then 0::bigint
		               when mp.status = 'active' then
		                   round(
		                       greatest(mp.price_cents - mp.refund_cents, 0)::numeric
		                       * greatest(0, extract(epoch from (least(mp.expires_at, $2) - greatest(mp.starts_at, $1))))
		                       / greatest(1, extract(epoch from (mp.expires_at - mp.starts_at)))
		                   )::bigint
		               when mp.price_cents > mp.refund_cents then
		                   round(
		                       greatest(mp.price_cents - mp.refund_cents, 0)::numeric
		                       * greatest(0, extract(epoch from (least(least(mp.expires_at, coalesce(mp.refunded_at, mp.expires_at)), $2) - greatest(mp.starts_at, $1))))
		                       / greatest(1, extract(epoch from (least(mp.expires_at, coalesce(mp.refunded_at, mp.expires_at)) - mp.starts_at)))
		                   )::bigint
		               else 0::bigint
		           end
		       ), 0)::bigint as discount_recognized,
		       coalesce(sum(
		           case
		               when mp.status = 'active'
		                and mp.benefit_type <> 'discount'
		                and mp.expires_at >= $1 and mp.expires_at < $2
		               then greatest(mp.price_cents - mp.recognized_cents - mp.refund_cents, 0)::bigint
		               else 0::bigint
		           end
		       ), 0)::bigint as breakage_cents,
		       coalesce(sum(
		           case
		               when mp.status = 'active' and mp.created_at < $2 and mp.expires_at > $2 then
		                   case
		                       when mp.benefit_type = 'discount' then
		                           round(
		                               greatest(mp.price_cents - mp.refund_cents, 0)::numeric
		                               * greatest(0, extract(epoch from (mp.expires_at - greatest(mp.starts_at, $2))))
		                               / greatest(1, extract(epoch from (mp.expires_at - mp.starts_at)))
		                           )::bigint
		                       when mp.benefit_type = 'free_quota' and mp.total_limit > 0
		                        and (case when coalesce(ue.has_usage, false) then ue.used_before_end else mp.used_total::bigint end) >= mp.total_limit then
		                           0::bigint
		                       else
		                           greatest(
		                               mp.price_cents
		                               - (case when coalesce(ue.has_usage, false) then ue.rec_before_end else mp.recognized_cents::bigint end)
		                               - mp.refund_cents,
		                               0
		                           )::bigint
		                   end
		               else 0::bigint
		           end
		       ), 0)::bigint as deferred_liability
		from scoped_passes mp
		left join usage_as_of_end ue on ue.member_pass_id = mp.id
		group by 1`, start, end)
	if err != nil {
		return out, err
	}
	for passRows.Next() {
		var grp, planName, benefitType string
		var planID, issuedCount, issuedGross, refunded, discRec, breakage, deferred int64
		if err := passRows.Scan(&grp, &planID, &planName, &benefitType, &issuedCount, &issuedGross, &refunded, &discRec, &breakage, &deferred); err != nil {
			passRows.Close()
			return out, err
		}
		r := getPassRow(grp, planID, planName, benefitType)
		r.IssuedCount += issuedCount
		r.RefundedCents += refunded
		r.SalesCashCents += issuedGross - refunded
		r.RecognizedCents += discRec
		r.BreakageCents += breakage
		r.DeferredLiabilityCents += deferred
	}
	passRows.Close()
	if err := passRows.Err(); err != nil {
		return out, err
	}

	usageRows, err := q.Query(ctx, `
		with usage_base as (
			select u.id as usage_id,
			       u.payment_id,
			       u.cups::bigint as cups,
			       u.recognized_cents::bigint as rec_cents,
			       case when mp.plan_id is not null then 'id:' || mp.plan_id::text else 'name:' || mp.plan_name end as grp,
			       coalesce(mp.plan_id, 0)::bigint as plan_id,
			       mp.plan_name,
			       mp.benefit_type,
			       u.created_at
			from member_pass_usages u
			join member_passes mp on mp.id = u.member_pass_id
			left join payments pay on pay.id = u.payment_id
			where u.voided_at is null
			  and u.created_at >= $1 and u.created_at < $2
			  and (pay.id is null or pay.refunded_at is null)
		), keg_pour_pay as (
			select kp.payment_id,
			       kp.keg_id,
			       sum(kp.cups)::bigint as poured_cups,
			       sum(kp.ml)::bigint as poured_ml,
			       coalesce(sum(
			           case when coalesce(kp.cost_cents, 0) > 0 then kp.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * kp.ml / k.capacity_ml
			                else 0 end
			       ), 0) as poured_cost_exact
			from keg_pours kp
			join kegs k on k.id = kp.keg_id
			where kp.voided_at is null
			  and kp.payment_id in (select distinct payment_id from usage_base where payment_id is not null)
			group by kp.payment_id, kp.keg_id
		), item_pass_cost as (
			select ub.usage_id,
			       coalesce(round(sum(
			           case
			               when coalesce(kpp.poured_ml, 0) > 0 and oi.ml > 0 then
			                   kpp.poured_cost_exact * (oi.ml::numeric * oi.pass_redeemed_qty) / kpp.poured_ml
			               when coalesce(kpp.poured_cups, 0) > 0 then
			                   kpp.poured_cost_exact * oi.pass_redeemed_qty::numeric / kpp.poured_cups
			               when k.cost_cents > 0 and k.capacity_ml > 0 and oi.ml > 0 then
			                   k.cost_cents::numeric * oi.ml * oi.pass_redeemed_qty / k.capacity_ml
			               else 0
			           end
			       )), 0)::bigint as pour_cost
			from usage_base ub
			join order_items oi on oi.payment_id = ub.payment_id
			                   and oi.kind = 'beer'
			                   and oi.pass_redeemed_qty > 0
			join kegs k on k.id = oi.ref_id
			left join keg_pour_pay kpp on kpp.payment_id = ub.payment_id and kpp.keg_id = oi.ref_id
			group by ub.usage_id
		), fallback_pass_cost as (
			select ub.usage_id,
			       coalesce(round(sum(
			           case when coalesce(kp.cost_cents, 0) > 0 then kp.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * kp.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as pour_cost
			from usage_base ub
			join keg_pours kp on kp.payment_id = ub.payment_id
			                 and kp.voided_at is null
			                 and kp.promo_kind = 'pass'
			join kegs k on k.id = kp.keg_id
			where not exists (select 1 from item_pass_cost ipc where ipc.usage_id = ub.usage_id)
			group by ub.usage_id
		)
		select ub.grp,
		       max(ub.plan_id)::bigint,
		       (array_agg(ub.plan_name order by ub.created_at desc, ub.usage_id desc))[1],
		       (array_agg(ub.benefit_type order by ub.created_at desc, ub.usage_id desc))[1],
		       coalesce(sum(ub.cups), 0)::bigint,
		       coalesce(sum(case when ub.benefit_type <> 'discount' then ub.rec_cents else 0 end), 0)::bigint,
		       coalesce(sum(coalesce(ipc.pour_cost, fpc.pour_cost, 0)), 0)::bigint
		from usage_base ub
		left join item_pass_cost ipc on ipc.usage_id = ub.usage_id
		left join fallback_pass_cost fpc on fpc.usage_id = ub.usage_id
		group by ub.grp`, start, end)
	if err != nil {
		return out, err
	}
	for usageRows.Next() {
		var grp, planName, benefitType string
		var planID, cups, recCents, pourCost int64
		if err := usageRows.Scan(&grp, &planID, &planName, &benefitType, &cups, &recCents, &pourCost); err != nil {
			usageRows.Close()
			return out, err
		}
		r := getPassRow(grp, planID, planName, benefitType)
		r.RedeemedCups += cups
		r.RecognizedCents += recCents
		r.PourCostCents += pourCost
	}
	usageRows.Close()
	if err := usageRows.Err(); err != nil {
		return out, err
	}

	for _, r := range passMap {
		if r.IssuedCount == 0 && r.SalesCashCents == 0 && r.RefundedCents == 0 &&
			r.RedeemedCups == 0 && r.RecognizedCents == 0 && r.BreakageCents == 0 &&
			r.PourCostCents == 0 && r.DeferredLiabilityCents == 0 {
			continue
		}
		r.NetProfitCents = r.RecognizedCents + r.BreakageCents - r.PourCostCents
		r.MarginPct = calcMarginPct(r.NetProfitCents, r.RecognizedCents+r.BreakageCents)
		out.PassPlans = append(out.PassPlans, *r)
		out.TotalRecognizedCents += r.RecognizedCents + r.BreakageCents
		out.TotalCostCents += r.PourCostCents
		out.TotalPassBreakageCents += r.BreakageCents
		out.TotalPassDeferredLiabilityCents += r.DeferredLiabilityCents
	}
	slices.SortFunc(out.PassPlans, func(a, b PassPlanCampaignRow) int {
		if d := cmpInt64Desc(a.TotalRevenueCents(), b.TotalRevenueCents()); d != 0 {
			return d
		}
		if d := cmpInt64Desc(a.SalesCashCents, b.SalesCashCents); d != 0 {
			return d
		}
		if d := cmpInt64Desc(a.DeferredLiabilityCents, b.DeferredLiabilityCents); d != 0 {
			return d
		}
		return strings.Compare(a.PlanName, b.PlanName)
	})

	// 2. 按畅饮活动规则统计：排除已退款畅饮费与作废出酒
	ffRows, err := q.Query(ctx, `
		with ff_charges as (
			select ff.id as ff_id,
			       coalesce(ff.discount_rule_id, 0)::bigint as rule_id,
			       ff.rule_name,
			       i.paid_at,
			       i.id as item_id,
			       i.qty::bigint as sessions,
			       coalesce(i.paid_cents, i.unit_cents::bigint * i.qty)::bigint as rev
			from order_items i
			join order_free_flows ff on ff.id = i.free_flow_id
			left join payments pay on pay.id = i.payment_id
			where i.kind = 'free_flow'
			  and i.paid_at is not null
			  and i.paid_at >= $1 and i.paid_at < $2
			  and (pay.id is null or pay.refunded_at is null)
		), ff_sessions as (
			select ff_id,
			       max(rule_id)::bigint as rule_id,
			       (array_agg(rule_name order by paid_at desc, item_id desc))[1] as rule_name,
			       max(paid_at) as paid_at,
			       max(item_id) as item_id,
			       sum(sessions)::bigint as sessions,
			       sum(rev)::bigint as rev
			from ff_charges
			group by ff_id
		), ff_pours as (
			select pay.free_flow_id as ff_id,
			       coalesce(sum(p.cups), 0)::bigint as cups,
			       coalesce(sum(p.ml), 0)::bigint as ml,
			       coalesce(round(sum(
			           case when coalesce(p.cost_cents, 0) > 0 then p.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * p.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as pour_cost
			from keg_pours p
			join payments pay on pay.id = p.payment_id
			join kegs k on k.id = p.keg_id
			where p.voided_at is null
			  and pay.refunded_at is null
			  and pay.free_flow_id in (select ff_id from ff_sessions)
			  and (
			      p.promo_kind = 'free_flow'
			      or (
			          p.promo_kind = ''
			          and p.amount_cents = 0
			          and exists (
			              select 1 from order_items oi
			              where oi.payment_id = p.payment_id
			                and oi.kind = 'beer'
			                and oi.ref_id = p.keg_id
			                and oi.free_flow_id = pay.free_flow_id
			          )
			      )
			  )
			group by pay.free_flow_id
		)
		select case when s.rule_id > 0 then 'id:' || s.rule_id::text else 'name:' || s.rule_name end as grp,
		       max(s.rule_id)::bigint,
		       (array_agg(s.rule_name order by s.paid_at desc, s.item_id desc))[1],
		       coalesce(sum(s.sessions), 0)::bigint,
		       coalesce(sum(s.rev), 0)::bigint,
		       coalesce(sum(coalesce(fp.cups, 0)), 0)::bigint,
		       coalesce(sum(coalesce(fp.ml, 0)), 0)::bigint,
		       coalesce(sum(coalesce(fp.pour_cost, 0)), 0)::bigint
		from ff_sessions s
		left join ff_pours fp on fp.ff_id = s.ff_id
		group by 1`, start, end)
	if err != nil {
		return out, err
	}
	for ffRows.Next() {
		var grp string
		var r FreeFlowCampaignRow
		if err := ffRows.Scan(&grp, &r.RuleID, &r.RuleName, &r.Sessions, &r.RevenueCents, &r.Cups, &r.ML, &r.PourCostCents); err != nil {
			ffRows.Close()
			return out, err
		}
		r.NetProfitCents = r.RevenueCents - r.PourCostCents
		r.MarginPct = calcMarginPct(r.NetProfitCents, r.RevenueCents)
		out.FreeFlows = append(out.FreeFlows, r)
		out.TotalRecognizedCents += r.RevenueCents
		out.TotalCostCents += r.PourCostCents
	}
	ffRows.Close()
	if err := ffRows.Err(); err != nil {
		return out, err
	}
	slices.SortFunc(out.FreeFlows, func(a, b FreeFlowCampaignRow) int {
		if d := cmpInt64Desc(a.RevenueCents, b.RevenueCents); d != 0 {
			return d
		}
		if d := cmpInt64Desc(a.Sessions, b.Sessions); d != 0 {
			return d
		}
		return strings.Compare(a.RuleName, b.RuleName)
	})

	// 3. 按折扣规则（percent/fixed/round_down/comp）统计：预按 payment_id 聚合酒水与零售成本避免多表 JOIN 放大
	discRows, err := q.Query(ctx, `
		with disc_pays as (
			select p.id as payment_id,
			       dr.id as rule_id,
			       dr.name as rule_name,
			       dr.kind as kind,
			       greatest(coalesce(p.gross_cents, p.amount_cents) - p.free_flow_discount_cents - p.pass_discount_cents, 0)::bigint as gross_cents,
			       (case when p.manual_discount_cents > 0 then p.manual_discount_cents
			             else greatest(p.discount_cents - p.free_flow_discount_cents - p.pass_discount_cents, 0) end)::bigint as disc_cents,
			       p.amount_cents::bigint as net_cents
			from payments p
			join discount_rules dr on dr.id = p.discount_rule_id
			where p.created_at >= $1 and p.created_at < $2
			  and p.refunded_at is null
			  and dr.kind in ('percent', 'fixed', 'round_down', 'comp')
		), pay_keg_pours as (
			select kp.payment_id,
			       kp.keg_id,
			       sum(kp.cups)::bigint as poured_cups,
			       sum(kp.ml)::bigint as poured_ml,
			       coalesce(sum(
			           case when coalesce(kp.cost_cents, 0) > 0 then kp.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * kp.ml / k.capacity_ml
			                else 0 end
			       ), 0) as poured_cost_exact
			from keg_pours kp
			join kegs k on k.id = kp.keg_id
			where kp.voided_at is null
			  and kp.payment_id in (select payment_id from disc_pays)
			group by kp.payment_id, kp.keg_id
		), pay_item_beer_cost as (
			select oi.payment_id,
			       coalesce(round(sum(
			           case
			               when oi.free_flow_id is not null or oi.qty <= oi.pass_redeemed_qty then 0
			               when coalesce(pkp.poured_ml, 0) > 0 and oi.ml > 0 then
			                   pkp.poured_cost_exact * (oi.ml::numeric * (oi.qty - oi.pass_redeemed_qty)) / pkp.poured_ml
			               when coalesce(pkp.poured_cups, 0) > 0 then
			                   pkp.poured_cost_exact * (oi.qty - oi.pass_redeemed_qty)::numeric / pkp.poured_cups
			               when k.cost_cents > 0 and k.capacity_ml > 0 and oi.ml > 0 then
			                   k.cost_cents::numeric * oi.ml * (oi.qty - oi.pass_redeemed_qty) / k.capacity_ml
			               else 0
			           end
			       )), 0)::bigint as beer_cost
			from order_items oi
			join kegs k on k.id = oi.ref_id
			left join pay_keg_pours pkp on pkp.payment_id = oi.payment_id and pkp.keg_id = oi.ref_id
			where oi.kind = 'beer'
			  and oi.payment_id in (select payment_id from disc_pays)
			group by oi.payment_id
		), pay_fallback_beer_cost as (
			select kp.payment_id,
			       coalesce(round(sum(
			           case when coalesce(kp.cost_cents, 0) > 0 then kp.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * kp.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as beer_cost
			from keg_pours kp
			join kegs k on k.id = kp.keg_id
			where kp.voided_at is null
			  and kp.promo_kind not in ('pass', 'free_flow')
			  and kp.payment_id in (select payment_id from disc_pays)
			  and not exists (select 1 from order_items oi where oi.payment_id = kp.payment_id and oi.kind = 'beer')
			group by kp.payment_id
		), pay_retail_cost_direct as (
			select rs.payment_id,
			       coalesce(sum(rs.cost_cents), 0)::bigint as retail_cost
			from retail_sales rs
			where rs.voided_at is null
			  and rs.payment_id in (select payment_id from disc_pays)
			group by rs.payment_id
		), pay_retail_cost_fallback as (
			select oi.payment_id,
			       coalesce(sum(ri.cost_cents::bigint * oi.qty), 0)::bigint as retail_cost
			from order_items oi
			join retail_items ri on ri.id = oi.ref_id
			where oi.kind = 'retail'
			  and oi.payment_id in (select payment_id from disc_pays)
			  and not exists (select 1 from retail_sales rs where rs.payment_id = oi.payment_id)
			group by oi.payment_id
		)
		select dp.rule_id,
		       dp.rule_name,
		       dp.kind,
		       count(*)::bigint as use_count,
		       coalesce(sum(dp.gross_cents), 0)::bigint,
		       coalesce(sum(dp.disc_cents), 0)::bigint,
		       coalesce(sum(dp.net_cents), 0)::bigint,
		       coalesce(sum(
		           coalesce(ibc.beer_cost, fbc.beer_cost, 0)
		           + coalesce(rcd.retail_cost, rcf.retail_cost, 0)
		       ), 0)::bigint as cost_cents
		from disc_pays dp
		left join pay_item_beer_cost ibc on ibc.payment_id = dp.payment_id
		left join pay_fallback_beer_cost fbc on fbc.payment_id = dp.payment_id
		left join pay_retail_cost_direct rcd on rcd.payment_id = dp.payment_id
		left join pay_retail_cost_fallback rcf on rcf.payment_id = dp.payment_id
		group by dp.rule_id, dp.rule_name, dp.kind`, start, end)
	if err != nil {
		return out, err
	}
	for discRows.Next() {
		var r DiscountCampaignRow
		if err := discRows.Scan(&r.RuleID, &r.RuleName, &r.Kind, &r.UseCount, &r.GrossCents, &r.DiscountCents, &r.NetRevenueCents, &r.CostCents); err != nil {
			discRows.Close()
			return out, err
		}
		r.NetProfitCents = r.NetRevenueCents - r.CostCents
		r.MarginPct = calcMarginPct(r.NetProfitCents, r.NetRevenueCents)
		out.Discounts = append(out.Discounts, r)
		out.TotalRecognizedCents += r.NetRevenueCents
		out.TotalCostCents += r.CostCents
	}
	discRows.Close()
	if err := discRows.Err(); err != nil {
		return out, err
	}
	slices.SortFunc(out.Discounts, func(a, b DiscountCampaignRow) int {
		if d := cmpInt64Desc(a.UseCount, b.UseCount); d != 0 {
			return d
		}
		if d := cmpInt64Desc(a.DiscountCents, b.DiscountCents); d != 0 {
			return d
		}
		return strings.Compare(a.RuleName, b.RuleName)
	})

	// 4. 储值与赠金专项：期内充值/赠金/本金与赠金消耗拆分 + 当前全店本金/赠金负债快照
	if err := q.QueryRow(ctx, `
		select count(*) filter (where t.kind = 'recharge')::bigint,
		       coalesce(sum(t.delta_cents) filter (where t.kind = 'recharge'), 0)::bigint,
		       coalesce(sum(t.delta_cents) filter (where t.kind = 'recharge_bonus'), 0)::bigint,
		       coalesce(sum(abs(t.principal_delta_cents))
		           filter (where t.kind = 'consume' and (pay.id is null or pay.refunded_at is null)), 0)::bigint,
		       coalesce(sum(greatest(abs(t.delta_cents) - abs(t.principal_delta_cents), 0))
		           filter (where t.kind = 'consume' and (pay.id is null or pay.refunded_at is null)), 0)::bigint
		from member_balance_txns t
		left join payments pay on pay.id = t.payment_id
		where t.created_at >= $1 and t.created_at < $2`, start, end).
		Scan(&out.StoredValue.RechargeCount,
			&out.StoredValue.RechargeCashCents,
			&out.StoredValue.BonusGrantedCents,
			&out.StoredValue.PrincipalConsumedCents,
			&out.StoredValue.BonusConsumedCents); err != nil {
		return out, err
	}
	if err := q.QueryRow(ctx, `
		select coalesce(sum(principal_balance_cents), 0)::bigint,
		       coalesce(sum(greatest(balance_cents - principal_balance_cents, 0)), 0)::bigint
		from members`).
		Scan(&out.StoredValue.CurrentPrincipalLiabilityCents,
			&out.StoredValue.CurrentBonusBalanceCents); err != nil {
		return out, err
	}

	out.TotalProfitCents = out.TotalRecognizedCents - out.TotalCostCents
	out.HasData = len(out.PassPlans) > 0 || len(out.FreeFlows) > 0 || len(out.Discounts) > 0 || out.StoredValue.HasData()
	return out, nil
}

package report

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
)

// 营业额的权责发生口径：
//   - 桶装：未作废 keg_pours.amount_cents + 未冲正单人畅饮费 + 未作废月卡核销折算 member_pass_usages.recognized_cents；
//   - 零售：未作废 retail_sales.total_cents；
//   - 储值赠金营销折让：未退款 member_balance_txns(kind='consume') 的赠金消耗部分从净确认营业额扣除；
//   - 桶装结桶余量与超容冲回读取冻结分录表 keg_cost_adjustments，历史营业日永不被事后改写。
// start/end 是北京时间营业日（07:00 至次日 07:00）的 [start, end) 边界；SQL 统一用固定 UTC+8
// （`at time zone 'UTC' + interval '1 hour'`），不用 'Asia/Shanghai' 以防历史夏令时漂移。

type SalesTotals struct {
	Revenue int64
	Cost    int64
	Qty     int64
}

func (t SalesTotals) Profit() int64       { return t.Revenue - t.Cost }
func (t SalesTotals) RevenueText() string { return platform.MoneyText64(t.Revenue) }
func (t SalesTotals) CostText() string    { return platform.MoneyText64(t.Cost) }
func (t SalesTotals) ProfitText() string  { return platform.MoneyText64(t.Profit()) }

func ratioPercentText(part, total int64) string {
	if total <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", float64(part)*100/float64(total))
}

func (t SalesTotals) MarginText() string {
	return ratioPercentText(t.Profit(), t.Revenue)
}

func ChangeText(now, prev int64) string {
	if prev > 0 {
		pct := math.Round(float64(now-prev)*1000/float64(prev)) / 10
		if pct == 0 {
			return "0%"
		}
		return fmt.Sprintf("%+.1f%%", pct)
	}
	diff := now - prev
	switch {
	case diff > 0:
		return "+" + platform.MoneyText64(diff)
	case diff < 0:
		return platform.MoneyText64(diff)
	default:
		return "—"
	}
}

type SalesTrendDay struct {
	Date    string
	Revenue int64
	Cost    int64
}

func (d SalesTrendDay) RevenueText() string { return platform.MoneyText64(d.Revenue) }
func (d SalesTrendDay) CostText() string    { return platform.MoneyText64(d.Cost) }
func (d SalesTrendDay) ProfitText() string  { return platform.MoneyText64(d.Revenue - d.Cost) }
func (d SalesTrendDay) MarginText() string  { return ratioPercentText(d.Revenue-d.Cost, d.Revenue) }

type SalesTopItem struct {
	Name    string
	Unit    string
	Qty     int64
	Revenue int64
	Cost    int64
}

func (i SalesTopItem) RevenueText() string { return platform.MoneyText64(i.Revenue) }
func (i SalesTopItem) ProfitText() string  { return platform.MoneyText64(i.Revenue - i.Cost) }

type SalesInsights struct {
	Current             SalesTotals
	Previous            SalesTotals
	Draft               SalesTotals
	Retail              SalesTotals
	PassRecognizedCents int64 // 区间内月卡按核销杯数确认的桶装营收，分
	BonusDiscountCents  int64 // 区间内储值赠金消耗折算的营销折让，分（已从 Current.Revenue 扣除）
	FinishedWasteCost   int64 // 区间内冻结结桶损耗/超容冲回/调账净额，分（可负）
	UncostedRevenue     int64 // 区间内未填成本的桶装营收，分
	UncostedCups        int   // 区间内未填成本的桶装出杯数（含 0 元月卡/畅饮杯）
	Trend               []SalesTrendDay
	Top                 []SalesTopItem
}

func (i SalesInsights) PassRecognizedText() string {
	return platform.MoneyText64(i.PassRecognizedCents)
}

func (i SalesInsights) BonusDiscountText() string {
	return platform.MoneyText64(i.BonusDiscountCents)
}

func (i SalesInsights) FinishedWasteCostText() string {
	return platform.MoneyText64(i.FinishedWasteCost)
}

func (i SalesInsights) UncostedRevenueText() string {
	return platform.MoneyText64(i.UncostedRevenue)
}

func (i SalesInsights) HasUncosted() bool {
	return i.UncostedRevenue > 0 || i.UncostedCups > 0
}

func (i SalesInsights) RevenueChangeText() string {
	return ChangeText(i.Current.Revenue, i.Previous.Revenue)
}

func (i SalesInsights) ProfitChangeText() string {
	return ChangeText(i.Current.Profit(), i.Previous.Profit())
}

func (i SalesInsights) HasData() bool {
	return len(i.Top) > 0 || i.Current.Revenue > 0 || i.Current.Cost > 0 ||
		i.PassRecognizedCents > 0 || i.BonusDiscountCents > 0 || i.FinishedWasteCost != 0
}

func (i SalesInsights) DaysCount() int { return len(i.Trend) }

func (i SalesInsights) AvgDailyRevenueText() string {
	if len(i.Trend) == 0 {
		return "—"
	}
	return platform.MoneyText64(int64(math.Round(float64(i.Current.Revenue) / float64(len(i.Trend)))))
}

func (i SalesInsights) AvgDailyProfitText() string {
	if len(i.Trend) == 0 {
		return "—"
	}
	return platform.MoneyText64(int64(math.Round(float64(i.Current.Profit()) / float64(len(i.Trend)))))
}

func (i SalesInsights) DraftShareText() string {
	return ratioPercentText(i.Draft.Revenue, i.Draft.Revenue+i.Retail.Revenue)
}

func (i SalesInsights) RetailShareText() string {
	return ratioPercentText(i.Retail.Revenue, i.Draft.Revenue+i.Retail.Revenue)
}

type SalesTrendPoint struct {
	Date    string  `json:"date"`
	Revenue float64 `json:"revenue"`
	Profit  float64 `json:"profit"`
}

func (i SalesInsights) TrendJSON() template.JS {
	points := make([]SalesTrendPoint, 0, len(i.Trend))
	for _, d := range i.Trend {
		points = append(points, SalesTrendPoint{
			Date:    d.Date,
			Revenue: float64(d.Revenue) / 100,
			Profit:  float64(d.Revenue-d.Cost) / 100,
		})
	}
	b, _ := json.Marshal(points)
	return template.JS(b)
}

// LoadSalesInsights 在只读快照里读本期、等长上期、日趋势和商品前 10。
func LoadSalesInsights(ctx context.Context, tx pgx.Tx, start, end time.Time) (SalesInsights, error) {
	var out SalesInsights
	prevStart := start.Add(-end.Sub(start))

	draftByDay := map[string]SalesTotals{}
	retailByDay := map[string]SalesTotals{}
	passRecByDay := map[string]int64{}
	bonusDiscByDay := map[string]int64{}

	rows, err := tx.Query(ctx, `
		select to_char(t.day, 'YYYY-MM-DD'), t.kind, t.revenue, t.cost, t.qty
		from (
			select (p.poured_at at time zone 'UTC' + interval '1 hour')::date as day,
			       'draft'::text as kind,
			       sum(p.amount_cents)::bigint as revenue,
			       coalesce(round(sum(
			           case when coalesce(p.cost_cents, 0) > 0 then p.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * p.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as cost,
			       sum(p.cups)::bigint as qty
			from keg_pours p
			join kegs k on k.id = p.keg_id
			where p.voided_at is null
			  and p.poured_at >= $1 and p.poured_at < $2
			group by 1
			union all
			select (i.paid_at at time zone 'UTC' + interval '1 hour')::date as day,
			       'draft'::text as kind,
			       sum(coalesce(i.paid_cents, i.unit_cents::bigint * i.qty))::bigint as revenue,
			       0::bigint as cost,
			       0::bigint as qty
			from order_items i
			left join payments pay on pay.id = i.payment_id
			where i.kind = 'free_flow'
			  and i.paid_at is not null
			  and i.paid_at >= $1 and i.paid_at < $2
			  and (pay.id is null or pay.refunded_at is null)
			group by 1
			union all
			select (u.created_at at time zone 'UTC' + interval '1 hour')::date as day,
			       'pass_rec'::text as kind,
			       sum(u.recognized_cents)::bigint as revenue,
			       0::bigint as cost,
			       0::bigint as qty
			from member_pass_usages u
			left join payments pay on pay.id = u.payment_id
			where u.voided_at is null
			  and u.recognized_cents > 0
			  and u.created_at >= $1 and u.created_at < $2
			  and (pay.id is null or pay.refunded_at is null)
			group by 1
			union all
			select (t.created_at at time zone 'UTC' + interval '1 hour')::date as day,
			       'bonus_disc'::text as kind,
			       sum(greatest(abs(t.delta_cents) - abs(t.principal_delta_cents), 0))::bigint as revenue,
			       0::bigint as cost,
			       0::bigint as qty
			from member_balance_txns t
			left join payments pay on pay.id = t.payment_id
			where t.kind = 'consume'
			  and t.created_at >= $1 and t.created_at < $2
			  and (pay.id is null or pay.refunded_at is null)
			group by 1
			union all
			select d.day,
			       'retail'::text,
			       sum(d.total_cents)::bigint,
			       sum(d.cost_cents)::bigint,
			       sum(d.qty)::bigint
			from (
				select (s.created_at at time zone 'UTC' + interval '1 hour')::date as day,
				       s.total_cents, s.cost_cents,
				       coalesce(rq.qty, 0) as qty
				from retail_sales s
				left join (
					select i.sale_id, sum(i.qty)::bigint as qty
					from retail_sale_items i
					join retail_sales s2 on s2.id = i.sale_id
					where s2.voided_at is null
					  and s2.created_at >= $1 and s2.created_at < $2
					group by i.sale_id
				) rq on rq.sale_id = s.id
				where s.voided_at is null
				  and s.created_at >= $1 and s.created_at < $2
			) d
			group by 1
		) t
		order by t.day, t.kind`, prevStart, end)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var day, kind string
		var t SalesTotals
		if err := rows.Scan(&day, &kind, &t.Revenue, &t.Cost, &t.Qty); err != nil {
			rows.Close()
			return out, err
		}
		switch kind {
		case "draft":
			cur := draftByDay[day]
			cur.Revenue += t.Revenue
			cur.Cost += t.Cost
			cur.Qty += t.Qty
			draftByDay[day] = cur
		case "pass_rec":
			passRecByDay[day] += t.Revenue
			cur := draftByDay[day]
			cur.Revenue += t.Revenue
			draftByDay[day] = cur
		case "bonus_disc":
			bonusDiscByDay[day] += t.Revenue
		case "retail":
			cur := retailByDay[day]
			cur.Revenue += t.Revenue
			cur.Cost += t.Cost
			cur.Qty += t.Qty
			retailByDay[day] = cur
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	// 读取冻结结桶成本调整分录（含 finish_waste/manual_adjust/void_adjust 正项与 overpour_credit 负项），
	// 消除结桶后动态重算导致的历史日结改写、跨日穿越与超容永不冲回问题。
	wasteByDay := map[string]int64{}
	wrows, err := tx.Query(ctx, `
		select to_char((occurred_at at time zone 'UTC' + interval '1 hour')::date, 'YYYY-MM-DD'),
		       coalesce(sum(delta_cost_cents), 0)::bigint
		from keg_cost_adjustments
		where occurred_at >= $1 and occurred_at < $2
		group by 1`, prevStart, end)
	if err != nil {
		return out, err
	}
	for wrows.Next() {
		var day string
		var waste int64
		if err := wrows.Scan(&day, &waste); err != nil {
			wrows.Close()
			return out, err
		}
		wasteByDay[day] = waste
	}
	wrows.Close()
	if err := wrows.Err(); err != nil {
		return out, err
	}

	// 统计未填写桶成本（或无效容量）的售出营收与出杯数（含月卡/畅饮 0 元出杯），防止零成本虚高毛利率而不自知。
	if err := tx.QueryRow(ctx, `
		select coalesce(sum(p.amount_cents), 0)::bigint,
		       coalesce(sum(p.cups), 0)::int
		from keg_pours p
		join kegs k on k.id = p.keg_id
		where p.voided_at is null
		  and p.poured_at >= $1 and p.poured_at < $2
		  and coalesce(p.cost_cents, 0) <= 0
		  and (k.cost_cents <= 0 or k.capacity_ml <= 0)`, start, end).
		Scan(&out.UncostedRevenue, &out.UncostedCups); err != nil {
		return out, err
	}

	startDay, endDay := start.In(platform.ReportZone), end.In(platform.ReportZone)
	for d := startDay; d.Before(endDay); d = d.AddDate(0, 0, 1) {
		key := platform.BusinessDayKey(d)
		draft, retail := draftByDay[key], retailByDay[key]
		waste := wasteByDay[key]
		bonusDisc := bonusDiscByDay[key]
		draft.Cost += waste
		out.FinishedWasteCost += waste
		out.PassRecognizedCents += passRecByDay[key]
		out.BonusDiscountCents += bonusDisc
		day := SalesTotals{
			Revenue: draft.Revenue + retail.Revenue - bonusDisc,
			Cost:    draft.Cost + retail.Cost,
			Qty:     draft.Qty + retail.Qty,
		}
		out.Trend = append(out.Trend, SalesTrendDay{Date: key, Revenue: day.Revenue, Cost: day.Cost})
		out.Current.Revenue += day.Revenue
		out.Current.Cost += day.Cost
		out.Current.Qty += day.Qty
		out.Draft.Revenue += draft.Revenue
		out.Draft.Cost += draft.Cost
		out.Draft.Qty += draft.Qty
		out.Retail.Revenue += retail.Revenue
		out.Retail.Cost += retail.Cost
		out.Retail.Qty += retail.Qty
	}
	for d := prevStart.In(platform.ReportZone); d.Before(startDay); d = d.AddDate(0, 0, 1) {
		key := platform.BusinessDayKey(d)
		draft, retail := draftByDay[key], retailByDay[key]
		out.Previous.Revenue += draft.Revenue + retail.Revenue - bonusDiscByDay[key]
		out.Previous.Cost += draft.Cost + retail.Cost + wasteByDay[key]
		out.Previous.Qty += draft.Qty + retail.Qty
	}

	rows, err = tx.Query(ctx, `
		with pass_usages as (
			select u.id, u.payment_id, u.recognized_cents::bigint as rec_cents
			from member_pass_usages u
			left join payments pay on pay.id = u.payment_id
			where u.voided_at is null
			  and u.recognized_cents > 0
			  and u.created_at >= $1 and u.created_at < $2
			  and (pay.id is null or pay.refunded_at is null)
		), pass_item_lines as (
			select pu.id as usage_id,
			       pu.rec_cents,
			       k.beer_id,
			       sum(oi.pass_redeemed_qty)::bigint as weight
			from pass_usages pu
			join order_items oi on oi.payment_id = pu.payment_id
			                   and oi.kind = 'beer'
			                   and oi.pass_redeemed_qty > 0
			join kegs k on k.id = oi.ref_id
			group by pu.id, pu.rec_cents, k.beer_id
		), pass_fallback_lines as (
			select pu.id as usage_id,
			       pu.rec_cents,
			       k.beer_id,
			       sum(greatest(kp.cups, 1))::bigint as weight
			from pass_usages pu
			join keg_pours kp on kp.payment_id = pu.payment_id
			                 and kp.voided_at is null
			                 and kp.promo_kind = 'pass'
			join kegs k on k.id = kp.keg_id
			where not exists (select 1 from pass_item_lines pil where pil.usage_id = pu.id)
			group by pu.id, pu.rec_cents, k.beer_id
		), pass_lines as (
			select * from pass_item_lines
			union all
			select * from pass_fallback_lines
		), pass_weighted as (
			select usage_id,
			       beer_id,
			       rec_cents,
			       weight,
			       sum(weight) over (partition by usage_id) as total_weight
			from pass_lines
		), pass_alloc as (
			select usage_id,
			       beer_id,
			       rec_cents,
			       (rec_cents * weight) / total_weight as base_share,
			       row_number() over (
			           partition by usage_id
			           order by ((rec_cents * weight) % total_weight) desc,
			                    weight desc,
			                    beer_id asc
			       ) as rn
			from pass_weighted
		), pass_by_beer as (
			select beer_id,
			       sum(base_share + case when rn <= (rec_cents - sum_base) then 1 else 0 end)::bigint as pass_revenue
			from (
				select *, sum(base_share) over (partition by usage_id) as sum_base
				from pass_alloc
			) x
			group by beer_id
		), draft_pours as (
			select k.beer_id,
			       sum(p.cups)::bigint as qty,
			       sum(p.amount_cents)::bigint as revenue,
			       coalesce(round(sum(
			           case when coalesce(p.cost_cents, 0) > 0 then p.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * p.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as cost
			from keg_pours p
			join kegs k on k.id = p.keg_id
			where p.voided_at is null
			  and p.poured_at >= $1 and p.poured_at < $2
			group by k.beer_id
		), draft as (
			select 'beer:' || b.id as grp,
			       case when btrim(b.brewery) <> '' then b.brewery || ' · ' || b.name else b.name end as name,
			       '杯'::text as unit,
			       coalesce(dp.qty, 0)::bigint as qty,
			       (coalesce(dp.revenue, 0) + coalesce(pb.pass_revenue, 0))::bigint as revenue,
			       coalesce(dp.cost, 0)::bigint as cost
			from draft_pours dp
			full outer join pass_by_beer pb on pb.beer_id = dp.beer_id
			join beers b on b.id = coalesce(dp.beer_id, pb.beer_id)
		), retail as (
			select x.grp,
			       (array_agg(x.name order by x.created_at desc, x.sale_id desc, x.line_id desc))[1] as name,
			       '件'::text as unit,
			       sum(x.qty)::bigint as qty,
			       sum(coalesce(x.net_cents, x.price_cents::bigint * x.qty))::bigint as revenue,
			       sum(x.cost_cents::bigint * x.qty)::bigint as cost
			from (
				select case when i.item_id is null then 'name:' || i.name else 'item:' || i.item_id::text end as grp,
				       i.name, s.created_at, s.id as sale_id, i.id as line_id,
				       i.qty, i.price_cents, i.cost_cents, i.net_cents
				from retail_sale_items i
				join retail_sales s on s.id = i.sale_id
				where s.voided_at is null
				  and s.created_at >= $1 and s.created_at < $2
			) x
			group by x.grp
		), ff_charges as (
			select i.id as item_id,
			       i.paid_at,
			       i.qty,
			       coalesce(i.paid_cents, i.unit_cents::bigint * i.qty)::bigint as rev,
			       ff.id as ff_id,
			       ff.discount_rule_id,
			       ff.rule_name
			from order_items i
			join order_free_flows ff on ff.id = i.free_flow_id
			left join payments pay on pay.id = i.payment_id
			where i.kind = 'free_flow'
			  and i.paid_at is not null
			  and i.paid_at >= $1 and i.paid_at < $2
			  and (pay.id is null or pay.refunded_at is null)
		), ff_pours as (
			select pay.free_flow_id as ff_id,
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
			  and pay.free_flow_id in (select distinct ff_id from ff_charges)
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
		), free_flow as (
			select 'ff:' || coalesce(c.discount_rule_id::text, c.rule_name) as grp,
			       (array_agg(c.rule_name order by c.paid_at desc, c.item_id desc))[1] as name,
			       '人次'::text as unit,
			       sum(c.qty)::bigint as qty,
			       sum(c.rev)::bigint as revenue,
			       coalesce(sum(fp.pour_cost), 0)::bigint as cost
			from (
				select ff_id,
				       min(discount_rule_id) as discount_rule_id,
				       (array_agg(rule_name order by paid_at desc, item_id desc))[1] as rule_name,
				       max(paid_at) as paid_at,
				       max(item_id) as item_id,
				       sum(qty)::bigint as qty,
				       sum(rev)::bigint as rev
				from ff_charges
				group by ff_id
			) c
			left join ff_pours fp on fp.ff_id = c.ff_id
			group by 1
		)
		select name, unit, qty, revenue, cost
		from (select * from draft union all select * from retail union all select * from free_flow) t
		order by revenue desc, qty desc, name, grp
		limit 10`, start, end)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var it SalesTopItem
		if err := rows.Scan(&it.Name, &it.Unit, &it.Qty, &it.Revenue, &it.Cost); err != nil {
			return out, err
		}
		out.Top = append(out.Top, it)
	}
	return out, rows.Err()
}

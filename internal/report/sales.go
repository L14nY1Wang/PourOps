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

// 营业额的唯一口径：桶装 keg_pours.amount_cents + 零售 retail_sales.total_cents，
// payments 只是收款方式，不能重复计。start/end 是北京时间营业日（07:00 至次日 07:00）的
// [start, end) 边界；成本按桶成本 × 售出毫升摊销，零售取已售成本，按营业日分品类先舍入到分，
// 保证趋势逐日相加与 KPI 完全对账。SQL 统一用固定 UTC+8（`at time zone 'UTC' + interval '8 hours'`），
// 不用 'Asia/Shanghai'：1986–1991 年中国夏令时会让营业日与 Go 的 platform.ReportZone 漂移。

type SalesTotals struct {
	Revenue int64
	Cost    int64
	Qty     int64
}

func (t SalesTotals) Profit() int64       { return t.Revenue - t.Cost }
func (t SalesTotals) RevenueText() string { return platform.PriceText(int(t.Revenue)) }
func (t SalesTotals) CostText() string    { return platform.PriceText(int(t.Cost)) }
func (t SalesTotals) ProfitText() string  { return platform.MoneyText(int(t.Profit())) }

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
		return "+" + platform.PriceText(int(diff))
	case diff < 0:
		return platform.MoneyText(int(diff))
	default:
		return "—"
	}
}

type SalesTrendDay struct {
	Date    string
	Revenue int64
	Cost    int64
}

func (d SalesTrendDay) RevenueText() string { return platform.PriceText(int(d.Revenue)) }
func (d SalesTrendDay) CostText() string    { return platform.PriceText(int(d.Cost)) }
func (d SalesTrendDay) ProfitText() string  { return platform.MoneyText(int(d.Revenue - d.Cost)) }
func (d SalesTrendDay) MarginText() string  { return ratioPercentText(d.Revenue-d.Cost, d.Revenue) }

type SalesTopItem struct {
	Name    string
	Unit    string
	Qty     int64
	Revenue int64
	Cost    int64
}

func (i SalesTopItem) RevenueText() string { return platform.PriceText(int(i.Revenue)) }
func (i SalesTopItem) ProfitText() string  { return platform.MoneyText(int(i.Revenue - i.Cost)) }

type SalesInsights struct {
	Current           SalesTotals
	Previous          SalesTotals
	Draft             SalesTotals
	Retail            SalesTotals
	FinishedWasteCost int64 // 区间内结桶未售余量成本，分
	UncostedRevenue   int64 // 区间内未填成本的桶装营收，分
	Trend             []SalesTrendDay
	Top               []SalesTopItem
}

func (i SalesInsights) FinishedWasteCostText() string {
	return platform.PriceText(int(i.FinishedWasteCost))
}

func (i SalesInsights) UncostedRevenueText() string {
	return platform.PriceText(int(i.UncostedRevenue))
}

func (i SalesInsights) RevenueChangeText() string {
	return ChangeText(i.Current.Revenue, i.Previous.Revenue)
}

func (i SalesInsights) ProfitChangeText() string {
	return ChangeText(i.Current.Profit(), i.Previous.Profit())
}

func (i SalesInsights) HasData() bool {
	return len(i.Top) > 0 || i.Current.Revenue > 0 || i.Current.Cost > 0
}

func (i SalesInsights) DaysCount() int { return len(i.Trend) }

func (i SalesInsights) AvgDailyRevenueText() string {
	if len(i.Trend) == 0 {
		return "—"
	}
	return platform.PriceText(int(math.Round(float64(i.Current.Revenue) / float64(len(i.Trend)))))
}

func (i SalesInsights) AvgDailyProfitText() string {
	if len(i.Trend) == 0 {
		return "—"
	}
	return platform.MoneyText(int(math.Round(float64(i.Current.Profit()) / float64(len(i.Trend)))))
}

func (i SalesInsights) DraftShareText() string {
	return ratioPercentText(i.Draft.Revenue, i.Current.Revenue)
}

func (i SalesInsights) RetailShareText() string {
	return ratioPercentText(i.Retail.Revenue, i.Current.Revenue)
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
			where p.poured_at >= $1 and p.poured_at < $2
			group by 1
			union all
			select (i.paid_at at time zone 'UTC' + interval '1 hour')::date as day,
			       'draft'::text as kind,
			       sum(coalesce(i.paid_cents, i.unit_cents::bigint * i.qty))::bigint as revenue,
			       0::bigint as cost,
			       0::bigint as qty
			from order_items i
			where i.kind = 'free_flow'
			  and i.paid_at is not null
			  and i.paid_at >= $1 and i.paid_at < $2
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
					where s2.created_at >= $1 and s2.created_at < $2
					group by i.sale_id
				) rq on rq.sale_id = s.id
				where s.created_at >= $1 and s.created_at < $2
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
		if kind == "draft" {
			cur := draftByDay[day]
			cur.Revenue += t.Revenue
			cur.Cost += t.Cost
			cur.Qty += t.Qty
			draftByDay[day] = cur
		} else {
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

	// P2-24：把在统计期及等长上期内结桶的未售余量成本按结桶营业日归入桶装成本与日趋势，消除与整桶盈亏的口径差。
	wasteByDay := map[string]int64{}
	wrows, err := tx.Query(ctx, `
		select to_char(w.day, 'YYYY-MM-DD'), sum(w.waste)::bigint
		from (
			select (k.finished_at at time zone 'UTC' + interval '1 hour')::date as day,
			       greatest(k.cost_cents::bigint - coalesce(round(sum(
			           case when coalesce(p.cost_cents, 0) > 0 then p.cost_cents::numeric
			                when k.capacity_ml > 0 then k.cost_cents::numeric * p.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint, 0) as waste
			from kegs k
			left join keg_pours p on p.keg_id = k.id
			where k.finished_at is not null
			  and k.finished_at >= $1 and k.finished_at < $2
			  and k.cost_cents > 0
			group by k.id, day
		) w
		group by w.day`, prevStart, end)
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

	// P2-25：单独统计未填写桶成本（或无效容量）的售出营收，防止零成本虚高毛利率而不自知。
	if err := tx.QueryRow(ctx, `
		select coalesce(sum(p.amount_cents), 0)::bigint
		from keg_pours p
		join kegs k on k.id = p.keg_id
		where p.poured_at >= $1 and p.poured_at < $2
		  and coalesce(p.cost_cents, 0) <= 0
		  and (k.cost_cents <= 0 or k.capacity_ml <= 0)`, start, end).
		Scan(&out.UncostedRevenue); err != nil {
		return out, err
	}

	startDay, endDay := start.In(platform.ReportZone), end.In(platform.ReportZone)
	for d := startDay; d.Before(endDay); d = d.AddDate(0, 0, 1) {
		key := platform.BusinessDayKey(d)
		draft, retail := draftByDay[key], retailByDay[key]
		waste := wasteByDay[key]
		draft.Cost += waste
		out.FinishedWasteCost += waste
		day := SalesTotals{
			Revenue: draft.Revenue + retail.Revenue,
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
		out.Previous.Revenue += draft.Revenue + retail.Revenue
		out.Previous.Cost += draft.Cost + retail.Cost + wasteByDay[key]
		out.Previous.Qty += draft.Qty + retail.Qty
	}

	rows, err = tx.Query(ctx, `
		with draft as (
			select 'beer:' || k.beer_id as grp,
			       case when btrim(b.brewery) <> '' then b.brewery || ' · ' || b.name else b.name end as name,
			       '杯'::text as unit,
			       sum(p.cups)::bigint as qty,
			       sum(p.amount_cents)::bigint as revenue,
			       coalesce(round(sum(
			           case when coalesce(p.cost_cents, 0) > 0 then p.cost_cents::numeric
			                when k.cost_cents > 0 and k.capacity_ml > 0 then k.cost_cents::numeric * p.ml / k.capacity_ml
			                else 0 end
			       )), 0)::bigint as cost
			from keg_pours p
			join kegs k on k.id = p.keg_id
			join beers b on b.id = k.beer_id
			where p.poured_at >= $1 and p.poured_at < $2
			group by k.beer_id, b.brewery, b.name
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
				where s.created_at >= $1 and s.created_at < $2
			) x
			group by x.grp
		), free_flow as (
			select 'ff:' || coalesce(ff.discount_rule_id::text, ff.rule_name) as grp,
			       (array_agg(ff.rule_name order by i.paid_at desc, i.id desc))[1] as name,
			       '人次'::text as unit,
			       sum(i.qty)::bigint as qty,
			       sum(coalesce(i.paid_cents, i.unit_cents::bigint * i.qty))::bigint as revenue,
			       0::bigint as cost
			from order_items i
			join order_free_flows ff on ff.id = i.free_flow_id
			where i.kind = 'free_flow'
			  and i.paid_at is not null
			  and i.paid_at >= $1 and i.paid_at < $2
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

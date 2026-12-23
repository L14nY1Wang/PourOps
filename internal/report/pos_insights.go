package report

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pourops/internal/platform"
	"pourops/internal/pos"
)

// PayMethodSummary 按外部收款渠道拆分汇总（按 external_paid_cents 聚合，避免储值混合支付串账）。
type PayMethodSummary struct {
	Method      string
	Label       string
	Count       int64
	AmountCents int64
}

func (m PayMethodSummary) AmountText() string { return platform.MoneyText64(m.AmountCents) }

type POSInsights struct {
	Received              int64 // 实收，分（外部实收 + 储值余额扣款）
	ExternalReceivedCents int64 // 外部渠道实收，分
	BalancePaidCents      int64 // 储值余额扣款，分
	Orders                int64 // 有收款的订单数
	Payments              int64 // 收款笔数
	Hours                 []POSHour
	MethodBreakdown       []PayMethodSummary
}

type POSHour struct {
	Hour     int // 0-23，北京时间
	Received int64
	Payments int64
}

func (i POSInsights) ReceivedText() string { return platform.MoneyText64(i.Received) }
func (i POSInsights) ExternalReceivedText() string {
	return platform.MoneyText64(i.ExternalReceivedCents)
}
func (i POSInsights) BalancePaidText() string { return platform.MoneyText64(i.BalancePaidCents) }

// AverageText 客单价四舍五入到分；截断会把 50.5 分显示成 50 分。
func (i POSInsights) AverageText() string {
	if i.Orders == 0 {
		return "—"
	}
	return platform.MoneyText64(int64(math.Round(float64(i.Received) / float64(i.Orders))))
}

func (h POSHour) ReceivedText() string { return platform.MoneyText64(h.Received) }
func (h POSHour) Label() string        { return fmt.Sprintf("%02d:00", h.Hour) }

// paymentsPeriodSummary 供 Dashboard 一次扫描 payments 同时喂给 POSInsights 与 LoyaltyInsights，减少连接池占位。
type paymentsPeriodSummary struct {
	received              int64
	externalReceivedCents int64
	balancePaidCents      int64
	orders                int64
	payments              int64
	discountTotal         int64
	passSavedCents        int64
}

func loadPaymentsPeriodSummary(ctx context.Context, tx pgx.Tx, start, end time.Time) (paymentsPeriodSummary, error) {
	var s paymentsPeriodSummary
	err := tx.QueryRow(ctx, `
		select coalesce(sum(amount_cents), 0)::bigint,
		       coalesce(sum(coalesce(external_paid_cents, case when lower(btrim(coalesce(method, ''))) = 'balance' then 0 else amount_cents end)), 0)::bigint,
		       coalesce(sum(balance_paid_cents), 0)::bigint,
		       count(distinct order_id) filter (where amount_cents > 0)::bigint,
		       count(*) filter (where not (amount_cents = 0 and method = 'free_flow'))::bigint,
		       coalesce(sum(greatest(discount_cents - free_flow_discount_cents, 0)), 0)::bigint,
		       coalesce(sum(pass_discount_cents), 0)::bigint
		from payments
		where created_at >= $1 and created_at < $2
		  and refunded_at is null`, start, end).
		Scan(&s.received, &s.externalReceivedCents, &s.balancePaidCents,
			&s.orders, &s.payments, &s.discountTotal, &s.passSavedCents)
	return s, err
}

// LoadPOSInsights 在只读快照里读汇总、渠道拆分和 24 小时分布（按营业日 07:00 至次日 06:00 顺序排列）。
// Orders 只数「真有收款」且未冲正的订单：amount_cents = 0 的赠送单不进客单价；同一张单跨营业日
// 分两次收款时按收款日各记一次，所以它是「有收款的营业日订单数」，不是去重后的账单数。
func LoadPOSInsights(ctx context.Context, tx pgx.Tx, start, end time.Time) (POSInsights, error) {
	paySum, err := loadPaymentsPeriodSummary(ctx, tx, start, end)
	if err != nil {
		return POSInsights{}, err
	}
	return loadPOSInsightsWithSummary(ctx, tx, start, end, paySum)
}

func loadPOSInsightsWithSummary(ctx context.Context, tx pgx.Tx, start, end time.Time, paySum paymentsPeriodSummary) (POSInsights, error) {
	out := POSInsights{
		Received:              paySum.received,
		ExternalReceivedCents: paySum.externalReceivedCents,
		BalancePaidCents:      paySum.balancePaidCents,
		Orders:                paySum.orders,
		Payments:              paySum.payments,
		Hours:                 make([]POSHour, 24),
	}
	for i := range out.Hours {
		out.Hours[i].Hour = (platform.BusinessDayStartHour + i) % 24
	}

	rows, err := tx.Query(ctx, `
		select extract(hour from (created_at at time zone 'UTC' + interval '8 hours'))::int,
		       sum(amount_cents)::bigint,
		       count(*)::bigint
		from payments
		where created_at >= $1 and created_at < $2
		  and refunded_at is null
		  and not (amount_cents = 0 and method = 'free_flow')
		group by 1`, start, end)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var h POSHour
		if err := rows.Scan(&h.Hour, &h.Received, &h.Payments); err != nil {
			rows.Close()
			return out, err
		}
		idx := (h.Hour - platform.BusinessDayStartHour + 24) % 24
		out.Hours[idx].Received = h.Received
		out.Hours[idx].Payments = h.Payments
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	mrows, err := tx.Query(ctx, `
		select coalesce(nullif(lower(btrim(method)), ''), 'qr') as pay_method,
		       count(*)::bigint,
		       coalesce(sum(coalesce(external_paid_cents, amount_cents)), 0)::bigint
		from payments
		where created_at >= $1 and created_at < $2
		  and refunded_at is null
		  and lower(btrim(coalesce(method, ''))) <> 'balance'
		  and coalesce(external_paid_cents, amount_cents) > 0
		group by 1`, start, end)
	if err != nil {
		return out, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var m PayMethodSummary
		if err := mrows.Scan(&m.Method, &m.Count, &m.AmountCents); err != nil {
			return out, err
		}
		m.Label = pos.PayMethodLabel(m.Method)
		out.MethodBreakdown = append(out.MethodBreakdown, m)
	}
	if err := mrows.Err(); err != nil {
		return out, err
	}
	slices.SortFunc(out.MethodBreakdown, func(a, b PayMethodSummary) int {
		if a.AmountCents != b.AmountCents {
			return cmpInt64Desc(a.AmountCents, b.AmountCents)
		}
		if a.Count != b.Count {
			return cmpInt64Desc(a.Count, b.Count)
		}
		return strings.Compare(a.Method, b.Method)
	})
	return out, nil
}

type posHourPoint struct {
	Hour     string  `json:"hour"`
	Received float64 `json:"received"` // 元
	Payments int64   `json:"payments"`
}

func (i POSInsights) HoursJSON() template.JS {
	points := make([]posHourPoint, 0, len(i.Hours))
	for _, h := range i.Hours {
		points = append(points, posHourPoint{
			Hour:     h.Label(),
			Received: float64(h.Received) / 100,
			Payments: h.Payments,
		})
	}
	b, _ := json.Marshal(points)
	return template.JS(b)
}
